package webrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/go-address"
	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/lib/lists"
	itype "github.com/filecoin-project/curio/market/ipni/types"
	"github.com/filecoin-project/curio/market/mk20"
)

type IpniAd struct {
	AdCid           string     `db:"ad_cid" json:"ad_cid"`
	ContextID       []byte     `db:"context_id" json:"context_id"`
	IsRM            bool       `db:"is_rm" json:"is_rm"`
	IsSkip          bool       `db:"is_skip" json:"is_skip"`
	PreviousAd      NullString `db:"previous"`
	Previous        string     `json:"previous"`
	SpID            int64      `db:"sp_id" json:"sp_id"`
	Addresses       NullString `db:"addresses"`
	AddressesString string     `json:"addresses"`
	Entries         string     `db:"entries" json:"entries"`
	PieceCid        string     `json:"piece_cid"`
	PieceSize       int64      `json:"piece_size"`
	Miner           string     `json:"miner"`

	EntryCount int64 `json:"entry_count"`
	CIDCount   int64 `json:"cid_count"`

	AdCids     []string `db:"-" json:"ad_cids"`
	PieceCidV2 string   `db:"-" json:"piece_cid_v2"`
}

func (a *WebRPC) GetAd(ctx context.Context, ad string) (*IpniAd, error) {
	adCid, err := cid.Parse(ad)
	if err != nil {
		return nil, xerrors.Errorf("failed to parse the ad cid: %w", err)
	}

	var ads []IpniAd

	err = a.Deps.DB.Select(ctx, &ads, `SELECT 
									ip.ad_cid, 
									ip.context_id, 
									ip.is_rm,
									ip.is_skip,
									ip.previous,
									ipp.sp_id,
									ip.addresses,
									ip.entries
									FROM ipni ip
									LEFT JOIN ipni_peerid ipp ON ip.provider = ipp.peer_id
									WHERE ip.ad_cid = $1`, adCid.String())
	if err != nil {
		return nil, fmt.Errorf("failed to fetch the ad details from DB: %w", err)
	}

	if len(ads) == 0 {
		// try to get as entry

		err = a.Deps.DB.Select(ctx, &ads, `SELECT
											ip.ad_cid,
											ip.context_id,
											ip.is_rm,
											ip.is_skip,
											ip.previous,
											ipp.sp_id,
											ip.addresses,
											ip.entries
										FROM ipni_chunks ipc
											LEFT JOIN ipni ip ON ip.piece_cid = ipc.piece_cid
											LEFT JOIN ipni_peerid ipp ON ip.provider = ipp.peer_id
										WHERE ipc.cid = $1`, adCid.String())
		if err != nil {
			return nil, fmt.Errorf("failed to fetch the ad details from DB: %w", err)
		}

		if len(ads) == 0 {
			return nil, xerrors.Errorf("no ad found for ad cid: %s", adCid)
		}
	}

	details := ads[0]

	var pcid, pcid2 cid.Cid
	var psize int64

	if details.SpID <= 0 {
		var pi itype.PdpIpniContext
		err = pi.Unmarshal(details.ContextID)
		if err != nil {
			return nil, xerrors.Errorf("failed to unmarshal PDP piece info: %w", err)
		}
		pcid2 = pi.PieceCID
		pInfo, err := mk20.GetPieceInfo(pcid2)
		if err != nil {
			return nil, xerrors.Errorf("failed to get piece info: %w", err)
		}
		pcid = pInfo.PieceCIDV1
		psize = int64(pInfo.Size)
	} else {
		var pi abi.PieceInfo
		err = pi.UnmarshalCBOR(bytes.NewReader(details.ContextID))
		if err != nil {
			return nil, xerrors.Errorf("failed to unmarshal piece info: %w", err)
		}

		pcid = pi.PieceCID
		psize = int64(pi.Size)
		pcid2 = pi.PieceCID

		// Get RawSize from market_piece_deal to calculate PieceCidV2
		var rawSize uint64
		err = a.Deps.DB.QueryRow(ctx, `SELECT raw_size FROM market_piece_deal WHERE piece_cid = $1 AND piece_length = $2 AND raw_size > 0 LIMIT 1;`, pi.PieceCID, pi.Size).Scan(&rawSize)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return nil, xerrors.Errorf("failed to get raw size: %w", err)
			}
			log.Warnw("raw_size missing, using piece cid v1", "piece_cid", pi.PieceCID)
		} else if rawSize >= 127 {
			pcid2, err = commcid.PieceCidV2FromV1(pi.PieceCID, rawSize)
			if err != nil {
				log.Warnw("failed to generate piece cid v2, using piece cid v1", "piece_cid", pi.PieceCID, "raw_size", rawSize, "err", err)
				pcid2 = pi.PieceCID
			}
		} else {
			log.Warnw("raw_size unavailable, using piece cid v1", "piece_cid", pi.PieceCID, "raw_size", rawSize)
		}
	}

	details.PieceCid = pcid.String()
	details.PieceSize = psize
	details.PieceCidV2 = pcid2.String()

	if details.SpID <= 0 {
		details.Miner = "PDP"
	} else {
		maddr, err := address.NewIDAddress(uint64(details.SpID))
		if err != nil {
			return nil, err
		}
		details.Miner = maddr.String()
	}

	if !details.PreviousAd.Valid {
		details.Previous = ""
	} else {
		details.Previous = details.PreviousAd.String
	}

	if !details.Addresses.Valid {
		details.AddressesString = ""
	} else {
		details.AddressesString = details.Addresses.String
	}

	var adEntryInfo []struct {
		EntryCount int64 `db:"entry_count"`
		CIDCount   int64 `db:"cid_count"`
	}

	// Count the chain that starts at this ad's entries CID. chunk_num walks down
	// by 1 within one is_pdp value. Missing numbers are the gap between explicit
	// ads (slots 10, 20, 30), not dropped chunks, so those ads are not one chain.
	err = a.Deps.DB.Select(ctx, &adEntryInfo, `WITH RECURSIVE chain AS (
													  SELECT chunk_num, num_blocks, is_pdp
													  FROM ipni_chunks
													  WHERE piece_cid = $1 AND cid = $2
													  UNION ALL
													  SELECT ic.chunk_num, ic.num_blocks, ic.is_pdp
													  FROM ipni_chunks ic
													  JOIN chain c
													    ON ic.piece_cid = $1
													   AND ic.is_pdp = c.is_pdp
													   AND ic.chunk_num = c.chunk_num - 1
													)
													SELECT COUNT(*)                        AS entry_count,
													       COALESCE(SUM(num_blocks), 0)    AS cid_count
													FROM chain`, details.PieceCidV2, details.Entries)
	if err != nil {
		return nil, xerrors.Errorf("failed to fetch the ad entry count from DB: %w", err)
	}

	if len(adEntryInfo) > 0 && adEntryInfo[0].EntryCount > 0 {
		details.EntryCount = adEntryInfo[0].EntryCount
		details.CIDCount = adEntryInfo[0].CIDCount
	}

	for _, ipniAd := range ads {
		details.AdCids = append(details.AdCids, ipniAd.AdCid)
	}

	return &details, nil
}

type IPNI struct {
	SpId       int64            `db:"sp_id" json:"sp_id"`
	PeerID     string           `db:"peer_id" json:"peer_id"`
	Head       string           `db:"head" json:"head"`
	Miner      string           `json:"miner"`
	SyncStatus []IpniSyncStatus `json:"sync_status"`
}

type IpniSyncStatus struct {
	Service               string    `json:"service"`
	RemoteAd              string    `json:"remote_ad"`
	PublisherAddress      string    `json:"publisher_address"`
	Address               string    `json:"address"`
	LastAdvertisementTime time.Time `json:"last_advertisement_time"`
	Error                 string    `json:"error"`
}

type AddrInfo struct {
	ID    string   `json:"ID"`
	Addrs []string `json:"Addrs"`
}

type Advertisement struct {
	Slash string `json:"/"`
}

type ParsedResponse struct {
	AddrInfo              AddrInfo       `json:"AddrInfo"`
	LastAdvertisement     Advertisement  `json:"LastAdvertisement"`
	LastAdvertisementTime time.Time      `json:"LastAdvertisementTime"`
	Publisher             AddrInfo       `json:"Publisher"`
	ExtendedProviders     map[string]any `json:"ExtendedProviders"`
	FrozenAt              string         `json:"FrozenAt"`
	LastError             string         `json:"LastError"`
}

func (a *WebRPC) IPNISummary(ctx context.Context) ([]*IPNI, error) {
	var summary []*IPNI

	err := a.Deps.DB.Select(ctx, &summary, `SELECT 
												ipp.sp_id,
												ipp.peer_id,
												ih.head
												FROM ipni_peerid ipp
												LEFT JOIN ipni_head ih ON ipp.peer_id = ih.provider`)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch the provider details from DB: %w", err)
	}

	for i := range summary {
		if summary[i].SpId <= 0 {
			summary[i].Miner = "PDP"
		} else {
			maddr, err := address.NewIDAddress(uint64(summary[i].SpId))
			if err != nil {
				return nil, fmt.Errorf("failed to convert ID address: %w", err)
			}
			summary[i].Miner = maddr.String()
		}
	}

	type minimalIpniInfo struct {
		Market struct {
			StorageMarketConfig struct {
				IPNI struct {
					ServiceURL []string
				}
			}
		}
	}

	var services []string

	err = config.ForEachConfig[minimalIpniInfo](ctx, a.Deps.DB, func(name string, info minimalIpniInfo) error {
		services = append(services, info.Market.StorageMarketConfig.IPNI.ServiceURL...)
		return nil
	})

	if len(services) == 0 {
		services = append(services, "https://cid.contact")
	}

	if err != nil {
		return nil, fmt.Errorf("failed to fetch IPNI configuration: %w", err)
	}

	for _, service := range lists.UniqNoAlloc(services) {
		for _, d := range summary {
			parsed, err := fetchIPNIProvider(ctx, service, d.PeerID)
			if err != nil {
				d.SyncStatus = append(d.SyncStatus, IpniSyncStatus{
					Service: service,
					Error:   err.Error(),
				})
				continue
			}
			sync := IpniSyncStatus{
				Service:               service,
				Error:                 parsed.LastError,
				LastAdvertisementTime: parsed.LastAdvertisementTime,
				RemoteAd:              parsed.LastAdvertisement.Slash,
				Address:               strings.Join(parsed.AddrInfo.Addrs, ","),
				PublisherAddress:      strings.Join(parsed.Publisher.Addrs, ","),
			}
			if parsed.LastAdvertisement.Slash != d.Head {
				var diff int64
				err := a.Deps.DB.QueryRow(ctx, `WITH cte AS (
															SELECT ad_cid, order_number
															FROM ipni
															WHERE provider = $1
															AND ad_cid IN ($2, $3)
															)
															SELECT COUNT(*)
															FROM ipni
															WHERE provider = $1
															AND order_number BETWEEN (SELECT MIN(order_number) FROM cte) 
																				  AND (SELECT MAX(order_number) FROM cte) - 1;`,
					d.PeerID, d.Head, parsed.LastAdvertisement.Slash).Scan(&diff)
				if err != nil {
					return nil, fmt.Errorf("failed to fetch the being count: %w", err)
				}
				sync.RemoteAd = sync.RemoteAd + fmt.Sprintf(" (%d behind)", diff)
			}
			d.SyncStatus = append(d.SyncStatus, sync)
		}
	}
	return summary, nil
}

// fetchIPNIProvider reads one provider's record from an indexer service.
func fetchIPNIProvider(ctx context.Context, service, peerID string) (ParsedResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second*10)
	defer cancel()

	var parsed ParsedResponse

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, service+"/providers/"+peerID, nil)
	if err != nil {
		return parsed, xerrors.Errorf("building request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return parsed, xerrors.Errorf("fetching data from IPNI service: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return parsed, xerrors.Errorf("failed to fetch data from IPNI service: %s", resp.Status)
	}

	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return parsed, xerrors.Errorf("failed to read response body: %w", err)
	}

	if err := json.Unmarshal(out, &parsed); err != nil {
		return parsed, xerrors.Errorf("failed to unmarshal IPNI service response: %w", err)
	}

	return parsed, nil
}

type EntryInfo struct {
	PieceCID string `db:"piece_cid"`
	FromCar  bool   `db:"from_car"`

	FirstCID    NullString `db:"first_cid"`
	StartOffset NullInt64  `db:"start_offset"`
	NumBlocks   int64      `db:"num_blocks"`

	PrevCID NullString `db:"prev_cid"`

	Err  *string
	Size int64
}

func (a *WebRPC) IPNIEntry(ctx context.Context, block cid.Cid) (*EntryInfo, error) {
	var ipniChunks []EntryInfo

	err := a.Deps.DB.Select(ctx, &ipniChunks, `SELECT 
			current.piece_cid, 
			current.from_car, 
			current.first_cid, 
			current.start_offset, 
			current.num_blocks, 
			prev.cid AS prev_cid
		FROM 
			ipni_chunks current
		LEFT JOIN 
			ipni_chunks prev 
		ON 
			current.piece_cid = prev.piece_cid AND
			current.is_pdp = prev.is_pdp AND
			current.chunk_num = prev.chunk_num + 1
		WHERE 
			current.cid = $1
		LIMIT 1;`, block.String())
	if err != nil {
		return nil, xerrors.Errorf("querying chunks with entry link %s: %w", block, err)
	}

	if len(ipniChunks) == 0 {
		return nil, xerrors.Errorf("no entry found for %s", block)
	}

	entry := ipniChunks[0]

	b, err := a.Deps.ServeChunker.GetEntry(ctx, block)
	if err != nil {
		entry.Err = new(err.Error())
	} else {
		entry.Size = int64(len(b))
	}

	return &entry, nil
}

func (a *WebRPC) IPNISetSkip(ctx context.Context, adCid cid.Cid, skip bool) error {
	n, err := a.Deps.DB.Exec(ctx, `UPDATE ipni SET is_skip = $1 WHERE ad_cid = $2`, skip, adCid.String())
	if err != nil {
		return xerrors.Errorf("updating ipni set: %w", err)
	}

	if n == 0 {
		return xerrors.Errorf("ipni set is zero")
	}

	return nil
}

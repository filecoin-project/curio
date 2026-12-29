package pdpv0

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/ipfs/go-cid"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/ipni/go-libipni/ingest/schema"
	"github.com/ipni/go-libipni/metadata"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/lib/ethchain"
	"github.com/filecoin-project/curio/lib/ipniplan"
	"github.com/filecoin-project/curio/lib/urlhelper"
	"github.com/filecoin-project/curio/market/ipni/ipniculib"
	"github.com/filecoin-project/curio/pdp"
	"github.com/filecoin-project/curio/pdp/contract"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

type PieceGCTask struct {
	cfg       *config.HTTPConfig
	db        *harmonydb.DB
	idx       IndexCleaner
	eth       ethchain.EthClient
	keepHours *config.Dynamic[int]
}

func NewPieceGCTask(cfg *config.HTTPConfig, db *harmonydb.DB, idx IndexCleaner, eth ethchain.EthClient, keepHours *config.Dynamic[int]) *PieceGCTask {
	return &PieceGCTask{
		cfg:       cfg,
		db:        db,
		idx:       idx,
		eth:       eth,
		keepHours: keepHours,
	}
}

func (t *PieceGCTask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	err = processPendingCleanup(ctx, t.db, t.eth)
	if err != nil {
		return false, err
	}
	if !stillOwned() {
		return false, nil
	}
	pieces, err := processIPNICleanup(ctx, t.db, t.cfg, t.keepHours)
	if err != nil {
		return false, err
	}
	if !stillOwned() {
		return false, nil
	}
	if err = processIndexCleanup(ctx, t.db, t.idx, pieces); err != nil {
		return false, err
	}
	return true, nil
}

func (t *PieceGCTask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (t *PieceGCTask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Max:  taskhelp.Max(1),
		Name: tasknames.PDPv0_PieceGC,
		Cost: resources.Resources{
			Cpu: 1,
			Gpu: 0,
			Ram: 64 << 20,
		},
		MaxFailures: 3,
		IAmBored:    harmonytask.SingletonTaskAdder(1*time.Hour, t),
	}
}

func (t *PieceGCTask) Adder(taskFunc harmonytask.AddTaskFunc) {}

var _ = harmonytask.Reg(&PieceGCTask{})
var _ harmonytask.TaskInterface = &PieceGCTask{}

func processPendingCleanup(ctx context.Context, db *harmonydb.DB, ethClient ethchain.EthClient) error {
	var pieces []struct {
		DataSetID int64  `db:"data_set"`
		PieceID   int64  `db:"piece_id"`
		RmTxHash  string `db:"rm_message_hash"`
	}

	err := db.Select(ctx, &pieces, `SELECT data_set, piece_id, rm_message_hash
		FROM pdp_data_set_pieces
		WHERE removed = TRUE 
		  AND rm_message_hash IS NOT NULL 
		LIMIT 10000`)
	if err != nil {
		return xerrors.Errorf("failed to select pending piece deletes: %w", err)
	}

	if len(pieces) == 0 {
		return nil
	}

	pdpAddress := contract.ContractAddresses().PDPVerifier

	verifier, err := contract.NewPDPVerifier(pdpAddress, ethClient)
	if err != nil {
		return xerrors.Errorf("failed to instantiate PDPVerifier contract: %w", err)
	}

	for _, piece := range pieces {
		live, err := verifier.PieceLive(contract.EthCallOpts(ctx), big.NewInt(piece.DataSetID), big.NewInt(piece.PieceID))
		if err != nil {
			return xerrors.Errorf("failed to check if piece is live: %w", err)
		}

		if !live {
			_, err = db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
				if err := pdp.ClearAddIntentForRemovedPiece(tx, piece.DataSetID, piece.PieceID); err != nil {
					return false, err
				}
				return true, nil
			}, harmonydb.OptionRetry())
			if err != nil {
				return xerrors.Errorf("failed to delete piece %d: %w", piece.PieceID, err)
			}
			log.Infow("deleted confirmed-removed piece from DB", "dataSetId", piece.DataSetID, "pieceId", piece.PieceID)
		}
	}

	return nil
}

type pieceCleanup struct {
	ID          int64  `db:"id"`
	PieceCID    string `db:"piece_cid"`
	PieceSize   int64  `db:"piece_padded_size"`
	PieceRef    int64  `db:"piece_ref"`
	RawSize     int64  `db:"piece_raw_size"`
	DeleteIndex bool
}

func processIPNICleanup(ctx context.Context, db *harmonydb.DB, cfg *config.HTTPConfig, keepHours *config.Dynamic[int]) ([]pieceCleanup, error) {

	hours := max(2, keepHours.Get())

	var pieces []pieceCleanup

	err := db.Select(ctx, &pieces, `SELECT
    										pr.id,
    										pr.piece_cid,
       										pp.piece_padded_size,
       										pp.piece_raw_size,
       										pr.piece_ref
										FROM pdp_piecerefs pr
										    JOIN parked_piece_refs ppr ON pr.piece_ref = ppr.ref_id
										    JOIN parked_pieces pp ON ppr.piece_id = pp.id
										WHERE pr.data_set_refcount = 0
										  AND pr.created_at <= TIMEZONE('UTC', NOW()) - ($1::BIGINT * INTERVAL '1 hour')
										  AND NOT EXISTS (
										      SELECT 1 FROM pdp_data_set_piece_adds a
										      WHERE a.pdp_pieceref = pr.id
										        AND a.pieces_added = FALSE
										        AND (a.add_message_ok IS NULL OR a.add_message_ok = TRUE)
										  )`, hours)
	if err != nil {
		return nil, xerrors.Errorf("failed to select pending piece deletes: %w", err)
	}

	if len(pieces) == 0 {
		return nil, nil
	}

	log.Infof("Cleaning up %d pieces not referenced by any datasets", len(pieces))

	var peerID string
	var privKeyBytes []byte
	err = db.QueryRow(ctx, `SELECT priv_key, peer_id FROM ipni_peerid WHERE sp_id = -2`).Scan(&privKeyBytes, &peerID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // IPNI not init yet
		}
		return nil, xerrors.Errorf("failed to get private ipni-libp2p key: %w", err)
	}

	pkey, err := crypto.UnmarshalPrivateKey(privKeyBytes)
	if err != nil {
		return nil, xerrors.Errorf("unmarshaling private key: %w", err)
	}

	var ready []pieceCleanup
	for _, piece := range pieces {
		// Create RM ad
		pcid1, err := cid.Parse(piece.PieceCID)
		if err != nil {
			return nil, xerrors.Errorf("failed to parse piece CID: %w", err)
		}
		pcidV2, err := commcid.PieceCidV2FromV1(pcid1, uint64(piece.RawSize))
		if err != nil {
			return nil, xerrors.Errorf("failed to construct piece cid v2: %w", err)
		}

		var skipLoop bool
		var cleanupReady bool
		failed := true
		for range 5 {
			comm, err := db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
				skipLoop = false
				cleanupReady = false
				piece.DeleteIndex = false
				var deletable bool
				err = tx.QueryRow(`SELECT EXISTS(
					SELECT 1 FROM pdp_piecerefs
					WHERE id = $1 AND data_set_refcount = 0
					  AND NOT EXISTS (
					      SELECT 1 FROM pdp_data_set_piece_adds a
					      WHERE a.pdp_pieceref = $1
					        AND a.pieces_added = FALSE
					        AND (a.add_message_ok IS NULL OR a.add_message_ok = TRUE)
					  )
				)`, piece.ID).Scan(&deletable)
				if err != nil {
					return false, xerrors.Errorf("failed to check if piece is referenced: %w", err)
				}

				if !deletable {
					skipLoop = true
					log.Debugf("Piece %s with pdp_piecerefs ID %d is referenced or has in-flight piece adds, skipping cleanup", piece.PieceCID, piece.ID)
					return false, nil
				}

				var skipCleanup bool
				err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pdp_piecerefs WHERE piece_cid = $1 AND id != $2 LIMIT 1)`, piece.PieceCID, piece.ID).Scan(&skipCleanup)
				if err != nil {
					return false, xerrors.Errorf("failed to check if piece is referenced: %w", err)
				}

				if skipCleanup {
					log.Debugf("Skipping IPNI removal ad for piece %s as it is referenced by another piece", piece.PieceCID)
					deleted, err := deletePieceRef(tx, piece)
					skipLoop = !deleted
					return deleted, err
				}

				var latest []struct {
					ContextID []byte `db:"context_id"`
					Metadata  []byte `db:"metadata"`
					IsRm      bool   `db:"is_rm"`
				}
				err = tx.Select(&latest, `SELECT context_id, metadata, is_rm
					FROM (
						SELECT DISTINCT ON (context_id) context_id, metadata, is_rm
						FROM ipni
						WHERE piece_cid = $1 AND piece_size = $2 AND provider = $3
						ORDER BY context_id, order_number DESC
					) latest
					ORDER BY context_id`, piece.PieceCID, piece.PieceSize, peerID)
				if err != nil {
					return false, xerrors.Errorf("querying previous advertisement: %w", err)
				}
				if len(latest) == 0 {
					log.Debugf("No previous advertisement for piece %s, skipping", piece.PieceCID)
					if err := ipniplan.ClearAds(tx, piece.PieceCID, piece.PieceSize); err != nil {
						return false, err
					}
					cleanupReady = true
					return true, nil
				}

				nLive := 0
				for _, ad := range latest {
					if !ad.IsRm {
						nLive++
					}
				}
				if nLive == 0 {
					log.Infof("Skipping removal ad for piece %s as every context is already removed", piece.PieceCID)
					if err := ipniplan.ClearAds(tx, piece.PieceCID, piece.PieceSize); err != nil {
						return false, err
					}
					piece.DeleteIndex = true
					cleanupReady = true
					return true, nil
				}

				var prev string
				err = tx.QueryRow(`SELECT head FROM ipni_head WHERE provider = $1`, peerID).Scan(&prev)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return false, xerrors.Errorf("querying previous head: %w", err)
				}

				u, err := urlhelper.GetExternalURL(cfg)
				if err != nil {
					return false, xerrors.Errorf("getting external URL for IPNI: %w", err)
				}
				addr, err := urlhelper.FromURLWithPort(u)
				if err != nil {
					return false, xerrors.Errorf("converting URL to multiaddr: %w", err)
				}
				log.Infow("Announcing piece removal to IPNI", "piece", piece.PieceCID, "provider", peerID, "addr", addr.String(), "contexts", nLive)

				chainPrev := prev
				for _, ad := range latest {
					if ad.IsRm {
						continue
					}
					next, inserted, err := chainRemovalAd(tx, pkey, chainPrev, peerID, addr.String(), ad.ContextID, ad.Metadata, pcidV2, piece.PieceCID, piece.PieceSize)
					if err != nil {
						return false, err
					}
					if !inserted {
						return false, nil
					}
					chainPrev = next
				}

				if err := ipniplan.ClearAds(tx, piece.PieceCID, piece.PieceSize); err != nil {
					return false, err
				}
				piece.DeleteIndex = true
				cleanupReady = true

				return true, nil

			}, harmonydb.OptionRetry())

			if err != nil {
				return nil, xerrors.Errorf("failed to create IPNI removal ad for piece %s: %w", piece.PieceCID, err)
			}

			if comm && cleanupReady {
				ready = append(ready, piece)
			}
			if comm || skipLoop {
				failed = false
				break
			}
		}

		if failed {
			log.Warnf("Failed to create IPNI removal ad for piece %s after 5 retries", piece.PieceCID)
		}
	}

	return ready, nil
}

// chainRemovalAd signs a removal for contextID and inserts it when the provider
// head is still prev. The caller holds tx. md is the metadata of the live
// advertisement being removed; each context is removed on its own. An empty
// prev means the provider has no head yet. The returned head is the new ad CID
// when inserted is true.
func chainRemovalAd(tx *harmonydb.Tx, pkey crypto.PrivKey, prev, peerID, addr string, contextID, md []byte, pieceV2 cid.Cid, pieceCID string, pieceSize int64) (string, bool, error) {
	if len(md) == 0 {
		var err error
		md, err = metadata.IpfsGatewayHttp{}.MarshalBinary()
		if err != nil {
			return "", false, xerrors.Errorf("marshaling metadata: %w", err)
		}
	}
	adv := schema.Advertisement{
		Provider:  peerID,
		ContextID: contextID,
		Metadata:  md,
		IsRm:      true,
		Entries:   schema.NoEntries,
		Addresses: []string{addr},
	}
	if prev != "" {
		prevCID, err := cid.Parse(prev)
		if err != nil {
			return "", false, xerrors.Errorf("parsing previous CID: %w", err)
		}
		adv.PreviousID = cidlink.Link{Cid: prevCID}
	}
	if err := adv.Sign(pkey); err != nil {
		return "", false, xerrors.Errorf("signing the advertisement: %w", err)
	}
	if err := adv.Validate(); err != nil {
		return "", false, xerrors.Errorf("validating the advertisement: %w", err)
	}
	adNode, err := adv.ToNode()
	if err != nil {
		return "", false, xerrors.Errorf("converting advertisement to node: %w", err)
	}
	ad, err := ipniculib.NodeToLink(adNode, schema.Linkproto)
	if err != nil {
		return "", false, xerrors.Errorf("converting advertisement to link: %w", err)
	}
	adCID := ad.(cidlink.Link).Cid.String()
	var inserted bool
	err = tx.QueryRow(`SELECT insert_ad_and_update_head_checked($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		adCID, adv.ContextID, md, pieceV2.String(), pieceCID, pieceSize, adv.IsRm, adv.Provider, strings.Join(adv.Addresses, "|"),
		adv.Signature, adv.Entries.String(), nullableText(prev)).Scan(&inserted)
	if err != nil {
		return "", false, xerrors.Errorf("adding advertisement to the database: %w", err)
	}
	return adCID, inserted, nil
}

func processIndexCleanup(ctx context.Context, db *harmonydb.DB, idx IndexCleaner, pieces []pieceCleanup) error {
	for _, piece := range pieces {
		var deletable, shared bool
		err := db.QueryRow(ctx, `SELECT
			pr.data_set_refcount = 0 AND NOT EXISTS (
				SELECT 1 FROM pdp_data_set_piece_adds a
				WHERE a.pdp_pieceref = pr.id AND a.pieces_added = FALSE
				  AND (a.add_message_ok IS NULL OR a.add_message_ok = TRUE)
			),
			EXISTS(SELECT 1 FROM pdp_piecerefs other WHERE other.piece_cid = pr.piece_cid AND other.id != pr.id)
			FROM pdp_piecerefs pr WHERE pr.id = $1`, piece.ID).Scan(&deletable, &shared)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return xerrors.Errorf("checking piece references before index cleanup: %w", err)
		}
		if !deletable {
			continue
		}

		if piece.DeleteIndex && !shared {
			pcid1, err := cid.Parse(piece.PieceCID)
			if err != nil {
				return xerrors.Errorf("failed to parse piece CID: %w", err)
			}
			pcidV2, err := commcid.PieceCidV2FromV1(pcid1, uint64(piece.RawSize))
			if err != nil {
				return xerrors.Errorf("failed to construct piece cid v2: %w", err)
			}

			err = idx.RemoveIndexes(ctx, pcid1)
			if err != nil {
				return xerrors.Errorf("failed to remove indexes for piece %s: %w", pcid1, err)
			}

			err = idx.RemoveIndexes(ctx, pcidV2)
			if err != nil {
				return xerrors.Errorf("failed to remove indexes for piece %s with piece cid %s: %w", piece.PieceCID, pcidV2, err)
			}

			err = idx.RemoveAggregateIndex(ctx, pcidV2)
			if err != nil {
				return xerrors.Errorf("failed to remove aggregate indexes for piece %s: %w", pcidV2, err)
			}
		}

		_, err = db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
			return deletePieceRef(tx, piece)
		}, harmonydb.OptionRetry())
		if err != nil {
			return xerrors.Errorf("finalizing cleanup for piece %s: %w", piece.PieceCID, err)
		}
	}

	return nil
}

// deletePieceRef removes a PDP ref and its parked ref only if no dataset or
// pending add still uses it. PiecePark handles the unreferenced piece's files.
func deletePieceRef(tx *harmonydb.Tx, piece pieceCleanup) (bool, error) {
	n, err := tx.Exec(`DELETE FROM pdp_piecerefs
		WHERE id = $1 AND data_set_refcount = 0
		  AND NOT EXISTS (
			SELECT 1 FROM pdp_data_set_piece_adds a
			WHERE a.pdp_pieceref = $1 AND a.pieces_added = FALSE
			  AND (a.add_message_ok IS NULL OR a.add_message_ok = TRUE)
		  )`, piece.ID)
	if err != nil {
		return false, xerrors.Errorf("failed to delete PDP piece ref id=%d: %w", piece.ID, err)
	}
	if n == 0 {
		return false, nil
	}
	if n != 1 {
		return false, xerrors.Errorf("expected to delete 1 row but deleted %d", n)
	}
	_, err = tx.Exec(`DELETE FROM parked_piece_refs WHERE ref_id = $1`, piece.PieceRef)
	if err != nil {
		return false, xerrors.Errorf("failed to delete parked piece ref %d: %w", piece.PieceRef, err)
	}
	return true, nil
}

func nullableText(v string) any {
	if v == "" {
		return nil
	}
	return v
}

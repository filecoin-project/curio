package indexing

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"

	"github.com/ipfs/go-cid"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/ipni/go-libipni/ingest/schema"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multihash"
	"github.com/yugabyte/pgx/v5"
	"golang.org/x/xerrors"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/lib/passcall"
	"github.com/filecoin-project/curio/lib/urlhelper"
	"github.com/filecoin-project/curio/market/indexstore"
	"github.com/filecoin-project/curio/market/ipni/chunker"
	"github.com/filecoin-project/curio/market/ipni/ipniculib"
	"github.com/filecoin-project/curio/market/ipni/types"
	"github.com/filecoin-project/curio/pdp/pieceacl"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

// PieceSpaceChecker reports open-pieces and acl-pieces membership for a piece CID v2.
type PieceSpaceChecker interface {
	PieceInSpaces(ctx context.Context, pc cid.Cid) (inOpen, inACL bool, err error)
}

const (
	PDP_v0_SP_ID = -2 // This is the SP ID for PDP in the IPNI table
)

type PDPV0IPNITask struct {
	db     *harmonydb.DB
	cfg    *config.CurioConfig
	max    taskhelp.Limiter
	idx    *indexstore.IndexStore
	spaces PieceSpaceChecker
}

func NewPDPV0IPNITask(db *harmonydb.DB, cfg *config.CurioConfig, max taskhelp.Limiter, idx *indexstore.IndexStore, spaces PieceSpaceChecker) *PDPV0IPNITask {
	return &PDPV0IPNITask{
		db:     db,
		cfg:    cfg,
		max:    max,
		idx:    idx,
		spaces: spaces,
	}
}

func (P *PDPV0IPNITask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	var tasks []struct {
		ID       int64  `db:"id"`
		PieceCID string `db:"piece_cid"`
		Size     int64  `db:"piece_padded_size"`
		RawSize  int64  `db:"piece_raw_size"`
		Prov     string `db:"peer_id"`
	}

	err = P.db.Select(ctx, &tasks, `
									SELECT
										pr.id,
										pr.piece_cid,
										pp.piece_padded_size,
										pp.piece_raw_size,
										ipni_peer.peer_id
									FROM
										pdp_piecerefs pr
									JOIN parked_piece_refs ppr ON pr.piece_ref = ppr.ref_id
									JOIN parked_pieces pp ON ppr.piece_id = pp.id
									CROSS JOIN ipni_peerid ipni_peer
									WHERE
										pr.ipni_task_id = $1
										AND ipni_peer.sp_id = $2`, taskID, PDP_v0_SP_ID)
	if err != nil {
		return false, xerrors.Errorf("getting ipni task params: %w", err)
	}

	if len(tasks) != 1 {
		return false, xerrors.Errorf("expected 1 ipni task params, got %d", len(tasks))
	}

	task := tasks[0]

	pcid, err := cid.Parse(task.PieceCID)
	if err != nil {
		return false, xerrors.Errorf("parsing piece CID: %w", err)
	}

	// Convert to PieceCIDv2 for IPNI ContextID
	pcidV2, err := commcid.PieceCidV2FromV1(pcid, uint64(task.RawSize))
	if err != nil {
		return false, xerrors.Errorf("converting piece CID to v2: %w", err)
	}

	var latestIsRm bool
	var latestCtx []byte
	err = P.db.QueryRow(ctx, `SELECT is_rm, context_id FROM ipni WHERE piece_cid = $1 AND piece_size = $2 ORDER BY order_number DESC LIMIT 1`, task.PieceCID, task.Size).Scan(&latestIsRm, &latestCtx)
	hasLatest := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, xerrors.Errorf("checking if piece is already published: %w", err)
	}

	// Legacy private ads used flags 0x03. Replace each once; pieces do not move between spaces.
	legacy := hasLatest && !latestIsRm && types.ContextEncrypted(latestCtx, pcidV2)
	if hasLatest && !latestIsRm && !legacy {
		_, err = P.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			if err := P.recordCompletion(tx, taskID, task.ID); err != nil {
				return false, xerrors.Errorf("recording IPNI task completion: %w", err)
			}
			return true, nil
		})
		if err != nil {
			return false, err
		}
		ilog.Infow("IPNI task already published", "task_id", taskID, "piece_cid", task.PieceCID)
		return true, nil
	}

	var secureMeta, privateIndex bool
	if legacy {
		secureMeta, privateIndex = true, true
	} else {
		secureMeta, privateIndex, err = P.pieceSecure(ctx, pcidV2, task.ID)
		if err != nil {
			return false, err
		}
	}

	md, err := types.BuildPieceMetadata(secureMeta)
	if err != nil {
		return false, xerrors.Errorf("marshaling metadata: %w", err)
	}

	// ContextID carries piece identity + payload bit only. Secure lives in Metadata.
	pi := &types.PdpIpniContext{
		PieceCID: pcidV2,
		Flags:    types.PDP_IPNI_FLAG_PAYLOAD,
	}

	iContext, err := pi.Marshal()
	if err != nil {
		return false, xerrors.Errorf("marshaling piece info: %w", err)
	}

	hashRange := P.idx.GetPieceHashRange
	if privateIndex {
		hashRange = P.idx.GetPrivatePieceHashRange
	}

	chk := chunker.NewInitialChunker()
	offset := multihash.Multihash{0}
	ostr := offset.String()

	for {
		// Get the next EntriesChunkSize+1 (16384+1) entries for chunking
		// Use pcidv2 because indexStore resolves the appropriate v1 or v2 index
		mhs, err := hashRange(ctx, pcidV2, offset, chunker.EntriesChunkSize+1, false)
		if err != nil {
			return false, xerrors.Errorf("getting piece hashes: %w", err)
		}

		if offset.String() == ostr && len(mhs) == 0 {
			return false, xerrors.Errorf("no index record found for piece %s", pcidV2.String())
		}

		if len(mhs) <= chunker.EntriesChunkSize && len(mhs) > 0 {
			// Send EntriesChunkSize (16384) or less entries for chunking
			err = chk.Accept(mhs)
			if err != nil {
				return false, xerrors.Errorf("adding index to chunk: %w", err)
			}
			break
		}

		if len(mhs) == chunker.EntriesChunkSize+1 {
			// Send EntriesChunkSize (16384) entries for chunking
			err = chk.Accept(mhs[:len(mhs)-1])
			if err != nil {
				return false, xerrors.Errorf("adding index to chunk: %w", err)
			}
			// Use the last entry as the offset for the next iteration
			offset = mhs[len(mhs)-1]
			continue
		}

		return false, xerrors.Errorf("number of index records is not expected: %d", len(mhs))
	}

	// make sure we still own the task before writing to the database
	if !stillOwned() {
		return false, nil
	}

	// Note: Till now we were saving everything with pcid1 and from now on it would be pcid2
	// server-chunker is backward compatible-aware so older pcid1 should still be served fine
	lnk, err := chk.Finish(ctx, P.db, pcidV2, false)
	if err != nil {
		return false, xerrors.Errorf("chunking CAR multihash iterator: %w", err)
	}

	for range ipniHeadCASRetries {
		if !stillOwned() {
			return false, nil
		}

		var prev string
		err = P.db.QueryRow(ctx, `SELECT head FROM ipni_head WHERE provider = $1`, task.Prov).Scan(&prev)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, xerrors.Errorf("querying previous head: %w", err)
		}

		var privKey []byte
		err = P.db.QueryRow(ctx, `SELECT priv_key FROM ipni_peerid WHERE sp_id = $1`, PDP_v0_SP_ID).Scan(&privKey)
		if err != nil {
			return false, xerrors.Errorf("failed to get private ipni-libp2p key: %w", err)
		}

		pkey, err := crypto.UnmarshalPrivateKey(privKey)
		if err != nil {
			return false, xerrors.Errorf("unmarshaling private key: %w", err)
		}

		u, err := urlhelper.GetExternalURL(&P.cfg.HTTP)
		if err != nil {
			return false, xerrors.Errorf("getting external URL for IPNI: %w", err)
		}
		addr, err := urlhelper.FromURLWithPort(u)
		if err != nil {
			return false, xerrors.Errorf("converting URL to multiaddr: %w", err)
		}
		addrs := []string{addr.String()}
		if legacy {
			ilog.Infow("Replacing legacy encrypted IPNI ad", "piece", pi.PieceCID, "provider", task.Prov, "addr", addr.String(), "task", taskID)
		} else {
			ilog.Infow("Announcing piece to IPNI", "piece", pi.PieceCID, "provider", task.Prov, "addr", addr.String(), "task", taskID)
		}

		var publicMD []byte
		if legacy {
			publicMD, err = types.BuildPieceMetadata(false)
			if err != nil {
				return false, xerrors.Errorf("marshaling removal metadata: %w", err)
			}
		}

		comm, err := P.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			chainPrev := prev
			if legacy {
				// Removal retires the encrypted ContextID. The replacement below is the fixed ad.
				rm := schema.Advertisement{
					Provider:  task.Prov,
					Entries:   schema.NoEntries,
					ContextID: latestCtx,
					Metadata:  publicMD,
					IsRm:      true,
					Addresses: addrs,
				}
				rmCID, inserted, err := insertSignedAd(tx, pkey, chainPrev, &rm, pcidV2.String(), task.PieceCID, task.Size)
				if err != nil {
					return false, err
				}
				if !inserted {
					return false, nil
				}
				chainPrev = rmCID
			}

			adv := schema.Advertisement{
				Provider:  task.Prov,
				Entries:   lnk,
				ContextID: iContext,
				Metadata:  md,
				IsRm:      false,
				Addresses: addrs,
			}
			_, inserted, err := insertSignedAd(tx, pkey, chainPrev, &adv, pcidV2.String(), task.PieceCID, task.Size)
			if err != nil {
				return false, err
			}
			if !inserted {
				return false, nil
			}

			if err := P.recordCompletion(tx, taskID, task.ID); err != nil {
				return false, xerrors.Errorf("recording IPNI task completion: %w", err)
			}
			return true, nil
		})
		if err != nil {
			return false, xerrors.Errorf("store IPNI success: %w", err)
		}

		if comm {
			ilog.Infow("IPNI task complete", "task_id", taskID, "piece_cid", task.PieceCID)
			return true, nil
		}
	}
	return false, xerrors.Errorf("failed to publish piece to IPNI after %d attempts", ipniHeadCASRetries)
}

// pieceSecure decides Metadata secure and private-index chunking for pcidV2.
// Secure Metadata follows acl-pieces membership. When the piece is in neither
// space, both flags follow indexing: every linked data set already has acl = 1.
// NULL acl is not secured and is not resolved from chain. The caller passes a
// piece CID v2 and the pdp_piecerefs.id used for the ACL link lookup.
func (P *PDPV0IPNITask) pieceSecure(ctx context.Context, pcidV2 cid.Cid, pdpPieceRefID int64) (secureMeta, privateIndex bool, err error) {
	var inOpen, inACL bool
	if P.spaces != nil {
		inOpen, inACL, err = P.spaces.PieceInSpaces(ctx, pcidV2)
		if err != nil {
			return false, false, xerrors.Errorf("checking piece hash spaces: %w", err)
		}
	}
	unplaced := !inOpen && !inACL
	var unplacedRestricted bool
	if unplaced {
		links, err := pieceacl.ByPDPPieceRefID(ctx, P.db, pdpPieceRefID)
		if err != nil {
			return false, false, err
		}
		unplacedRestricted = pieceacl.EverySecured(links)
	}
	secureMeta, privateIndex = types.DecideIPNISecure(inOpen, inACL, unplacedRestricted)
	return secureMeta, privateIndex, nil
}

// insertSignedAd chains adv onto prev and inserts it when ipni_head is still prev.
// The caller has set Provider, Addresses, Entries, ContextID, Metadata, and IsRm,
// and holds the transaction. An empty prev is the provider's first advertisement.
func insertSignedAd(tx *harmonydb.Tx, pkey crypto.PrivKey, prev string, adv *schema.Advertisement, pieceCIDV2, pieceCID string, pieceSize int64) (string, bool, error) {
	adv.PreviousID = nil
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
		adCID, adv.ContextID, adv.Metadata, pieceCIDV2, pieceCID, pieceSize, adv.IsRm, adv.Provider, strings.Join(adv.Addresses, "|"),
		adv.Signature, adv.Entries.String(), nullableText(prev)).Scan(&inserted)
	if err != nil {
		return "", false, xerrors.Errorf("adding advertisement to the database: %w", err)
	}
	return adCID, inserted, nil
}

func (P *PDPV0IPNITask) recordCompletion(tx *harmonydb.Tx, taskID harmonytask.TaskID, id int64) error {
	n, err := tx.Exec(`UPDATE pdp_piecerefs SET needs_ipni = FALSE, ipni_task_id = NULL, advertisement_created_at = NOW() 
									WHERE id = $1 AND ipni_task_id = $2`, id, taskID) // We don't care that ad already existed, let's mark created_at as now() for new ref
	if err != nil {
		return xerrors.Errorf("store indexing success: updating pipeline: %w", err)
	}
	if n != 1 {
		return xerrors.Errorf("store indexing success: updated %d rows", n)
	}
	return nil
}

func (P *PDPV0IPNITask) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	return ids, nil
}

func (P *PDPV0IPNITask) TypeDetails() harmonytask.TaskTypeDetails {
	return harmonytask.TaskTypeDetails{
		Name:      tasknames.PDPv0_IPNI,
		MayFollow: []string{tasknames.PDPv0_Indexing},
		Cost: resources.Resources{
			Cpu: 0,
			Ram: 1 << 30,
		},
		MaxFailures: 3,
		IAmBored: passcall.Every(30*time.Second, func(taskFunc harmonytask.AddTaskFunc) error {
			return P.schedule(context.Background(), taskFunc)
		}),
		Max: P.max,
	}
}

func (P *PDPV0IPNITask) schedule(ctx context.Context, taskFunc harmonytask.AddTaskFunc) error {
	n, err := P.db.Exec(ctx, `UPDATE pdp_piecerefs SET ipni_task_id = NULL
		WHERE needs_ipni = TRUE AND ipni_task_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM harmony_task t WHERE t.id = ipni_task_id)`)
	if err != nil {
		return xerrors.Errorf("reclaiming stranded PDP IPNI piecerefs: %w", err)
	}
	if n > 0 {
		ilog.Infow("reclaimed stranded PDP IPNI piecerefs", "count", n)
	}

	n, err = P.requeueLegacyPrivateAds(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		ilog.Infow("requeued legacy encrypted IPNI ads", "count", n)
	}

	// schedule submits
	for {
		stop := true
		taskFunc(func(id harmonytask.TaskID, tx *harmonydb.Tx) (shouldCommit bool, seriousError error) {
			var pendings []struct {
				ID int64 `db:"id"`
			}

			err := tx.Select(&pendings, `SELECT id FROM pdp_piecerefs
												WHERE ipni_task_id IS NULL
												AND needs_ipni = TRUE
												ORDER BY created_at ASC LIMIT 1;`)
			if err != nil {
				return false, xerrors.Errorf("getting PDP pending indexing tasks: %w", err)
			}

			if len(pendings) == 0 {
				ilog.Debug("No pending PDP IPNI tasks found")
				return false, nil
			}

			// Setup PDP IPNI private key if this is our first IPNI task
			if _, err := PDPInitProvider(tx); err != nil {
				return false, xerrors.Errorf("initializing PDP IPNI provider: %w", err)
			}

			pending := pendings[0]
			n, err := tx.Exec(`UPDATE pdp_piecerefs SET ipni_task_id = $1
						 WHERE ipni_task_id IS NULL AND id = $2`, id, pending.ID)
			if err != nil {
				return false, xerrors.Errorf("updating PDP ipni task id: %w", err)
			}
			if n == 0 {
				return false, nil // Another task already claimed this piece
			}

			ilog.Debugf("PDP IPNI task scheduled for pending IPNI task %d", pending.ID)

			stop = false
			return true, nil
		})
		if stop {
			return nil
		}
	}
}

func (P *PDPV0IPNITask) Adder(taskFunc harmonytask.AddTaskFunc) {}

// legacyEncryptedContextByte is PDP_IPNI_FLAG_PAYLOAD|PDP_IPNI_FLAG_ENCRYPTED.
// ipni_legacy_encrypted_context uses the same literal.
const legacyEncryptedContextByte = int(types.PDP_IPNI_FLAG_PAYLOAD | types.PDP_IPNI_FLAG_ENCRYPTED)

// requeueLegacyPrivateAds marks piecerefs whose latest ad still has the encrypted
// ContextID byte so the task publishes one removal and one replacement.
// A migrated piece's latest ad drops that byte, so it no longer matches.
func (P *PDPV0IPNITask) requeueLegacyPrivateAds(ctx context.Context) (int, error) {
	// $1 is legacyEncryptedContextByte, the same flags byte as ipni_legacy_encrypted_context.
	n, err := P.db.Exec(ctx, `
		WITH legacy AS (
			SELECT piece_cid, piece_size, max(order_number) AS order_number
			FROM ipni
			WHERE is_rm = FALSE
			  AND octet_length(context_id) >= 1
			  AND get_byte(context_id, 0) = $1
			GROUP BY piece_cid, piece_size
		)
		UPDATE pdp_piecerefs pr
		SET needs_ipni = TRUE
		FROM parked_piece_refs ppr, parked_pieces pp, legacy l
		WHERE pr.piece_ref = ppr.ref_id
		  AND pp.id = ppr.piece_id
		  AND l.piece_cid = pr.piece_cid
		  AND l.piece_size = pp.piece_padded_size
		  AND pr.needs_ipni = FALSE
		  AND pr.ipni_task_id IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM ipni newer
			WHERE newer.piece_cid = l.piece_cid
			  AND newer.piece_size = l.piece_size
			  AND newer.order_number > l.order_number
		  )`, legacyEncryptedContextByte)
	if err != nil {
		return 0, xerrors.Errorf("requeueing legacy encrypted IPNI ads: %w", err)
	}
	return n, nil
}

// The ipni provider key for pdp is at PDP_v0_SP_ID
func PDPInitProvider(tx *harmonydb.Tx) (peer.ID, error) {
	var peerID string
	err := tx.QueryRow(`SELECT peer_id FROM ipni_peerid WHERE sp_id = $1`, PDP_v0_SP_ID).Scan(&peerID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", xerrors.Errorf("failed to get private libp2p key: %w", err)
		}

		// generate the ipni provider key
		pk, _, err := crypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			return "", xerrors.Errorf("failed to generate a new key: %w", err)
		}

		privKey, err := crypto.MarshalPrivateKey(pk)
		if err != nil {
			return "", xerrors.Errorf("failed to marshal the private key: %w", err)
		}

		pid, err := peer.IDFromPublicKey(pk.GetPublic())
		if err != nil {
			return "", xerrors.Errorf("getting peer ID: %w", err)
		}
		peerID = pid.String()

		n, err := tx.Exec(`INSERT INTO ipni_peerid (priv_key, peer_id, sp_id) VALUES ($1, $2, $3)`, privKey, peerID, PDP_v0_SP_ID)
		if err != nil {
			return "", xerrors.Errorf("failed to insert the key into DB: %w", err)
		}

		if n == 0 {
			return "", xerrors.Errorf("failed to insert the key into db")
		}
	}
	pid, err := peer.Decode(peerID)
	if err != nil {
		return "", xerrors.Errorf("decoding peer ID: %w", err)
	}
	return pid, nil
}

var _ harmonytask.TaskInterface = &PDPV0IPNITask{}
var _ = harmonytask.Reg(&PDPV0IPNITask{})

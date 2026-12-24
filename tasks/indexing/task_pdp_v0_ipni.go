package indexing

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/ipld/go-ipld-prime"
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
	"github.com/filecoin-project/curio/lib/hashfolder"
	"github.com/filecoin-project/curio/lib/ipniplan"
	"github.com/filecoin-project/curio/lib/passcall"
	"github.com/filecoin-project/curio/lib/urlhelper"
	"github.com/filecoin-project/curio/market/indexstore"
	"github.com/filecoin-project/curio/market/ipni/chunker"
	"github.com/filecoin-project/curio/market/ipni/ipniculib"
	"github.com/filecoin-project/curio/market/ipni/types"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

const (
	PDP_v0_SP_ID = -2 // This is the SP ID for PDP in the IPNI table
)

type PDPV0IPNITask struct {
	db  *harmonydb.DB
	cfg *config.CurioConfig
	max taskhelp.Limiter
	idx *indexstore.IndexStore
	hs  *hashfolder.Cluster
}

func NewPDPV0IPNITask(db *harmonydb.DB, cfg *config.CurioConfig, max taskhelp.Limiter, idx *indexstore.IndexStore, hs *hashfolder.Cluster) *PDPV0IPNITask {
	return &PDPV0IPNITask{
		db:  db,
		cfg: cfg,
		max: max,
		idx: idx,
		hs:  hs,
	}
}

func (P *PDPV0IPNITask) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	var tasks []struct {
		ID       int64  `db:"id"`
		PieceCID string `db:"piece_cid"`
		Size     int64  `db:"piece_padded_size"`
		RawSize  int64  `db:"piece_raw_size"`
		Prov     string `db:"peer_id"`
		Epoch    int64  `db:"ipni_epoch"`
	}

	err = P.db.Select(ctx, &tasks, `
									SELECT
										pr.id,
										pr.piece_cid,
										pp.piece_padded_size,
										pp.piece_raw_size,
										ipni_peer.peer_id,
										pr.ipni_epoch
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

	pcidV2, err := commcid.PieceCidV2FromV1(pcid, uint64(task.RawSize))
	if err != nil {
		return false, xerrors.Errorf("converting piece CID to v2: %w", err)
	}

	recorded, err := ipniplan.LoadAds(ctx, P.db, task.PieceCID, task.Size)
	if err != nil {
		return false, err
	}

	live, err := P.loadLiveContexts(ctx, task.PieceCID, task.Size, task.Prov)
	if err != nil {
		return false, err
	}

	step := planIPNIStep(recorded, live)
	if step.noop {
		_, err = P.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			if err := P.recordCompletion(tx, taskID, task.ID, false, task.Epoch); err != nil {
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

	// 0x0922 selects /download/{cid} for the CID that was looked up (piece CID or root).
	// Every ad for this provider carries the host root, so a later public ad cannot replace the retrieval address.
	var lnk ipld.Link
	md := step.metadata
	if step.publish {
		if step.recorded.EntriesKind == ipniplan.ENTRIES_PAYLOAD {
			lnk, err = P.chunkPieceEntries(ctx, pcidV2, stillOwned)
		} else {
			mh, merr := ipniplan.ExplicitMultihash(step.recorded.Entries)
			if merr != nil {
				return false, merr
			}
			lnk, err = P.chunkExplicit(ctx, pcidV2, []multihash.Multihash{mh}, step.recorded.Slot, stillOwned)
		}
		if err != nil {
			return false, err
		}
		if lnk == nil {
			return false, nil
		}
		if len(md) == 0 {
			md = step.recorded.Metadata
		}
	} else {
		lnk = schema.NoEntries
		if len(md) == 0 {
			md, err = types.BuildPieceMetadata(false)
			if err != nil {
				return false, xerrors.Errorf("marshaling removal metadata: %w", err)
			}
		}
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

		host, err := urlhelper.GetExternalURL(&P.cfg.HTTP)
		if err != nil {
			return false, xerrors.Errorf("getting external URL for IPNI: %w", err)
		}
		addr, err := urlhelper.FromURLWithPort(host)
		if err != nil {
			return false, xerrors.Errorf("converting URL to multiaddr: %w", err)
		}
		addrs := []string{addr.String()}
		if step.publish {
			ilog.Infow("Announcing piece to IPNI", "piece", pcidV2, "provider", task.Prov, "addr", addr.String(), "task", taskID)
		} else {
			ilog.Infow("Removing IPNI context", "piece", pcidV2, "provider", task.Prov, "addr", addr.String(), "task", taskID)
		}

		comm, err := P.db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
			adv := schema.Advertisement{
				Provider:  task.Prov,
				Entries:   lnk,
				ContextID: step.contextID,
				Metadata:  md,
				IsRm:      !step.publish,
				Addresses: addrs,
			}
			_, inserted, err := insertSignedAd(tx, pkey, prev, &adv, pcidV2.String(), task.PieceCID, task.Size)
			if err != nil {
				return false, err
			}
			if !inserted {
				return false, nil
			}

			if err := P.recordCompletion(tx, taskID, task.ID, step.again, task.Epoch); err != nil {
				return false, xerrors.Errorf("recording IPNI task completion: %w", err)
			}
			return true, nil
		})
		if err != nil {
			return false, xerrors.Errorf("store IPNI success: %w", err)
		}

		if comm {
			ilog.Infow("IPNI task complete", "task_id", taskID, "piece_cid", task.PieceCID, "publish", step.publish, "again", step.again)
			return true, nil
		}
	}
	return false, xerrors.Errorf("failed to publish piece to IPNI after %d attempts", ipniHeadCASRetries)
}

// chunkPieceEntries builds the public payload advertisement entries for pcidV2.
// A nil link with a nil error means the caller lost task ownership before the write.
func (P *PDPV0IPNITask) chunkPieceEntries(ctx context.Context, pcidV2 cid.Cid, stillOwned func() bool) (ipld.Link, error) {
	chk := chunker.NewInitialChunker()
	if err := chunkPublicPayload(ctx, chk, pcidV2, P.idx.GetPieceHashRange); err != nil {
		return nil, err
	}

	if !stillOwned() {
		return nil, nil
	}

	lnk, err := chk.Finish(ctx, P.db, pcidV2, false)
	if err != nil {
		return nil, xerrors.Errorf("chunking IPNI entries: %w", err)
	}
	return lnk, nil
}

// chunkExplicit writes one explicit multihash chain for pcidV2 at slot.
// The caller passes the entry hashes and a slot that does not collide with another chain.
// A nil link with a nil error means the caller lost task ownership before the write.
func (P *PDPV0IPNITask) chunkExplicit(ctx context.Context, pcidV2 cid.Cid, entries []multihash.Multihash, slot int, stillOwned func() bool) (ipld.Link, error) {
	if len(entries) == 0 {
		return nil, xerrors.Errorf("explicit IPNI chunk for %s has no entries", pcidV2)
	}
	chk := chunker.NewInitialChunker()
	if err := chk.Accept(entries); err != nil {
		return nil, xerrors.Errorf("adding explicit entries to chunk: %w", err)
	}
	if !stillOwned() {
		return nil, nil
	}
	lnk, err := chk.FinishSlot(ctx, P.db, pcidV2, true, slot)
	if err != nil {
		return nil, xerrors.Errorf("chunking explicit IPNI entries: %w", err)
	}
	return lnk, nil
}

// chunkPublicPayload feeds the public CAR index into chk, one entries chunk at a time.
// The caller passes a piece CID v2 and the public hash-range reader. An empty index is an error.
func chunkPublicPayload(ctx context.Context, chk *chunker.InitialChunker, pcidV2 cid.Cid, hashRange func(context.Context, cid.Cid, multihash.Multihash, int64, bool) ([]multihash.Multihash, error)) error {
	offset := multihash.Multihash{0}
	ostr := offset.String()

	for {
		mhs, err := hashRange(ctx, pcidV2, offset, chunker.EntriesChunkSize+1, false)
		if err != nil {
			return xerrors.Errorf("getting piece hashes: %w", err)
		}

		if offset.String() == ostr && len(mhs) == 0 {
			return xerrors.Errorf("no index record found for piece %s", pcidV2.String())
		}

		if len(mhs) <= chunker.EntriesChunkSize && len(mhs) > 0 {
			if err = chk.Accept(mhs); err != nil {
				return xerrors.Errorf("adding index to chunk: %w", err)
			}
			return nil
		}

		if len(mhs) == chunker.EntriesChunkSize+1 {
			if err = chk.Accept(mhs[:len(mhs)-1]); err != nil {
				return xerrors.Errorf("adding index to chunk: %w", err)
			}
			offset = mhs[len(mhs)-1]
			continue
		}

		return xerrors.Errorf("number of index records is not expected: %d", len(mhs))
	}
}

// contextAd is the latest advertisement for one ContextID from one provider.
type contextAd struct {
	contextID []byte
	found     bool
	isRm      bool
	metadata  []byte
}

// live reports whether indexers still have this context.
func (a contextAd) live() bool { return a.found && !a.isRm }

// ipniStep is the one advertisement this run publishes.
// publish is false for a removal. again means another run is still owed.
// noop means the recorded ads are already published.
// recorded is set when publish is true.
type ipniStep struct {
	publish   bool
	again     bool
	noop      bool
	contextID []byte
	metadata  []byte
	recorded  ipniplan.Ad
}

// loadLiveContexts reads the newest ad of every context for this provider and piece.
func (P *PDPV0IPNITask) loadLiveContexts(ctx context.Context, pieceCID string, pieceSize int64, provider string) ([]contextAd, error) {
	rows, err := P.db.Query(ctx, `SELECT context_id, metadata, is_rm
		FROM (
			SELECT DISTINCT ON (context_id) context_id, metadata, is_rm
			FROM ipni
			WHERE piece_cid = $1 AND piece_size = $2 AND provider = $3
			ORDER BY context_id, order_number DESC
		) latest
		ORDER BY context_id`, pieceCID, pieceSize, provider)
	if err != nil {
		return nil, xerrors.Errorf("loading IPNI contexts for piece %s: %w", pieceCID, err)
	}
	defer rows.Close()

	var out []contextAd
	for rows.Next() {
		var ad contextAd
		if err := rows.Scan(&ad.contextID, &ad.metadata, &ad.isRm); err != nil {
			return nil, xerrors.Errorf("reading IPNI contexts for piece %s: %w", pieceCID, err)
		}
		ad.found = true
		out = append(out, ad)
	}
	if err := rows.Err(); err != nil {
		return nil, xerrors.Errorf("reading IPNI contexts for piece %s: %w", pieceCID, err)
	}
	return out, nil
}

// planIPNIStep chooses the one advertisement this run publishes.
// Removals of live contexts that are not in the recorded plan come first. A recorded ad is
// satisfied only when a live ad matches its context and metadata.
func planIPNIStep(recorded []ipniplan.Ad, live []contextAd) ipniStep {
	byCtx := make(map[string]ipniplan.Ad, len(recorded))
	for _, ad := range recorded {
		byCtx[string(ad.ContextID)] = ad
	}

	var queue []ipniStep
	for _, published := range live {
		if !published.live() {
			continue
		}
		if _, ok := byCtx[string(published.contextID)]; ok {
			continue
		}
		queue = append(queue, ipniStep{
			publish:   false,
			contextID: published.contextID,
			metadata:  published.metadata,
		})
	}
	for _, ad := range recorded {
		if adSatisfied(ad, live) {
			continue
		}
		queue = append(queue, ipniStep{
			publish:   true,
			contextID: ad.ContextID,
			metadata:  ad.Metadata,
			recorded:  ad,
		})
	}
	if len(queue) == 0 {
		return ipniStep{noop: true}
	}
	queue[0].again = len(queue) > 1
	return queue[0]
}

// adSatisfied reports whether live already has recorded's context with matching metadata.
func adSatisfied(recorded ipniplan.Ad, live []contextAd) bool {
	for _, published := range live {
		if !published.live() {
			continue
		}
		if bytes.Equal(published.contextID, recorded.ContextID) && bytes.Equal(published.metadata, recorded.Metadata) {
			return true
		}
	}
	return false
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

// recordCompletion clears the IPNI claim on id. keep leaves needs_ipni set so
// another run can publish the other context. epoch is the ipni_epoch read with
// the claim. A placement that bumped the epoch keeps needs_ipni and only the
// claim is cleared. The caller owns taskID for that row.
func (P *PDPV0IPNITask) recordCompletion(tx *harmonydb.Tx, taskID harmonytask.TaskID, id int64, keep bool, epoch int64) error {
	n, err := tx.Exec(`UPDATE pdp_piecerefs SET needs_ipni = $3, ipni_task_id = NULL, advertisement_created_at = NOW()
									WHERE id = $1 AND ipni_task_id = $2 AND ipni_epoch = $4`, id, taskID, keep, epoch)
	if err != nil {
		return xerrors.Errorf("store indexing success: updating pipeline: %w", err)
	}
	if n == 1 {
		return nil
	}
	n, err = tx.Exec(`UPDATE pdp_piecerefs SET ipni_task_id = NULL
		WHERE id = $1 AND ipni_task_id = $2 AND ipni_epoch <> $3`, id, taskID, epoch)
	if err != nil {
		return xerrors.Errorf("releasing IPNI claim after a new placement: %w", err)
	}
	if n == 1 {
		return nil
	}
	return xerrors.Errorf("store indexing success: updated %d rows", n)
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
		IAmBored: passcall.Every(5*time.Second, func(taskFunc harmonytask.AddTaskFunc) error {
			return P.schedule(context.Background(), taskFunc)
		}),
		Max: taskhelp.Max(50),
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

	if err := ipniplan.RecordMissingIPNIPlans(ctx, P.db, P.hs); err != nil {
		return err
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
												AND needs_indexing = FALSE
												AND ipni_plan_epoch > 0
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
						 WHERE ipni_task_id IS NULL AND id = $2
						   AND ipni_plan_epoch > 0`, id, pending.ID)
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

// requeueLegacyPrivateAds marks piecerefs whose latest ad from this provider
// still has the encrypted ContextID byte so the task publishes a removal.
// Only rows with a plan are claimed. A migrated piece's latest ad drops that byte.
func (P *PDPV0IPNITask) requeueLegacyPrivateAds(ctx context.Context) (int, error) {
	n, err := P.db.Exec(ctx, `
		WITH legacy AS (
			SELECT piece_cid, piece_size, max(order_number) AS order_number
			FROM (
				SELECT provider, piece_cid, piece_size, order_number
				FROM ipni
				WHERE is_rm = FALSE
				  AND octet_length(context_id) >= 1
				  AND get_byte(context_id, 0) = 3
				OFFSET 0
			) enc
			WHERE provider = (SELECT peer_id FROM ipni_peerid WHERE sp_id = $1)
			GROUP BY piece_cid, piece_size
		)
		UPDATE pdp_piecerefs pr
		SET needs_ipni = TRUE
		FROM parked_piece_refs ppr, parked_pieces pp, legacy l
		WHERE EXISTS (SELECT 1 FROM legacy)
		  AND pr.piece_ref = ppr.ref_id
		  AND pp.id = ppr.piece_id
		  AND l.piece_cid = pr.piece_cid
		  AND l.piece_size = pp.piece_padded_size
		  AND pr.needs_ipni = FALSE
		  AND pr.ipni_task_id IS NULL
		  AND pr.ipni_plan_epoch > 0
		  AND NOT EXISTS (
			SELECT 1 FROM ipni newer
			WHERE newer.piece_cid = l.piece_cid
			  AND newer.piece_size = l.piece_size
			  AND newer.provider = (SELECT peer_id FROM ipni_peerid WHERE sp_id = $1)
			  AND newer.order_number > l.order_number
		  )`, PDP_v0_SP_ID)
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

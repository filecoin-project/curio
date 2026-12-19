package ipniplan

import (
	"context"
	"time"

	"github.com/ipfs/go-cid"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/hashfolder"
)

// SyncFromCluster writes the IPNI ad plan from current hash-space membership.
// The caller has finished placing or removing hash-space files for this piece
// (add-piece / remove-piece paths).
//
// A piece held only by data sets without withIPFSIndexing gets the ads that name
// the piece CID and no payload or root ads, so nothing is indexed for it. Any
// other piece gets its full plan once it is indexed, and is a no-op before that.
func SyncFromCluster(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pieceCID string, rawSize, paddedSize int64) error {
	return syncFromCluster(ctx, db, hs, pieceCID, rawSize, paddedSize, false, indexClaim{})
}

// SyncPieceOnly writes the piece-CID-only plan for a piece whose bytes cannot be
// indexed, such as an opted-in piece that is not an error-free CAR, and drops any
// indexing still queued for it.
func SyncPieceOnly(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pieceCID string, rawSize, paddedSize int64) error {
	return syncFromCluster(ctx, db, hs, pieceCID, rawSize, paddedSize, true, indexClaim{})
}

// SyncPieceOnlyClaimed is SyncPieceOnly for the indexing task that owns refID.
// The claim check and the plan write are one transaction. A claim that no longer
// owns the row writes nothing.
func SyncPieceOnlyClaimed(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pieceCID string, rawSize, paddedSize, refID, taskID int64) error {
	return syncFromCluster(ctx, db, hs, pieceCID, rawSize, paddedSize, true, indexClaim{refID: refID, taskID: taskID})
}

// indexClaim is an indexing task's ownership of one pdp_piecerefs row.
// A zero refID means the caller is not holding a claim.
type indexClaim struct {
	refID  int64
	taskID int64
}

func (c indexClaim) held() bool { return c.refID != 0 }

// syncFromCluster is SyncFromCluster. forcePieceOnly forces the piece-CID-only plan
// for bytes that cannot be indexed. An opted-out piece is checked again in the
// transaction that writes that plan. claim, when held, is checked in that same
// transaction, and a miss writes nothing.
func syncFromCluster(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pieceCID string, rawSize, paddedSize int64, forcePieceOnly bool, claim indexClaim) error {
	if hs == nil || db == nil {
		return nil
	}
	pieceOnly := forcePieceOnly
	if !pieceOnly {
		optIn, err := pieceIndexOptIn(ctx, db, pieceCID)
		if err != nil {
			return err
		}
		pieceOnly = optIn == OPT_IN_NO
	}
	if !pieceOnly {
		// Payload and root ads need the index, so wait for it.
		indexed, err := pieceIndexed(ctx, db, pieceCID)
		if err != nil {
			return err
		}
		if !indexed {
			return nil
		}
	}
	pc, err := pieceCIDv2(pieceCID, rawSize)
	if err != nil {
		return err
	}
	inOpen, inACL, err := pieceSpaces(ctx, hs, pc)
	if err != nil {
		return err
	}
	if pieceOnly {
		wrote, err := writePieceOnly(ctx, db, pieceCID, pc, paddedSize, inOpen, inACL, !forcePieceOnly, false, claim)
		if err != nil {
			return err
		}
		if wrote || forcePieceOnly {
			return nil
		}
		// Opted in since the first check. An indexed piece gets its full plan;
		// one still queued is left for the indexing task.
		indexed, err := pieceIndexed(ctx, db, pieceCID)
		if err != nil || !indexed {
			return err
		}
	}

	return writeFullPlan(ctx, db, hs, pieceCID, pc, paddedSize)
}

// pieceSpaces reports whether pc is in open-pieces and in acl-pieces.
// The caller passes the piece CID v2.
func pieceSpaces(ctx context.Context, hs *hashfolder.Cluster, pc cid.Cid) (inOpen, inACL bool, err error) {
	inOpen, err = hs.Public.HasFile(ctx, pc)
	if err != nil {
		return false, false, xerrors.Errorf("checking open-pieces for IPNI plan of %s: %w", pc, err)
	}
	inACL, err = hs.ACL.HasFile(ctx, pc)
	if err != nil {
		return false, false, xerrors.Errorf("checking acl-pieces for IPNI plan of %s: %w", pc, err)
	}
	return inOpen, inACL, nil
}

// lockPieceRefsTx locks every piecerefs row of pieceCID. The caller writes this
// piece's plan in the same transaction.
func lockPieceRefsTx(tx *harmonydb.Tx, pieceCID string) error {
	var refs []struct {
		ID int64 `db:"id"`
	}
	if err := tx.Select(&refs, `SELECT id FROM pdp_piecerefs WHERE piece_cid = $1 ORDER BY id FOR UPDATE`, pieceCID); err != nil {
		return xerrors.Errorf("locking piecerefs of %s: %w", pieceCID, err)
	}
	return nil
}

// writeFullPlan records the plan for current hash-space membership. Hash-space
// reads cannot run inside the plan transaction, so membership is read, the
// piece's refs are locked and the plan is written, then membership is read
// again. A copy placed across that write is planned on the next pass. The
// caller has found the piece indexed.
func writeFullPlan(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pieceCID string, pc cid.Cid, paddedSize int64) error {
	for range 3 {
		inOpen, inACL, err := pieceSpaces(ctx, hs, pc)
		if err != nil {
			return err
		}
		root := cid.Undef
		if inACL {
			root, err = readClusterCarRoot(ctx, hs, pc, inOpen, inACL)
			if err != nil {
				return err
			}
		}
		proposed, err := Plan(pc, inOpen, inACL, root)
		if err != nil {
			return err
		}
		_, err = db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
			if err := lockPieceRefsTx(tx, pieceCID); err != nil {
				return false, err
			}
			recorded, err := loadAdsTx(tx, pieceCID, paddedSize)
			if err != nil {
				return false, err
			}
			needIndex := indexNeeded(inOpen, recorded, proposed)
			if err := applyAds(tx, pieceCID, paddedSize, proposed, needIndex, false, recorded); err != nil {
				return false, err
			}
			return true, nil
		}, harmonydb.OptionRetry())
		if err != nil {
			return err
		}
		againOpen, againACL, err := pieceSpaces(ctx, hs, pc)
		if err != nil {
			return err
		}
		if againOpen == inOpen && againACL == inACL {
			return nil
		}
	}
	return xerrors.Errorf("hash-space membership of %s changed while writing its IPNI plan", pc)
}

// ReleaseIndexedClaim clears the indexing claim on refID. The IPNI plan is
// already stored. privateReady means this run built or confirmed the private
// CAR index. The caller owns taskID for that piecerefs row.
//
// The claim row is locked and the piece's secured links are read in that
// transaction. A secured data set or restricted pull added while this run was
// building the public index keeps needs_indexing, so the private root ad is
// not published before the private index exists. Links are read again after
// the claim is cleared, because an add that does not update this row can
// commit beside the lock.
func ReleaseIndexedClaim(ctx context.Context, db *harmonydb.DB, pieceCID string, refID, taskID int64, privateReady bool) error {
	keep := false
	_, err := db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		keep = false
		var refs []struct {
			ID int64 `db:"id"`
		}
		if err := tx.Select(&refs, `SELECT id FROM pdp_piecerefs WHERE id = $1 AND indexing_task_id = $2 FOR UPDATE`, refID, taskID); err != nil {
			return false, xerrors.Errorf("locking indexing claim %d on piecerefs %d: %w", taskID, refID, err)
		}
		if len(refs) != 1 {
			return false, xerrors.Errorf("indexing claim %d does not own piecerefs %d", taskID, refID)
		}
		if !privateReady {
			var err error
			keep, err = pieceNeedsACLTx(tx, pieceCID)
			if err != nil {
				return false, err
			}
		}
		if keep {
			n, err := tx.Exec(`UPDATE pdp_piecerefs
				SET needs_indexing = TRUE,
				    indexing_task_id = NULL
				WHERE id = $1 AND indexing_task_id = $2`, refID, taskID)
			if err != nil {
				return false, xerrors.Errorf("keeping indexing queued for %s: %w", pieceCID, err)
			}
			if n != 1 {
				return false, xerrors.Errorf("indexing claim %d does not own piecerefs %d", taskID, refID)
			}
			return true, nil
		}
		n, err := tx.Exec(`UPDATE pdp_piecerefs
			SET needs_indexing = FALSE,
			    indexing_task_id = NULL
			WHERE id = $1 AND indexing_task_id = $2`, refID, taskID)
		if err != nil {
			return false, xerrors.Errorf("releasing indexing claim %d on piecerefs %d: %w", taskID, refID, err)
		}
		if n != 1 {
			return false, xerrors.Errorf("indexing claim %d does not own piecerefs %d", taskID, refID)
		}
		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		return err
	}
	if privateReady || keep {
		return nil
	}
	needsACL, err := pieceNeedsACL(ctx, db, pieceCID)
	if err != nil {
		return err
	}
	if !needsACL {
		return nil
	}
	n, err := db.Exec(ctx, `UPDATE pdp_piecerefs
		SET needs_indexing = TRUE
		WHERE id = $1 AND indexing_task_id IS NULL`, refID)
	if err != nil {
		return xerrors.Errorf("requeueing private indexing of %s: %w", pieceCID, err)
	}
	if n != 1 {
		return xerrors.Errorf("requeueing private indexing of %s updated %d rows", pieceCID, n)
	}
	return nil
}

// pieceNeedsACL reports whether a secured data set or a restricted pull holds
// the piece. Placement writes the acl-pieces copy from those links.
func pieceNeedsACL(ctx context.Context, db *harmonydb.DB, pieceCID string) (bool, error) {
	sets, err := pieceDataSets(ctx, db, pieceCID)
	if err != nil {
		return false, err
	}
	if sets.Secured > 0 {
		return true, nil
	}
	var pulled bool
	err = db.QueryRow(ctx, restrictedPullSQL, pieceCID).Scan(&pulled)
	if err != nil {
		return false, xerrors.Errorf("checking restricted pulls of %s: %w", pieceCID, err)
	}
	return pulled, nil
}

// pieceNeedsACLTx is pieceNeedsACL on an open transaction. The caller has
// locked the claimed piecerefs row.
func pieceNeedsACLTx(tx *harmonydb.Tx, pieceCID string) (bool, error) {
	sets, err := pieceDataSetsTx(tx, pieceCID)
	if err != nil {
		return false, err
	}
	if sets.Secured > 0 {
		return true, nil
	}
	var pulled bool
	err = tx.QueryRow(restrictedPullSQL, pieceCID).Scan(&pulled)
	if err != nil {
		return false, xerrors.Errorf("checking restricted pulls of %s: %w", pieceCID, err)
	}
	return pulled, nil
}

// restrictedPullSQL is true when a restricted pull holds this v1 piece CID,
// including a pull bound to a sibling parked ref of the same raw size.
const restrictedPullSQL = `SELECT EXISTS (
		SELECT 1
		FROM pdp_piecerefs pr
		JOIN parked_piece_refs me ON me.ref_id = pr.piece_ref
		JOIN parked_pieces pp ON pp.id = me.piece_id
		JOIN parked_pieces same
			ON same.piece_cid = pp.piece_cid
			AND same.piece_raw_size = pp.piece_raw_size
			AND same.long_term = TRUE
		JOIN parked_piece_refs sib ON sib.piece_id = same.id
		JOIN pdp_piece_pull_items fi ON fi.parked_piece_ref = sib.ref_id
		JOIN pdp_piece_pulls fp ON fp.id = fi.fetch_id
		WHERE pr.piece_cid = $1 AND fp.read_restricted
	)`

// writePieceOnly records the piece-CID-only plan for a placement and drops indexing
// that no task has claimed. It reads no hash-space file. The caller has chosen
// inOpen and inACL. When guardOptOut is set, the opt-in check, the plan write, and
// the queue clear are one transaction: the piece's refs are locked first, and a
// piece that is no longer opted out is left unchanged. wrote is then false.
// When keepPlanned is also set, a ref that already has a plan keeps it. That plan
// may be for a different placement, so its ads are not replaced; refs with no plan
// take its epoch and wrote is true. guardOptOut is false for bytes that cannot be
// indexed. keepPlanned is false when the caller is replacing a plan.
// claim, when held, is released in this transaction before the ads are written.
// A claim that no longer owns its row leaves the plan unchanged.
func writePieceOnly(ctx context.Context, db *harmonydb.DB, pieceCID string, pc cid.Cid, paddedSize int64, inOpen, inACL, guardOptOut, keepPlanned bool, claim indexClaim) (wrote bool, err error) {
	proposed, err := PlanPieceOnly(pc, inOpen, inACL)
	if err != nil {
		return false, err
	}
	_, err = db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		wrote = false
		if guardOptOut || claim.held() {
			var refs []struct {
				ID        int64 `db:"id"`
				PlanEpoch int64 `db:"ipni_plan_epoch"`
			}
			if err := tx.Select(&refs, `SELECT id, ipni_plan_epoch FROM pdp_piecerefs WHERE piece_cid = $1 ORDER BY id FOR UPDATE`, pieceCID); err != nil {
				return false, xerrors.Errorf("locking piecerefs of %s: %w", pieceCID, err)
			}
			if claim.held() {
				n, err := tx.Exec(`UPDATE pdp_piecerefs
					SET needs_indexing = FALSE,
					    indexing_task_id = NULL
					WHERE id = $1 AND indexing_task_id = $2`, claim.refID, claim.taskID)
				if err != nil {
					return false, xerrors.Errorf("releasing indexing claim %d on piecerefs %d: %w", claim.taskID, claim.refID, err)
				}
				if n != 1 {
					return false, xerrors.Errorf("indexing claim %d does not own piecerefs %d", claim.taskID, claim.refID)
				}
			}
			if guardOptOut {
				if keepPlanned {
					var planned int64
					for _, ref := range refs {
						if ref.PlanEpoch > planned {
							planned = ref.PlanEpoch
						}
					}
					if planned != 0 {
						if _, err := tx.Exec(`UPDATE pdp_piecerefs
							SET ipni_plan_epoch = $2
							WHERE piece_cid = $1 AND ipni_plan_epoch = 0`, pieceCID, planned); err != nil {
							return false, xerrors.Errorf("stamping IPNI plan epoch of %s: %w", pieceCID, err)
						}
						wrote = true
						return true, nil
					}
				}
				sets, err := pieceDataSetsTx(tx, pieceCID)
				if err != nil {
					return false, err
				}
				if sets.optIn() != OPT_IN_NO {
					return true, nil
				}
			}
		}
		recorded, err := loadAdsTx(tx, pieceCID, paddedSize)
		if err != nil {
			return false, err
		}
		if err := applyAds(tx, pieceCID, paddedSize, proposed, false, true, recorded); err != nil {
			return false, err
		}
		if err := dropQueuedIndexingTx(tx, pieceCID); err != nil {
			return false, err
		}
		wrote = true
		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		return false, err
	}
	return wrote, nil
}

// dropQueuedIndexingTx clears indexing that no task has claimed for the piece.
// A claimed ref keeps running. The caller is in the transaction that decided the
// piece should not be indexed, and has locked its piecerefs when that decision
// depends on opt-in.
func dropQueuedIndexingTx(tx *harmonydb.Tx, pieceCID string) error {
	_, err := tx.Exec(`UPDATE pdp_piecerefs SET needs_indexing = FALSE
		WHERE piece_cid = $1 AND needs_indexing = TRUE AND indexing_task_id IS NULL`, pieceCID)
	if err != nil {
		return xerrors.Errorf("dropping queued indexing of %s: %w", pieceCID, err)
	}
	return nil
}

// SyncPieceRef loads parked sizes for pieceRef and syncs the IPNI plan.
func SyncPieceRef(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pieceRef int64) error {
	if hs == nil || db == nil || pieceRef == 0 {
		return nil
	}
	var rows []struct {
		PieceCID   string `db:"piece_cid"`
		RawSize    int64  `db:"piece_raw_size"`
		PaddedSize int64  `db:"piece_padded_size"`
	}
	err := db.Select(ctx, &rows, `SELECT pr.piece_cid, pp.piece_raw_size, pp.piece_padded_size
		FROM pdp_piecerefs pr
		JOIN parked_piece_refs ppr ON ppr.ref_id = pr.piece_ref
		JOIN parked_pieces pp ON pp.id = ppr.piece_id
		WHERE pr.piece_ref = $1`, pieceRef)
	if err != nil {
		return xerrors.Errorf("reading piece ref %d for IPNI plan: %w", pieceRef, err)
	}
	if len(rows) == 0 {
		return nil
	}
	r := rows[0]
	return SyncFromCluster(ctx, db, hs, r.PieceCID, r.RawSize, r.PaddedSize)
}

const (
	// BACKFILL_BATCH is how many unplanned pieces one backfill select returns.
	BACKFILL_BATCH = 512
	// BACKFILL_RETRY_BATCH is how many previously failed pieces one sweep retries
	// after the forward walk, using whatever budget remains. They are not part
	// of the forward page, so a full page of failures cannot hide every piece
	// after it.
	BACKFILL_RETRY_BATCH = 32
	// BACKFILL_BUDGET bounds the time one backfill pass spends writing plans.
	BACKFILL_BUDGET = 20 * time.Second
	// RELEASE_BATCH bounds how many queued opted-out pieces one pass releases.
	RELEASE_BATCH = 1000
)

// missingPlanFrom is the FROM/WHERE shared by the forward walk and the retry.
// A data set that opted out never indexes, unless another data set holding the
// piece did opt in. That piece waits for its index like any opted-in one.
// So does a piece with a pending add, whose data set is not known yet.
// Completed and failed adds are kept and do not count.
const missingPlanFrom = `FROM pdp_piecerefs pr
			JOIN pdp_data_set_pieces dsp ON dsp.pdp_pieceref = pr.id
			JOIN pdp_data_sets ds ON ds.id = dsp.data_set
			JOIN parked_piece_refs ppr ON ppr.ref_id = pr.piece_ref
			JOIN parked_pieces pp ON pp.id = ppr.piece_id
			WHERE pr.ipni_plan_epoch = 0
			  AND (pr.indexed_at IS NOT NULL
			       OR (ds.ipfs_indexing IS FALSE
			           AND NOT EXISTS (
			               SELECT 1 FROM pdp_piecerefs r2
			               JOIN pdp_data_set_pieces d2 ON d2.pdp_pieceref = r2.id
			               JOIN pdp_data_sets s2 ON s2.id = d2.data_set
			               WHERE r2.piece_cid = pr.piece_cid AND s2.ipfs_indexing IS NOT FALSE)
			           AND NOT EXISTS (
			               SELECT 1 FROM pdp_piecerefs r3
			               JOIN pdp_data_set_piece_adds a3 ON a3.pdp_pieceref = r3.id
			               LEFT JOIN pdp_data_sets s3 ON s3.id = a3.data_set OR s3.create_message_hash = a3.add_message_hash
			               WHERE r3.piece_cid = pr.piece_cid
			                 AND a3.pieces_added = FALSE
			                 AND (a3.add_message_ok IS NULL OR a3.add_message_ok = TRUE)
			                 AND s3.ipfs_indexing IS NOT FALSE)))`

const missingPlanForwardSQL = `SELECT DISTINCT pr.piece_cid, pp.piece_raw_size, pp.piece_padded_size
			` + missingPlanFrom + `
			  AND ($2 = '' OR pr.piece_cid > $2)
			  AND NOT (pr.piece_cid = ANY($3))
			ORDER BY pr.piece_cid
			LIMIT $1`

const missingPlanRetrySQL = `SELECT DISTINCT pr.piece_cid, pp.piece_raw_size, pp.piece_padded_size
			` + missingPlanFrom + `
			  AND pr.piece_cid = ANY($2)
			  AND ($3 = '' OR pr.piece_cid > $3)
			ORDER BY pr.piece_cid
			LIMIT $1`

const missingPlanStillFailedSQL = `SELECT DISTINCT pr.piece_cid
			` + missingPlanFrom + `
			  AND pr.piece_cid = ANY($1)`

type missingPlanPiece struct {
	PieceCID   string `db:"piece_cid"`
	RawSize    int64  `db:"piece_raw_size"`
	PaddedSize int64  `db:"piece_padded_size"`
}

// OptIn is the withIPFSIndexing state of a piece across the data sets that hold it.
type OptIn int

const (
	// OPT_IN_UNRESOLVED means no data set holds the piece, or a holding data set has no ipfs_indexing value yet.
	OPT_IN_UNRESOLVED OptIn = iota
	// OPT_IN_YES means at least one holding data set has withIPFSIndexing.
	OPT_IN_YES
	// OPT_IN_NO means at least one data set holds the piece and every one lacks withIPFSIndexing.
	OPT_IN_NO
)

// PlanSweep walks pieces that still have ipni_plan_epoch = 0. The caller keeps
// one across sweeps. after is the forward cursor. A piece that fails is recorded
// and later retried from retryAfter, so the forward page moves past it.
type PlanSweep struct {
	after      string
	retryAfter string
	failed     map[string]struct{}
}

// RecordMissingIPNIPlans writes IPNI plans for piecerefs that still have
// ipni_plan_epoch = 0. It works from pieces the database links to a data set: indexed ones,
// and pieces of data sets without withIPFSIndexing, which are never indexed and only
// need their piece-CID ads. Pieces that opted in wait for their index, which plans them.
// Most pieces are planned from the database alone; see backfillPiece.
// It first reconciles opted-out pieces an earlier backfill queued for indexing, then
// walks forward until BACKFILL_BUDGET is spent, then retries a few failures with
// whatever time remains. A piece that fails is logged and left at ipni_plan_epoch = 0.
//
// This call does not remember its place. A caller that sweeps again keeps a PlanSweep.
//
// complete is true when nothing is left to plan or reconcile. The caller can
// stop: a piece placed or indexed after that is planned as it arrives.
func RecordMissingIPNIPlans(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster) (complete bool, err error) {
	var sweep PlanSweep
	return sweep.Run(ctx, db, hs)
}

// Run is one sweep of s. s remembers the forward cursor and the pieces that failed.
func (s *PlanSweep) Run(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster) (complete bool, err error) {
	if hs == nil || db == nil {
		return false, nil
	}
	if s.failed == nil {
		s.failed = map[string]struct{}{}
	}
	deadline := time.Now().Add(BACKFILL_BUDGET)

	for time.Now().Before(deadline) {
		n, err := releaseOptedOutIndexing(ctx, db, RELEASE_BATCH)
		if err != nil {
			return false, err
		}
		if n == 0 {
			break
		}
	}

	wrapped, err := s.walkForward(ctx, db, hs, deadline)
	if err != nil {
		return false, err
	}
	if !time.Now().Before(deadline) {
		return false, nil
	}
	if err := s.retryFailed(ctx, db, hs, deadline); err != nil {
		return false, err
	}
	return wrapped && len(s.failed) == 0, nil
}

// retryFailed plans up to BACKFILL_RETRY_BATCH pieces that failed on an earlier
// page and are still unplanned. Pieces that are no longer selectable are dropped.
func (s *PlanSweep) retryFailed(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, deadline time.Time) error {
	if len(s.failed) == 0 {
		return nil
	}
	var still []struct {
		PieceCID string `db:"piece_cid"`
	}
	if err := db.Select(ctx, &still, missingPlanStillFailedSQL, s.failedCIDs()); err != nil {
		return xerrors.Errorf("listing failed pieces still without an IPNI plan: %w", err)
	}
	owed := make(map[string]struct{}, len(still))
	for _, row := range still {
		owed[row.PieceCID] = struct{}{}
	}
	for cid := range s.failed {
		if _, ok := owed[cid]; !ok {
			delete(s.failed, cid)
		}
	}
	if len(s.failed) == 0 {
		s.retryAfter = ""
		return nil
	}

	var pieces []missingPlanPiece
	if err := db.Select(ctx, &pieces, missingPlanRetrySQL, BACKFILL_RETRY_BATCH, s.failedCIDs(), s.retryAfter); err != nil {
		return xerrors.Errorf("listing failed pieces to retry: %w", err)
	}
	if len(pieces) == 0 {
		if s.retryAfter == "" {
			return nil
		}
		s.retryAfter = ""
		if err := db.Select(ctx, &pieces, missingPlanRetrySQL, BACKFILL_RETRY_BATCH, s.failedCIDs(), s.retryAfter); err != nil {
			return xerrors.Errorf("listing failed pieces to retry: %w", err)
		}
	}
	for _, p := range pieces {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		s.retryAfter = p.PieceCID
		if err := backfillPiece(ctx, db, hs, p.PieceCID, p.RawSize, p.PaddedSize); err != nil {
			log.Warnw("planning IPNI ads failed; will retry", "piece_cid", p.PieceCID, "error", err)
			continue
		}
		delete(s.failed, p.PieceCID)
	}
	return nil
}

// walkForward plans pieces after s.after, skipping pieces already recorded as failed.
// wrapped is true when the page is empty: the walk has reached the end and after
// is reset. The caller retries failures with any budget left after this returns,
// and reports the sweep complete only when it wrapped and the retry left nothing owed.
func (s *PlanSweep) walkForward(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, deadline time.Time) (wrapped bool, err error) {
	for time.Now().Before(deadline) {
		var pieces []missingPlanPiece
		if err := db.Select(ctx, &pieces, missingPlanForwardSQL, BACKFILL_BATCH, s.after, s.failedCIDs()); err != nil {
			return false, xerrors.Errorf("listing piecerefs without an IPNI plan: %w", err)
		}
		if len(pieces) == 0 {
			s.after = ""
			return true, nil
		}
		for _, p := range pieces {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if !time.Now().Before(deadline) {
				return false, nil
			}
			s.after = p.PieceCID
			if err := backfillPiece(ctx, db, hs, p.PieceCID, p.RawSize, p.PaddedSize); err != nil {
				log.Warnw("planning IPNI ads failed; will retry", "piece_cid", p.PieceCID, "error", err)
				s.failed[p.PieceCID] = struct{}{}
			}
		}
	}
	return false, nil
}

func (s *PlanSweep) failedCIDs() []string {
	out := make([]string, 0, len(s.failed))
	for cid := range s.failed {
		out = append(out, cid)
	}
	return out
}

// pieceIndexed reports whether any PDP ref for the v1 piece CID has been indexed.
func pieceIndexed(ctx context.Context, db *harmonydb.DB, pieceCID string) (bool, error) {
	var indexed bool
	err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pdp_piecerefs
		WHERE piece_cid = $1 AND indexed_at IS NOT NULL)`, pieceCID).Scan(&indexed)
	if err != nil {
		return false, xerrors.Errorf("checking whether %s is indexed: %w", pieceCID, err)
	}
	return indexed, nil
}

// indexNeeded reports whether proposed advertises an index recorded did not.
// A new payload ad needs the public index. New private ads need the private CAR
// index before publication, or /download of the root 404s.
func indexNeeded(inOpen bool, recorded, proposed []Ad) bool {
	if inOpen && !adsHavePayload(recorded) && adsHavePayload(proposed) {
		return true
	}
	return !adsHavePrivate(recorded) && adsHavePrivate(proposed)
}

// adsHavePayload reports whether ads include a public payload-index ad.
func adsHavePayload(ads []Ad) bool {
	for _, ad := range ads {
		if ad.EntriesKind == ENTRIES_PAYLOAD {
			return true
		}
	}
	return false
}

// adsHavePrivate reports whether ads include an acl-pieces advertisement.
func adsHavePrivate(ads []Ad) bool {
	for _, ad := range ads {
		if ad.Slot == SLOT_PRIVATE_PIECE || ad.Slot == SLOT_PRIVATE_ROOT {
			return true
		}
	}
	return false
}

// readClusterCarRoot opens pc from a hash space that holds it and returns the CAR root.
func readClusterCarRoot(ctx context.Context, hs *hashfolder.Cluster, pc cid.Cid, inOpen, inACL bool) (cid.Cid, error) {
	spaces := make([]*hashfolder.ClusterSpace, 0, 2)
	if inACL {
		spaces = append(spaces, hs.ACL)
	}
	if inOpen {
		spaces = append(spaces, hs.Public)
	}
	var last error
	for _, space := range spaces {
		locs, err := space.Locations(ctx, pc.String())
		if err != nil {
			last = err
			continue
		}
		for _, l := range locs {
			r, oerr := space.Open(ctx, l.StorageID, pc)
			if oerr != nil {
				last = oerr
				continue
			}
			root, rerr := CarRoot(r)
			_ = r.Close()
			if rerr != nil {
				last = rerr
				continue
			}
			return root, nil
		}
	}
	if last == nil {
		last = xerrors.Errorf("no hash-space location for %s", pc)
	}
	return cid.Undef, xerrors.Errorf("reading CAR root of %s: %w", pc, last)
}

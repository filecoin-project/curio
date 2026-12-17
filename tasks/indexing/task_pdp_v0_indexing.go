package indexing

import (
	"context"
	"errors"
	"time"

	"github.com/ipfs/go-cid"
	"golang.org/x/xerrors"

	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/filecoin-project/curio/deps/config"
	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/harmony/harmonytask"
	"github.com/filecoin-project/curio/harmony/resources"
	"github.com/filecoin-project/curio/harmony/taskhelp"
	"github.com/filecoin-project/curio/lib/cachedreader"
	"github.com/filecoin-project/curio/lib/hashfolder"
	"github.com/filecoin-project/curio/lib/ipniplan"
	"github.com/filecoin-project/curio/lib/passcall"
	"github.com/filecoin-project/curio/market/indexstore"
	"github.com/filecoin-project/curio/pdp/pieceacl"
	"github.com/filecoin-project/curio/tasks/tasknames"
)

type PDPIndexingV0Task struct {
	db                *harmonydb.DB
	indexStore        *indexstore.IndexStore
	cpr               *cachedreader.CachedPieceReader
	hs                *hashfolder.Cluster
	cfg               *config.CurioConfig
	insertConcurrency int
	insertBatchSize   int
	max               taskhelp.Limiter
}

func NewPDPV0IndexingTask(db *harmonydb.DB, indexStore *indexstore.IndexStore, cpr *cachedreader.CachedPieceReader, hs *hashfolder.Cluster, cfg *config.CurioConfig, max taskhelp.Limiter) *PDPIndexingV0Task {

	return &PDPIndexingV0Task{
		db:                db,
		indexStore:        indexStore,
		cpr:               cpr,
		hs:                hs,
		cfg:               cfg,
		insertConcurrency: cfg.Market.StorageMarketConfig.Indexing.InsertConcurrency,
		insertBatchSize:   cfg.Market.StorageMarketConfig.Indexing.InsertBatchSize,
		max:               max,
	}
}

func (P *PDPIndexingV0Task) Do(ctx context.Context, taskID harmonytask.TaskID, stillOwned func() bool) (done bool, err error) {
	var tasks []struct {
		ID        int64               `db:"id"`
		PieceCID  string              `db:"piece_cid"`
		PieceSize abi.PaddedPieceSize `db:"piece_padded_size"`
		RawSize   uint64              `db:"piece_raw_size"`
	}

	err = P.db.Select(ctx, &tasks, `SELECT
										pr.id,
										pr.piece_cid,
										pp.piece_padded_size,
										pp.piece_raw_size
									FROM
										pdp_piecerefs pr
									JOIN parked_piece_refs ppr ON pr.piece_ref = ppr.ref_id
									JOIN parked_pieces pp ON ppr.piece_id = pp.id
									WHERE indexing_task_id = $1 
									  AND needs_indexing = TRUE`, taskID)
	if err != nil {
		return false, xerrors.Errorf("getting PDP pending indexing tasks: %w", err)
	}

	if len(tasks) != 1 {
		return false, xerrors.Errorf("incorrect rows for pending indexing tasks: %d", len(tasks))
	}
	task := tasks[0]

	pcid, err := cid.Parse(task.PieceCID)
	if err != nil {
		return false, xerrors.Errorf("parsing piece CID: %w", err)
	}

	pcid2, err := commcid.PieceCidV2FromV1(pcid, task.RawSize)
	if err != nil {
		return false, xerrors.Errorf("converting piece CID to v2: %w", err)
	}

	// A restricted piece is one CAR. Its block index stays private.
	inOpen, inACL, err := P.cpr.PieceInSpaces(ctx, pcid2)
	if err != nil {
		return false, xerrors.Errorf("checking piece hash spaces: %w", err)
	}
	var unplacedRestricted bool
	if !inOpen && !inACL {
		links, err := pieceacl.ByPDPPieceRefID(ctx, P.db, task.ID)
		if err != nil {
			return false, err
		}
		unplacedRestricted = pieceacl.EverySecured(links)
	}
	// A piece in both open-pieces and acl-pieces still needs the private CAR index.
	// Publishing the private root ad before that index exists 404s /download/{root}.
	var wrotePrivate bool
	if inACL || unplacedRestricted {
		wrotePrivate, err = P.ensurePrivateIndex(ctx, pcid2, task.ID)
		if errors.Is(err, ErrPieceNotIndexable) {
			return P.skipNotIndexable(ctx, taskID, task.ID, task.PieceCID, task.RawSize, task.PieceSize, err)
		}
		if err != nil {
			return false, err
		}
	}
	if skipSubpieceIndex(inOpen, inACL, unplacedRestricted) {
		if err := P.finishIndexed(ctx, taskID, task.ID, task.PieceCID, task.RawSize, task.PieceSize, wrotePrivate); err != nil {
			return false, err
		}
		return true, nil
	}

	hasIndex, err := P.indexStore.CheckHasPiece(ctx, pcid2)
	if err != nil {
		return false, xerrors.Errorf("checking if piece is already indexed: %w", err)
	}
	if !hasIndex {
		hasIndex, err = P.indexStore.CheckHasPiece(ctx, pcid)
		if err != nil {
			return false, xerrors.Errorf("checking if piece is already indexed: %w", err)
		}
	}
	if hasIndex {
		// The payload index is already stored. needs_ipni already set is kept.
		// wrotePrivate sets it when this run just built the private index.
		if err := P.finishIndexed(ctx, taskID, task.ID, task.PieceCID, task.RawSize, task.PieceSize, wrotePrivate); err != nil {
			return false, err
		}
		return true, nil
	}

	reader, _, _, err := P.cpr.ReadPieceOrACL(ctx, pcid2, false)
	if err != nil {
		return false, xerrors.Errorf("getting piece reader: %w", err)
	}
	defer func() {
		_ = reader.Close()
	}()

	startTime := time.Now()

	// Note: These are not technically PDP config values, but we can share them with porep deal cfg
	chanSize := P.insertConcurrency * P.insertBatchSize

	recs := make(chan indexstore.Record, chanSize)
	var blocks int64

	var interrupted bool

	aggRecs := make(chan indexstore.Record, chanSize)
	addAggregate := func() error {
		return P.indexStore.InsertAggregateIndex(ctx, pcid2, aggRecs)
	}
	eg, addFail := startIndexWriters(func() error {
		return P.indexStore.AddIndex(ctx, pcid2, recs)
	}, addAggregate)

	blocks, interrupted, err = IndexPDPv0(pcid2, reader, task.PieceSize, recs, aggRecs, addFail)
	if err != nil {
		// Indexing itself failed, stop early
		close(recs) // still safe to close, AddIndex will exit on channel close
		if aggRecs != nil {
			close(aggRecs)
		}
		// wait for AddIndex goroutine to finish cleanly
		_ = eg.Wait()
		if errors.Is(err, ErrPieceNotIndexable) {
			return P.skipNotIndexable(ctx, taskID, task.ID, task.PieceCID, task.RawSize, task.PieceSize, err)
		}
		return false, xerrors.Errorf("indexing failed: %w", err)
	}

	// Close the channel
	close(recs)
	if aggRecs != nil {
		close(aggRecs)
	}

	// Wait till AddIndex is finished
	err = eg.Wait()
	if err != nil {
		return false, xerrors.Errorf("adding indexes to DB (interrupted %t): %w", interrupted, err)
	}

	log.Infof("Indexing piece %d took %0.3f seconds", task.ID, time.Since(startTime).Seconds())

	if err := P.finishIndexed(ctx, taskID, task.ID, task.PieceCID, task.RawSize, task.PieceSize, true); err != nil {
		return false, err
	}

	blocksPerSecond := float64(blocks) / time.Since(startTime).Seconds()
	log.Infow("Piece indexed", "piece_cid", task.PieceCID, "id", task.ID, "blocks", blocks, "blocks_per_second", blocksPerSecond)

	return true, nil
}

// ensurePrivateIndex writes the private CAR index when piece has none.
// The caller has decided the piece is restricted. wrote is false when the index was already stored.
func (P *PDPIndexingV0Task) ensurePrivateIndex(ctx context.Context, pcid2 cid.Cid, refID int64) (wrote bool, err error) {
	has, err := P.indexStore.CheckHasPrivatePiece(ctx, pcid2)
	if err != nil {
		return false, xerrors.Errorf("checking private piece index: %w", err)
	}
	if has {
		return false, nil
	}

	reader, _, _, err := P.cpr.ReadPieceOrACL(ctx, pcid2, false)
	if err != nil {
		return false, xerrors.Errorf("getting piece reader: %w", err)
	}
	defer func() {
		_ = reader.Close()
	}()

	startTime := time.Now()
	chanSize := P.insertConcurrency * P.insertBatchSize
	recs := make(chan indexstore.Record, chanSize)
	eg, addFail := startIndexWriters(func() error {
		return P.indexStore.AddPrivateIndex(ctx, pcid2, recs)
	}, nil)

	_, blocks, interrupted, err := IndexCAR(reader, 4<<20, recs, addFail)
	if err != nil {
		close(recs)
		_ = eg.Wait()
		return false, xerrors.Errorf("indexing private CAR: %w", err)
	}
	close(recs)
	if err := eg.Wait(); err != nil {
		return false, xerrors.Errorf("adding private indexes (interrupted %t): %w", interrupted, err)
	}
	log.Infow("Private piece indexed", "piece_cid", pcid2, "id", refID, "blocks", blocks, "seconds", time.Since(startTime).Seconds())
	return true, nil
}

// skipNotIndexable ends the indexing claim on a piece whose bytes are not an
// error-free CAR and reports the task done. The piece still gets the IPNI ads
// that name its piece CID, but no payload or root ads, which need the index.
// It does not run the full plan sync, which would queue indexing a second time.
// The caller owns taskID for that piecerefs row.
func (P *PDPIndexingV0Task) skipNotIndexable(ctx context.Context, taskID harmonytask.TaskID, id int64, pieceCID string, rawSize uint64, padded abi.PaddedPieceSize, cause error) (bool, error) {
	log.Debugw("Piece is not an error-free CAR, advertising its piece CID only", "piece_cid", pieceCID, "id", id, "error", cause)
	// Plan first: a failure here retries this task with its claim intact.
	if err := ipniplan.SyncPieceOnly(ctx, P.db, P.hs, pieceCID, int64(rawSize), int64(padded)); err != nil {
		return false, xerrors.Errorf("skipping non-CAR piece: writing piece-only IPNI plan: %w", err)
	}
	n, err := P.db.Exec(ctx, `UPDATE pdp_piecerefs
		SET needs_indexing = FALSE,
		    indexing_task_id = NULL
		WHERE id = $1 AND indexing_task_id = $2`, id, taskID)
	if err != nil {
		return false, xerrors.Errorf("skipping non-CAR piece: updating pipeline: %w", err)
	}
	if n != 1 {
		return false, xerrors.Errorf("skipping non-CAR piece: updated %d rows", n)
	}
	return true, nil
}

// finishIndexed stamps the index, writes the IPNI ad plan, then releases the
// indexing claim. The claim stays until the plan is stored, so a failed plan
// write is retried by this task. The caller owns taskID for that piecerefs row.
func (P *PDPIndexingV0Task) finishIndexed(ctx context.Context, taskID harmonytask.TaskID, id int64, pieceCID string, rawSize uint64, padded abi.PaddedPieceSize, needsIPNI bool) error {
	if err := P.markIndexed(ctx, taskID, id, needsIPNI); err != nil {
		return err
	}
	if err := ipniplan.SyncFromCluster(ctx, P.db, P.hs, pieceCID, int64(rawSize), int64(padded)); err != nil {
		return err
	}
	return P.releaseIndexingClaim(ctx, taskID, id)
}

// skipSubpieceIndex omits child piece CID records when the piece is restricted and not in open-pieces.
// unplacedRestricted means every linked data set has acl = 1 and the piece is in neither hash folder.
func skipSubpieceIndex(inOpen, inACL, unplacedRestricted bool) bool {
	if inOpen {
		return false
	}
	if inACL {
		return true
	}
	return unplacedRestricted
}

// markIndexed records that id is indexed. needsIPNI is combined with needs_ipni
// already stored, so an earlier requeue stays set. The indexing claim stays, so
// a later plan failure retries this task. The caller owns taskID for that row.
func (P *PDPIndexingV0Task) markIndexed(ctx context.Context, taskID harmonytask.TaskID, id int64, needsIPNI bool) error {
	n, err := P.db.Exec(ctx, `UPDATE pdp_piecerefs
		SET indexed_at = COALESCE(indexed_at, NOW()),
		    needs_ipni = (needs_ipni OR $3)
		WHERE id = $1 AND indexing_task_id = $2`, id, taskID, needsIPNI)
	if err != nil {
		return xerrors.Errorf("store indexing success: updating pipeline: %w", err)
	}
	if n != 1 {
		return xerrors.Errorf("store indexing success: updated %d rows", n)
	}
	return nil
}

// releaseIndexingClaim clears the indexing claim on id. The IPNI plan for the
// piece is already stored. The caller owns taskID for that piecerefs row.
func (P *PDPIndexingV0Task) releaseIndexingClaim(ctx context.Context, taskID harmonytask.TaskID, id int64) error {
	n, err := P.db.Exec(ctx, `UPDATE pdp_piecerefs
		SET needs_indexing = FALSE,
		    indexing_task_id = NULL
		WHERE id = $1 AND indexing_task_id = $2`, id, taskID)
	if err != nil {
		return xerrors.Errorf("store indexing success: releasing claim: %w", err)
	}
	if n != 1 {
		return xerrors.Errorf("store indexing success: released %d rows", n)
	}
	return nil
}

func (P *PDPIndexingV0Task) CanAccept(ids []harmonytask.TaskID, engine *harmonytask.TaskEngine) ([]harmonytask.TaskID, error) {
	// We just accept all tasks
	// Note that this differs from markets v2 code which does a local storage check on the piece.
	//
	// If we are ever in an instance where the shared piece reader is expected to go to sector storage and will actually benefit from these local checks
	// then we should be using markets v2 code because then we'll be in a shared datasource world.  In the rare case where an SP is handling PDP and PoRep on
	// a cluster and just so happens to have a collision then the network overhead of moving a piece around will be small.
	return ids, nil
}

func (P *PDPIndexingV0Task) TypeDetails() harmonytask.TaskTypeDetails {
	// RAM: bufio reader, gocql batches, fr32/read path buffers, connection pools.
	const indexingTaskRAM = 128 << 20 // 128 MiB

	return harmonytask.TaskTypeDetails{
		Name:      tasknames.PDPv0_Indexing,
		MayFollow: []string{tasknames.PDPv0_PullPiece, tasknames.PDPv0_Prove},
		Cost: resources.Resources{
			Cpu: 0, // I/O bound (storage read, CQL write), not CPU bound
			Ram: indexingTaskRAM,
		},
		Max:         P.max,
		MaxFailures: 3,
		IAmBored: passcall.Every(3*time.Second, func(taskFunc harmonytask.AddTaskFunc) error {
			return P.schedule(context.Background(), taskFunc)
		}),
	}
}

func (P *PDPIndexingV0Task) schedule(_ context.Context, taskFunc harmonytask.AddTaskFunc) error {
	// schedule submits
	for {
		stop := true
		taskFunc(func(id harmonytask.TaskID, tx *harmonydb.Tx) (shouldCommit bool, seriousError error) {
			n, err := tx.Exec(`WITH pending AS (
					SELECT id
					FROM pdp_piecerefs
					WHERE indexing_task_id IS NULL
					  AND needs_indexing = TRUE
					ORDER BY created_at ASC
					LIMIT 1
				)
				UPDATE pdp_piecerefs p
				SET indexing_task_id = $1
				FROM pending
				WHERE p.id = pending.id
				  AND p.indexing_task_id IS NULL
				  AND p.needs_indexing = TRUE`, id)
			if err != nil {
				return false, xerrors.Errorf("updating PDP indexing task id: %w", err)
			}
			if n == 0 {
				log.Debug("No pending PDP indexing tasks found")
				return false, nil
			}
			if n != 1 {
				return false, xerrors.Errorf("updated %d rows assigning PDP indexing task", n)
			}

			stop = false
			return true, nil
		})
		if stop {
			return nil
		}
	}
}

func (P *PDPIndexingV0Task) Adder(taskFunc harmonytask.AddTaskFunc) {}

var _ harmonytask.TaskInterface = &PDPIndexingV0Task{}
var _ = harmonytask.Reg(&PDPIndexingV0Task{})

package ipniplan

import (
	"context"

	"github.com/ipfs/go-cid"
	"golang.org/x/xerrors"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/pdp/pieceacl"
)

// dataSetSummary counts the data sets that hold a v1 piece CID or have a pending
// add for it. Pending is the in-flight predicate piece GC uses: pieces_added is
// false and add_message_ok is null or true. Completed and failed rows are kept
// and ignored. A pending add whose data set row does not exist yet counts as a
// link with no flags. Pulls are not counted.
type dataSetSummary struct {
	Links int64 `db:"links"`
	// Opted counts links with withIPFSIndexing, Declined those without it.
	Opted    int64 `db:"opted"`
	Declined int64 `db:"declined"`
	// Secured counts links with acl = 1. The rest, including a NULL acl, are public.
	Secured int64 `db:"secured"`
}

// dataSetSummarySQL counts live data-set links of one v1 piece CID.
// Pending adds use the same in-flight predicate as piece GC.
const dataSetSummarySQL = `WITH links AS (
		SELECT ds.ipfs_indexing, ds.acl
		FROM pdp_piecerefs pr
		JOIN pdp_data_set_pieces dsp ON dsp.pdp_pieceref = pr.id
		JOIN pdp_data_sets ds ON ds.id = dsp.data_set
		WHERE pr.piece_cid = $1
		UNION ALL
		SELECT ds.ipfs_indexing, ds.acl
		FROM pdp_piecerefs pr
		JOIN pdp_data_set_piece_adds dspa ON dspa.pdp_pieceref = pr.id
		LEFT JOIN pdp_data_sets ds ON ds.id = dspa.data_set OR ds.create_message_hash = dspa.add_message_hash
		WHERE pr.piece_cid = $1
		  AND dspa.pieces_added = FALSE
		  AND (dspa.add_message_ok IS NULL OR dspa.add_message_ok = TRUE)
	)
	SELECT count(*) AS links,
	       count(*) FILTER (WHERE ipfs_indexing IS TRUE) AS opted,
	       count(*) FILTER (WHERE ipfs_indexing IS FALSE) AS declined,
	       count(*) FILTER (WHERE acl = $2) AS secured
	FROM links`

// pieceDataSets summarizes the data sets of every ref of the piece.
func pieceDataSets(ctx context.Context, db *harmonydb.DB, pieceCID string) (dataSetSummary, error) {
	var s dataSetSummary
	err := db.QueryRow(ctx, dataSetSummarySQL, pieceCID, pieceacl.Secured).Scan(&s.Links, &s.Opted, &s.Declined, &s.Secured)
	if err != nil {
		return s, xerrors.Errorf("reading data sets of %s: %w", pieceCID, err)
	}
	return s, nil
}

// pieceDataSetsTx is pieceDataSets on an open transaction. The caller has locked
// the piece's pdp_piecerefs rows, so an AddPieces that opts the piece in cannot
// commit until this transaction ends.
func pieceDataSetsTx(tx *harmonydb.Tx, pieceCID string) (dataSetSummary, error) {
	var s dataSetSummary
	err := tx.QueryRow(dataSetSummarySQL, pieceCID, pieceacl.Secured).Scan(&s.Links, &s.Opted, &s.Declined, &s.Secured)
	if err != nil {
		return s, xerrors.Errorf("reading data sets of %s: %w", pieceCID, err)
	}
	return s, nil
}

// optIn is the withIPFSIndexing state of the piece across its data sets.
func (s dataSetSummary) optIn() OptIn {
	switch {
	case s.Opted > 0:
		return OPT_IN_YES
	case s.Links > 0 && s.Declined == s.Links:
		return OPT_IN_NO
	default:
		return OPT_IN_UNRESOLVED
	}
}

// placement is where the data sets put the piece: acl-pieces when any is secured,
// and open-pieces when it is not secured or any data set is public. It follows
// the placement rule of hash-space placement without opening any file.
func (s dataSetSummary) placement() (inOpen, inACL bool) {
	inACL = s.Secured > 0
	return !inACL || s.Secured < s.Links, inACL
}

// pieceIndexOptIn reports the withIPFSIndexing state of the v1 piece CID across
// every data set that holds it or has a pending add for it.
func pieceIndexOptIn(ctx context.Context, db *harmonydb.DB, pieceCID string) (OptIn, error) {
	s, err := pieceDataSets(ctx, db, pieceCID)
	if err != nil {
		return OPT_IN_UNRESOLVED, err
	}
	return s.optIn(), nil
}

// pieceCIDv2 returns the v2 piece CID for a v1 piece CID string and its raw size.
func pieceCIDv2(pieceCID string, rawSize int64) (cid.Cid, error) {
	v1, err := cid.Parse(pieceCID)
	if err != nil {
		return cid.Undef, xerrors.Errorf("parsing piece cid %s: %w", pieceCID, err)
	}
	pc, err := commcid.PieceCidV2FromV1(v1, uint64(rawSize))
	if err != nil {
		return cid.Undef, xerrors.Errorf("piece cid v2 for %s: %w", pieceCID, err)
	}
	return pc, nil
}

// ReclaimStaleIndexing clears indexing_task_id when the Harmony task is gone.
// A task that used its retries is deleted, and the id stays set. The caller
// schedules indexing or releases opted-out pieces.
func ReclaimStaleIndexing(ctx context.Context, db *harmonydb.DB) (int, error) {
	n, err := db.Exec(ctx, `UPDATE pdp_piecerefs SET indexing_task_id = NULL
		WHERE needs_indexing = TRUE AND indexing_task_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM harmony_task t WHERE t.id = indexing_task_id)`)
	if err != nil {
		return 0, xerrors.Errorf("reclaiming stranded PDP indexing piecerefs: %w", err)
	}
	return n, nil
}

// releaseOptedOutIndexing replaces the plan of up to limit pieces that an earlier
// backfill queued for indexing although no data set holding them opted in. They
// get the piece-CID-only plan, placed by their data sets, and their queued
// indexing is dropped. A ref a live task has claimed is left to finish. A claim
// whose task is gone is cleared first, so a piece that used its retries is included.
// It returns the number of pieces reconciled.
func releaseOptedOutIndexing(ctx context.Context, db *harmonydb.DB, limit int) (int, error) {
	if _, err := ReclaimStaleIndexing(ctx, db); err != nil {
		return 0, err
	}
	var queued []struct {
		PieceCID   string `db:"piece_cid"`
		RawSize    int64  `db:"piece_raw_size"`
		PaddedSize int64  `db:"piece_padded_size"`
	}
	err := db.Select(ctx, &queued, `SELECT DISTINCT pr.piece_cid, pp.piece_raw_size, pp.piece_padded_size
		FROM pdp_data_sets ds
		JOIN pdp_data_set_pieces dsp ON dsp.data_set = ds.id
		JOIN pdp_piecerefs pr ON pr.id = dsp.pdp_pieceref
		JOIN parked_piece_refs ppr ON ppr.ref_id = pr.piece_ref
		JOIN parked_pieces pp ON pp.id = ppr.piece_id
		WHERE ds.ipfs_indexing IS FALSE
		  AND pr.needs_indexing = TRUE
		  AND pr.indexing_task_id IS NULL
		LIMIT $1`, limit)
	if err != nil {
		return 0, xerrors.Errorf("listing opted-out piecerefs queued for indexing: %w", err)
	}

	released := 0
	for _, q := range queued {
		sets, err := pieceDataSets(ctx, db, q.PieceCID)
		if err != nil {
			return released, err
		}
		if sets.optIn() != OPT_IN_NO {
			continue
		}
		pc, err := pieceCIDv2(q.PieceCID, q.RawSize)
		if err != nil {
			return released, err
		}
		inOpen, inACL := sets.placement()
		wrote, err := writePieceOnly(ctx, db, q.PieceCID, pc, q.PaddedSize, inOpen, inACL, true, false, indexClaim{})
		if err != nil {
			return released, err
		}
		if !wrote {
			continue
		}
		released++
	}
	return released, nil
}

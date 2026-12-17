package ipniplan

import (
	"context"

	"github.com/ipfs/go-cid"
	logging "github.com/ipfs/go-log/v2"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/hashfolder"
	"github.com/filecoin-project/curio/market/ipni/types"
)

var log = logging.Logger("ipniplan")

// PDP_IPNI_SP_ID is the sp_id that identifies the PDP provider in ipni_peerid.
const PDP_IPNI_SP_ID = -2

// backfillPiece writes the plan for a piece that predates the plan table.
// It reads the database and no hash-space file whenever it can:
//
//  1. A piece with live ads has them recorded as its plan. They are already
//     published, so nothing is published or indexed again.
//  2. A piece held only by data sets without withIPFSIndexing gets the
//     piece-CID-only plan, placed by what its data sets say.
//  3. Anything else, such as a piece whose ads were never published or that has an
//     ad this version does not map, takes the full hash-space sync.
func backfillPiece(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pieceCID string, rawSize, paddedSize int64) error {
	pc, err := pieceCIDv2(pieceCID, rawSize)
	if err != nil {
		return err
	}
	recorded, err := recordLiveAds(ctx, db, pieceCID, pc, paddedSize)
	if err != nil || recorded {
		return err
	}
	planned, err := planOptedOut(ctx, db, pieceCID, pc, paddedSize)
	if err != nil || planned {
		return err
	}
	return SyncFromCluster(ctx, db, hs, pieceCID, rawSize, paddedSize)
}

// planOptedOut writes the piece-CID-only plan when every data set holding the
// piece lacks withIPFSIndexing, placing it by what those data sets say, and
// reports whether it did. The write rechecks that opt-in in the same transaction
// as the plan and the indexing-queue clear. It reads the database only.
func planOptedOut(ctx context.Context, db *harmonydb.DB, pieceCID string, pc cid.Cid, paddedSize int64) (bool, error) {
	sets, err := pieceDataSets(ctx, db, pieceCID)
	if err != nil {
		return false, err
	}
	if sets.optIn() != OPT_IN_NO {
		return false, nil
	}
	inOpen, inACL := sets.placement()
	return writePieceOnly(ctx, db, pieceCID, pc, paddedSize, inOpen, inACL, true)
}

// PlanOptedOutDataSet plans the pieces of a data set that has just resolved to no
// withIPFSIndexing, so they are advertised without waiting for a sweep. Placement
// plans a piece when its data set is already known; a create-and-add piece, or one
// of a data set whose intent is read from the chain later, is not. It reads the
// database only. Held pieces and in-flight adds count; completed and failed adds
// do not. Pieces another data set holds with indexing are skipped.
func PlanOptedOutDataSet(ctx context.Context, db *harmonydb.DB, dataSetID int64) error {
	var pieces []struct {
		PieceCID   string `db:"piece_cid"`
		RawSize    int64  `db:"piece_raw_size"`
		PaddedSize int64  `db:"piece_padded_size"`
	}
	err := db.Select(ctx, &pieces, `SELECT DISTINCT pr.piece_cid, pp.piece_raw_size, pp.piece_padded_size
		FROM pdp_piecerefs pr
		JOIN parked_piece_refs ppr ON ppr.ref_id = pr.piece_ref
		JOIN parked_pieces pp ON pp.id = ppr.piece_id
		WHERE pr.ipni_plan_epoch = 0
		  AND pr.id IN (
			SELECT pdp_pieceref FROM pdp_data_set_pieces WHERE data_set = $1 AND pdp_pieceref IS NOT NULL
			UNION
			SELECT pdp_pieceref FROM pdp_data_set_piece_adds
			WHERE data_set = $1 AND pdp_pieceref IS NOT NULL
			  AND pieces_added = FALSE
			  AND (add_message_ok IS NULL OR add_message_ok = TRUE)
			UNION
			SELECT a.pdp_pieceref
			FROM pdp_data_set_piece_adds a
			JOIN pdp_data_sets ds ON ds.create_message_hash = a.add_message_hash
			WHERE ds.id = $1 AND a.pdp_pieceref IS NOT NULL
			  AND a.pieces_added = FALSE
			  AND (a.add_message_ok IS NULL OR a.add_message_ok = TRUE))`, dataSetID)
	if err != nil {
		return xerrors.Errorf("listing unplanned pieces of data set %d: %w", dataSetID, err)
	}
	for _, p := range pieces {
		pc, err := pieceCIDv2(p.PieceCID, p.RawSize)
		if err != nil {
			return err
		}
		if _, err := planOptedOut(ctx, db, p.PieceCID, pc, p.PaddedSize); err != nil {
			return err
		}
	}
	return nil
}

// recordLiveAds records the piece's live advertisements as its plan and reports
// whether it did. A live ad is the newest ad of its context from the PDP provider
// that is not a removal. It returns false, writing nothing, when the piece has no
// live ad or one of them has no plan form.
// Recorded equals live, so the publisher finds nothing to do and needs_ipni is left alone.
func recordLiveAds(ctx context.Context, db *harmonydb.DB, pieceCID string, pc cid.Cid, paddedSize int64) (bool, error) {
	var live []struct {
		ContextID []byte `db:"context_id"`
		Metadata  []byte `db:"metadata"`
	}
	err := db.Select(ctx, &live, `SELECT context_id, metadata
		FROM (
			SELECT DISTINCT ON (context_id) context_id, metadata, is_rm
			FROM ipni
			WHERE piece_cid = $1 AND piece_size = $2
			  AND provider = (SELECT peer_id FROM ipni_peerid WHERE sp_id = $3)
			ORDER BY context_id, order_number DESC
		) latest
		WHERE NOT is_rm`, pieceCID, paddedSize, PDP_IPNI_SP_ID)
	if err != nil {
		return false, xerrors.Errorf("loading live IPNI ads of %s: %w", pieceCID, err)
	}
	if len(live) == 0 {
		return false, nil
	}
	ads := make([]Ad, 0, len(live))
	for _, l := range live {
		ad, ok := adFromLive(pc, l.ContextID, l.Metadata)
		if !ok {
			return false, nil
		}
		ads = append(ads, ad)
	}

	_, err = db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (bool, error) {
		for _, ad := range ads {
			entries := ad.Entries
			if entries == nil {
				entries = []byte{}
			}
			if _, err := tx.Exec(`INSERT INTO pdp_ipni_ad
				(piece_cid, piece_size, context_id, metadata, slot, entries_kind, entries)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT DO NOTHING`,
				pieceCID, paddedSize, ad.ContextID, ad.Metadata, ad.Slot, ad.EntriesKind, entries); err != nil {
				return false, xerrors.Errorf("recording live IPNI ad of %s: %w", pieceCID, err)
			}
		}
		// A plan a placement wrote meanwhile keeps its own epoch and rows.
		if _, err := tx.Exec(`UPDATE pdp_piecerefs
			SET ipni_plan_epoch = GREATEST(ipni_epoch, 1)
			WHERE piece_cid = $1 AND ipni_plan_epoch = 0`, pieceCID); err != nil {
			return false, xerrors.Errorf("stamping IPNI plan epoch of %s: %w", pieceCID, err)
		}
		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		return false, err
	}
	return true, nil
}

// adFromLive maps a published ad to its plan row. ok is false for a context
// this version does not plan: another piece's, a legacy encrypted payload,
// a root ad, whose entries cannot be recovered from the ads table, or unknown flags.
func adFromLive(pc cid.Cid, contextID, md []byte) (Ad, bool) {
	var pi types.PdpIpniContext
	if err := pi.Unmarshal(contextID); err != nil || !pi.PieceCID.Equals(pc) {
		return Ad{}, false
	}
	ad := Ad{ContextID: contextID, Metadata: md}
	switch pi.Flags {
	case types.PDP_IPNI_FLAG_PAYLOAD:
		ad.Slot = 0
		ad.EntriesKind = ENTRIES_PAYLOAD
	case 0:
		ad.Slot = SLOT_PRIVATE_PIECE
		ad.EntriesKind = ENTRIES_EXPLICIT
		ad.Entries = []byte(pc.Hash())
	case types.PDP_IPNI_FLAG_PAYLOAD | contextBitPublicPiece:
		ad.Slot = SLOT_PUBLIC_PIECE
		ad.EntriesKind = ENTRIES_EXPLICIT
		ad.Entries = []byte(pc.Hash())
	default:
		return Ad{}, false
	}
	return ad, true
}

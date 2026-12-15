package ipniplan

import (
	"context"

	"github.com/ipfs/go-cid"
	"golang.org/x/xerrors"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/hashfolder"
)

// SyncFromCluster writes the IPNI ad plan from current hash-space membership.
// No-op when the piece is not indexed yet. The caller has finished placing or
// removing hash-space files for this piece (add-piece / remove-piece paths).
func SyncFromCluster(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pieceCID string, rawSize, paddedSize int64) error {
	if hs == nil || db == nil {
		return nil
	}
	indexed, err := pieceIndexed(ctx, db, pieceCID)
	if err != nil {
		return err
	}
	if !indexed {
		return nil
	}
	v1, err := cid.Parse(pieceCID)
	if err != nil {
		return xerrors.Errorf("parsing piece cid %s: %w", pieceCID, err)
	}
	pc, err := commcid.PieceCidV2FromV1(v1, uint64(rawSize))
	if err != nil {
		return xerrors.Errorf("piece cid v2 for %s: %w", pieceCID, err)
	}
	inOpen, err := hs.Public.HasFile(ctx, pc)
	if err != nil {
		return xerrors.Errorf("checking open-pieces for IPNI plan of %s: %w", pc, err)
	}
	inACL, err := hs.ACL.HasFile(ctx, pc)
	if err != nil {
		return xerrors.Errorf("checking acl-pieces for IPNI plan of %s: %w", pc, err)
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
	recorded, err := LoadAds(ctx, db, pieceCID, paddedSize)
	if err != nil {
		return err
	}
	needIndex := indexNeeded(inOpen, recorded, proposed)
	if _, err := ReplaceAds(ctx, db, pieceCID, paddedSize, proposed, needIndex); err != nil {
		return err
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

// RecordMissingIPNIPlans writes IPNI plans for indexed piecerefs that still have
// ipni_plan_epoch = 0. The IPNI / PDP side runs this; hash-space placement does not.
func RecordMissingIPNIPlans(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster) error {
	if hs == nil || db == nil {
		return nil
	}
	var pieces []struct {
		PieceCID   string `db:"piece_cid"`
		RawSize    int64  `db:"piece_raw_size"`
		PaddedSize int64  `db:"piece_padded_size"`
	}
	err := db.Select(ctx, &pieces, `SELECT DISTINCT pr.piece_cid, pp.piece_raw_size, pp.piece_padded_size
		FROM pdp_piecerefs pr
		JOIN parked_piece_refs ppr ON ppr.ref_id = pr.piece_ref
		JOIN parked_pieces pp ON pp.id = ppr.piece_id
		WHERE pr.indexed_at IS NOT NULL
		  AND pr.ipni_plan_epoch = 0
		ORDER BY pr.piece_cid
		LIMIT 32`)
	if err != nil {
		return xerrors.Errorf("listing piecerefs without an IPNI plan: %w", err)
	}
	for _, p := range pieces {
		if err := SyncFromCluster(ctx, db, hs, p.PieceCID, p.RawSize, p.PaddedSize); err != nil {
			return err
		}
	}
	return nil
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

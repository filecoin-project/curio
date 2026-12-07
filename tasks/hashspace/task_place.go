// Package hashspace moves PDP pieces between piece-park and the cluster hash spaces.
// A public upload is copied into open-pieces immediately. Restricted uploads and
// data sets (acl = 1) use acl-pieces.
package hashspace

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/ipfs/go-cid"
	"golang.org/x/xerrors"

	commcid "github.com/filecoin-project/go-fil-commcid"

	"github.com/filecoin-project/curio/harmony/harmonydb"
	"github.com/filecoin-project/curio/lib/hashfolder"
	"github.com/filecoin-project/curio/lib/keysmith"
	"github.com/filecoin-project/curio/lib/paths"
	"github.com/filecoin-project/curio/lib/piecestore"
	"github.com/filecoin-project/curio/lib/storiface"
	"github.com/filecoin-project/curio/pdp/pieceacl"
)

// errPlacementAborted means the PDP ref disappeared while the bytes were
// being copied, and the new file was removed.
var errPlacementAborted = errors.New("piece ref disappeared during placement")

const (
	// waitInterval is how long place and drop pause while the other still
	// owns the piece.
	waitInterval = 5 * time.Second

	// placeDeleteAttempts is how many times placement waits out an in-progress
	// drop before refusing to move the bytes. This is a short wait inside the
	// finalize call, not a harmony-task retry.
	placeDeleteAttempts = 3
)

type parkedPiece struct {
	ID       int64  `db:"id"`
	PieceCID string `db:"piece_cid"`
	RawSize  int64  `db:"piece_raw_size"`
	RefCount int64  `db:"ref_count"`
}

// Place copies pieceRef into open-pieces, or acl-pieces when a linked data set has acl = 1.
// A ref no data set or restricted pull has claimed still goes to open-pieces. A nil cluster skips placement.
// A hash_space_delete row leaves the bytes in piece-park.
func Place(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, local *paths.Local, pieceIO piecestore.PieceIO, pieceRef int64) error {
	return place(ctx, db, hs, local, pieceIO, pieceRef, false, false)
}

// PlaceArrived places a piece at upload or finalize time. restricted puts it in
// acl-pieces; otherwise open-pieces. Linked data sets and pull flags still apply.
func PlaceArrived(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, local *paths.Local, pieceIO piecestore.PieceIO, pieceRef int64, restricted bool) error {
	if restricted {
		return PlaceACL(ctx, db, hs, local, pieceIO, pieceRef)
	}
	return PlaceOpen(ctx, db, hs, local, pieceIO, pieceRef)
}

// PlaceACL copies the piece into acl-pieces. The caller knows the data set is read-restricted, even if that row is not linked yet.
// An open-pieces copy is removed only when this is the sole PDP ref and none of its linked data sets require public access.
func PlaceACL(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, local *paths.Local, pieceIO piecestore.PieceIO, pieceRef int64) error {
	return place(ctx, db, hs, local, pieceIO, pieceRef, true, false)
}

// PlaceOpen copies the piece into open-pieces. The caller knows the claim is not read-restricted, even if that row is not linked yet.
// An acl-pieces copy is also written when the piece is already in a data set whose acl is 1.
func PlaceOpen(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, local *paths.Local, pieceIO piecestore.PieceIO, pieceRef int64) error {
	return place(ctx, db, hs, local, pieceIO, pieceRef, false, true)
}

// place writes pieceRef into the hash spaces it belongs in.
// forceACL and forceOpen apply when the data set row may not be linked yet. A nil cluster skips the work.
func place(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, local *paths.Local, pieceIO piecestore.PieceIO, pieceRef int64, forceACL, forceOpen bool) error {
	if hs == nil {
		return nil
	}
	if local == nil || pieceIO == nil {
		return xerrors.Errorf("hash space placement needs local storage and piece IO")
	}
	var parked []parkedPiece
	if err := db.Select(ctx, &parked, `SELECT pp.id, pr.piece_cid, pp.piece_raw_size, pp.ref_count
		FROM pdp_piecerefs pr
		JOIN parked_piece_refs ppr ON ppr.ref_id = pr.piece_ref
		JOIN parked_pieces pp ON pp.id = ppr.piece_id
		WHERE pr.piece_ref = $1`, pieceRef); err != nil {
		return xerrors.Errorf("reading parked piece for ref %d: %w", pieceRef, err)
	}
	if len(parked) == 0 {
		return nil
	}
	pp := parked[0]
	pc, err := pieceCidV2(pp.PieceCID, pp.RawSize)
	if err != nil {
		return err
	}

	links, err := pieceacl.ByParkedPieceRef(ctx, db, pieceRef)
	if err != nil {
		return err
	}
	// AnyPublic counts acl NULL and 0 as public. An empty link list is neither,
	// and that upload still goes to open-pieces until a data set or pull claims it.
	secured := pieceacl.AnySecured(links)
	publicLinks := pieceacl.AnyPublic(links)
	wantACL, wantOpen := placementDecision(forceACL, forceOpen, secured, publicLinks)

	beforeOpen, err := hs.Public.HasFile(ctx, pc)
	if err != nil {
		return xerrors.Errorf("checking open-pieces before placement of %s: %w", pc, err)
	}
	beforeACL, err := hs.ACL.HasFile(ctx, pc)
	if err != nil {
		return xerrors.Errorf("checking acl-pieces before placement of %s: %w", pc, err)
	}

	ensure := func(space *hashfolder.ClusterSpace) error {
		placed, err := space.HasFile(ctx, pc)
		if err != nil {
			return xerrors.Errorf("checking %s piece: %w", space.Name(), err)
		}
		if placed {
			return nil
		}
		digest, err := hashfolder.CIDHash(pc)
		if err != nil {
			return err
		}
		target, err := space.Target(ctx, digest)
		if err != nil {
			return err
		}
		var size int64
		var adopted string
		var existed bool
		for attempt := 0; ; attempt++ {
			var busy bool
			if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hash_space_delete WHERE piece_cid = $1)`, pc.String()).Scan(&busy); err != nil {
				return xerrors.Errorf("checking hash space delete of %s: %w", pc, err)
			}
			if busy {
				if attempt >= placeDeleteAttempts {
					return xerrors.Errorf("hash space delete of %s is in progress", pc)
				}
				if err := sleepTask(ctx, nil); err != nil {
					return err
				}
				continue
			}
			size, adopted, existed, err = writePiece(ctx, hs, local, pieceIO, space, target, pc, pp)
			if err != nil {
				return err
			}
			if size != pp.RawSize {
				undoPlacement(ctx, space, target, pc, existed, adopted)
				return xerrors.Errorf("%s piece %s is %d bytes, expected %d", space.Name(), pc, size, pp.RawSize)
			}
			var refOK, dropBusy bool
			if err := db.QueryRow(ctx, `SELECT
					EXISTS (SELECT 1 FROM pdp_piecerefs WHERE piece_ref = $1),
					EXISTS (SELECT 1 FROM hash_space_delete WHERE piece_cid = $2)`,
				pieceRef, pc.String()).Scan(&refOK, &dropBusy); err != nil {
				return xerrors.Errorf("checking placement of %s: %w", pc, err)
			}
			if !refOK {
				undoPlacement(ctx, space, target, pc, existed, adopted)
				return errPlacementAborted
			}
			if dropBusy {
				undoPlacement(ctx, space, target, pc, existed, adopted)
				if attempt >= placeDeleteAttempts-1 {
					return xerrors.Errorf("hash space delete of %s is in progress", pc)
				}
				if err := sleepTask(ctx, nil); err != nil {
					return err
				}
				continue
			}
			break
		}
		placed, err = space.HasFile(ctx, pc)
		if err != nil {
			return err
		}
		if !placed {
			return xerrors.Errorf("%s piece %s disappeared during placement", space.Name(), pc)
		}
		if err := hs.MaybeRebalance(ctx, target); err != nil {
			log.Warnw("checking hash space capacity", "space", space.Name(), "storage", target, "error", err)
		}
		return nil
	}

	if wantOpen {
		if err := ensure(hs.Public); err != nil {
			if errors.Is(err, errPlacementAborted) {
				return nil
			}
			return err
		}
	}
	if wantACL {
		placed, err := hs.ACL.HasFile(ctx, pc)
		if err != nil {
			return xerrors.Errorf("checking acl-pieces for %s: %w", pc, err)
		}
		// A copy already in acl-pieces was checked on that write. Otherwise the
		// envelope is read from piece-park, or from open-pieces once that file is gone.
		if !placed {
			rc, rerr := OpenPieceBytes(ctx, hs, pieceIO, pp.ID, pc)
			if rerr != nil {
				return xerrors.Errorf("acl piece %s: %w", pc, rerr)
			}
			_, rerr = keysmith.ReadEnvelopeLabels(rc)
			_ = rc.Close()
			if rerr != nil {
				return xerrors.Errorf("acl piece %s: %w", pc, rerr)
			}
		}
		if err := ensure(hs.ACL); err != nil {
			if errors.Is(err, errPlacementAborted) {
				return nil
			}
			return err
		}
		if !wantOpen {
			// Public bytes are shared by CID, including refs whose data sets are not linked yet.
			var shared bool
			if err := db.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM pdp_piecerefs WHERE piece_cid = $1 AND piece_ref <> $2
			)`, pp.PieceCID, pieceRef).Scan(&shared); err != nil {
				return xerrors.Errorf("checking other PDP refs before removing public copy of %s: %w", pc, err)
			}
			if !shared {
				if err := hs.Public.DeleteCID(ctx, pc.String()); err != nil {
					return xerrors.Errorf("removing open-pieces copy of ACL piece %s: %w", pc, err)
				}
			}
		}
	}

	if err := syncIPNIAfterPlacement(ctx, db, hs, pc, pp.PieceCID, beforeOpen, beforeACL); err != nil {
		return err
	}

	// Market, sealing and aggregation read the parked piece through their
	// own parked_piece_refs. While they hold one, the piece-park copy stays
	// and the regular piece-park cleanup removes it once every ref, PDP's
	// included, is gone.
	shared, err := hasNonPDPRefs(ctx, db, pp.ID)
	if err != nil {
		return err
	}
	if !shared {
		if err := pieceIO.RemovePiece(ctx, storiface.PieceNumber(pp.ID)); err != nil {
			return xerrors.Errorf("removing piece-park copy of %s: %w", pc, err)
		}
		if shared, err = hasNonPDPRefs(ctx, db, pp.ID); err != nil {
			return err
		}
		if shared {
			lastErr := xerrors.Errorf("%s has no hash space location", pc)
			restored := false
			for _, space := range []*hashfolder.ClusterSpace{hs.Public, hs.ACL} {
				locs, lerr := space.Locations(ctx, pc.String())
				if lerr != nil {
					lastErr = lerr
					continue
				}
				for _, l := range locs {
					r, oerr := space.Open(ctx, l.StorageID, pc)
					if oerr != nil {
						lastErr = oerr
						continue
					}
					oerr = pieceIO.WritePiece(ctx, nil, storiface.PieceNumber(pp.ID), pp.RawSize, r, storiface.PathStorage)
					_ = r.Close()
					if oerr != nil {
						lastErr = oerr
						continue
					}
					restored = true
					break
				}
				if restored {
					break
				}
			}
			if !restored {
				return xerrors.Errorf("restoring piece-park copy of %s for a new non-PDP ref: %w", pc, lastErr)
			}
		}
	}
	return nil
}

// syncIPNIAfterPlacement queues another IPNI pass when an indexed piece's hash
// spaces changed. beforeOpen and beforeACL are membership before this placement.
// The caller has finished writing and deleting hash-space files for pieceCID (v1)
// and pc (v2). A piece that has not been indexed yet is left for the indexing task.
// Gaining open-pieces also marks the piece for indexing so the public payload ad
// has an index. ipni_task_id and indexing_task_id are left to the tasks that hold them.
func syncIPNIAfterPlacement(ctx context.Context, db *harmonydb.DB, hs *hashfolder.Cluster, pc cid.Cid, pieceCID string, beforeOpen, beforeACL bool) error {
	afterOpen, err := hs.Public.HasFile(ctx, pc)
	if err != nil {
		return xerrors.Errorf("checking open-pieces after placement of %s: %w", pc, err)
	}
	afterACL, err := hs.ACL.HasFile(ctx, pc)
	if err != nil {
		return xerrors.Errorf("checking acl-pieces after placement of %s: %w", pc, err)
	}
	if beforeOpen == afterOpen && beforeACL == afterACL {
		return nil
	}
	if afterOpen && !beforeOpen {
		_, err = db.Exec(ctx, `UPDATE pdp_piecerefs
			SET needs_indexing = TRUE,
			    needs_ipni = TRUE,
			    ipni_not_before = NULL
			WHERE piece_cid = $1
			  AND indexed_at IS NOT NULL
			  AND indexing_task_id IS NULL
			  AND ipni_task_id IS NULL`, pieceCID)
		if err != nil {
			return xerrors.Errorf("requeueing indexing after %s joined open-pieces: %w", pc, err)
		}
		return nil
	}
	_, err = db.Exec(ctx, `UPDATE pdp_piecerefs
		SET needs_ipni = TRUE,
		    ipni_not_before = NULL
		WHERE piece_cid = $1
		  AND indexed_at IS NOT NULL
		  AND needs_indexing = FALSE
		  AND ipni_task_id IS NULL`, pieceCID)
	if err != nil {
		return xerrors.Errorf("requeueing IPNI after hash space change of %s: %w", pc, err)
	}
	return nil
}

// placementDecision chooses hash spaces for one piece.
// forceACL and forceOpen are the caller's claim; anySecured and anyPublic come from linked data sets.
// A piece with neither claim nor link goes to open-pieces.
func placementDecision(forceACL, forceOpen, anySecured, anyPublic bool) (wantACL, wantOpen bool) {
	wantACL = forceACL || anySecured
	public := forceOpen || anyPublic
	return wantACL, !wantACL || public
}

// OpenPieceBytes reads pc for an envelope check. It uses the piece-park file when that file is still present.
// Otherwise it reads the open-pieces copy. The caller closes the reader. parkedID is parked_pieces.id, and pieceIO can read it.
func OpenPieceBytes(ctx context.Context, hs *hashfolder.Cluster, pieceIO piecestore.PieceIO, parkedID int64, pc cid.Cid) (io.ReadCloser, error) {
	rc, err := pieceIO.PieceReader(ctx, storiface.PieceNumber(parkedID))
	if err == nil {
		return rc, nil
	}
	if hs == nil || hs.Public == nil {
		return nil, xerrors.Errorf("reading parked piece %d: %w", parkedID, err)
	}
	locs, lerr := hs.Public.Locations(ctx, pc.String())
	if lerr != nil || len(locs) == 0 {
		return nil, xerrors.Errorf("reading parked piece %d: %w", parkedID, err)
	}
	var last error
	for _, l := range locs {
		opened, oerr := hs.Public.Open(ctx, l.StorageID, pc)
		if oerr != nil {
			last = oerr
			continue
		}
		return opened, nil
	}
	if last == nil {
		last = err
	}
	return nil, xerrors.Errorf("reading open-pieces copy of %s: %w", pc, last)
}

// pieceCidV2 is the piece CID v2 of a PDP piece CID v1 and its raw size.
func pieceCidV2(pdpPieceCID string, rawSize int64) (cid.Cid, error) {
	v1, err := cid.Parse(pdpPieceCID)
	if err != nil {
		return cid.Undef, xerrors.Errorf("parsing piece cid %s: %w", pdpPieceCID, err)
	}
	v2, err := commcid.PieceCidV2FromV1(v1, uint64(rawSize))
	if err != nil {
		return cid.Undef, xerrors.Errorf("piece cid v2 for %s: %w", pdpPieceCID, err)
	}
	return v2, nil
}

// writePiece puts pc into space on target. A sole-reference piece-park file on the same filesystem is renamed.
// Otherwise the bytes are copied from piece-park, or from the other hash space. The second result is the renamed path; the third means the file was already there.
func writePiece(ctx context.Context, hs *hashfolder.Cluster, local *paths.Local, pieceIO piecestore.PieceIO, space *hashfolder.ClusterSpace, target string, pc cid.Cid, pp parkedPiece) (int64, string, bool, error) {
	openSource := func() (io.ReadCloser, error) {
		r, err := pieceIO.PieceReader(ctx, storiface.PieceNumber(pp.ID))
		if err == nil {
			return r, nil
		}
		other := hs.ACL
		if space == hs.ACL {
			other = hs.Public
		}
		locs, lerr := other.Locations(ctx, pc.String())
		if lerr != nil || len(locs) == 0 {
			return nil, xerrors.Errorf("opening copy of %s: %w", pc, err)
		}
		last := err
		for _, l := range locs {
			opened, oerr := other.Open(ctx, l.StorageID, pc)
			if oerr != nil {
				last = oerr
				continue
			}
			return opened, nil
		}
		return nil, xerrors.Errorf("opening copy of %s: %w", pc, last)
	}
	if !space.HasLocal(target) {
		r, err := openSource()
		if err != nil {
			return 0, "", false, err
		}
		defer func() { _ = r.Close() }()
		size, existed, err := space.PutRemote(ctx, target, pc, hashfolder.WithSize(r, pp.RawSize))
		if err != nil {
			return 0, "", false, err
		}
		return size, "", existed, nil
	}

	if size, ok, err := space.StatLocal(target, pc); err != nil {
		return 0, "", false, err
	} else if ok && size >= pp.RawSize {
		return size, "", true, nil
	} else if ok {
		if err := space.DropLocal(target, pc); err != nil {
			return 0, "", false, xerrors.Errorf("dropping partial copy of %s: %w", pc, err)
		}
	}

	if pp.RefCount == 1 {
		if src, ok := local.ExistingLocalFile(storiface.PieceNumber(pp.ID).Ref().ID, storiface.FTPiece); ok {
			size, err := space.AdoptLocal(target, pc, src)
			switch {
			case err == nil:
				return size, src, false, nil
			case errors.Is(err, os.ErrExist):
				size, _, err := space.StatLocal(target, pc)
				return size, "", true, err
			case !errors.Is(err, hashfolder.ErrCrossDevice):
				return 0, "", false, xerrors.Errorf("renaming %s into %s: %w", pc, space.Name(), err)
			}
		}
	}

	r, err := openSource()
	if err != nil {
		return 0, "", false, err
	}
	defer func() { _ = r.Close() }()
	size, err := space.WriteLocal(target, pc, hashfolder.WithSize(r, pp.RawSize))
	if err != nil {
		return 0, "", false, err
	}
	return size, "", false, nil
}

// undoPlacement removes a file this attempt created in space. An adopted file
// goes back to its piece-park path; a copy is deleted. A file that was already
// there is left alone.
func undoPlacement(ctx context.Context, space *hashfolder.ClusterSpace, target string, pc cid.Cid, existed bool, adopted string) {
	if existed {
		return
	}
	if adopted != "" {
		if err := space.ReturnLocal(target, pc, adopted); err != nil {
			log.Errorw("returning piece to piece-park", "space", space.Name(), "piece", pc, "path", adopted, "error", err)
		}
		return
	}
	if err := space.Drop(ctx, target, pc); err != nil {
		log.Warnw("dropping piece after placement rolled back", "space", space.Name(), "piece", pc, "storage", target, "error", err)
	}
}

func sleepTask(ctx context.Context, stillOwned func() bool) error {
	if stillOwned != nil && !stillOwned() {
		return xerrors.Errorf("lost ownership while waiting")
	}
	timer := time.NewTimer(waitInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	if stillOwned != nil && !stillOwned() {
		return xerrors.Errorf("lost ownership while waiting")
	}
	return nil
}

func hasNonPDPRefs(ctx context.Context, db *harmonydb.DB, parkedID int64) (bool, error) {
	var shared bool
	err := db.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM parked_piece_refs r
			WHERE r.piece_id = $1
			  AND NOT EXISTS (SELECT 1 FROM pdp_piecerefs pr WHERE pr.piece_ref = r.ref_id))`, parkedID).Scan(&shared)
	if err != nil {
		return false, xerrors.Errorf("checking non-PDP refs of parked piece %d: %w", parkedID, err)
	}
	return shared, nil
}

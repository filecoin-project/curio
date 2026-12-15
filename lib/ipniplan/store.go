package ipniplan

import (
	"bytes"
	"context"
	"sort"

	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/harmony/harmonydb"
)

// Ad is one planned advertisement row in pdp_ipni_ad.
type Ad struct {
	ContextID   []byte `db:"context_id"`
	Metadata    []byte `db:"metadata"`
	Slot        int    `db:"slot"`
	EntriesKind int16  `db:"entries_kind"`
	Entries     []byte `db:"entries"`
}

// LoadAds reads the planned ads for a piece. The caller passes the v1 piece CID and padded size.
func LoadAds(ctx context.Context, db *harmonydb.DB, pieceCID string, pieceSize int64) ([]Ad, error) {
	var rows []Ad
	err := db.Select(ctx, &rows, `SELECT context_id, metadata, slot, entries_kind, entries
		FROM pdp_ipni_ad
		WHERE piece_cid = $1 AND piece_size = $2
		ORDER BY context_id`, pieceCID, pieceSize)
	if err != nil {
		return nil, xerrors.Errorf("loading IPNI ads for %s: %w", pieceCID, err)
	}
	return rows, nil
}

// SpecsEqual reports whether a and b describe the same advertisement set.
func SpecsEqual(a, b []Spec) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]Spec(nil), a...)
	bs := append([]Spec(nil), b...)
	sort.Slice(as, func(i, j int) bool { return bytes.Compare(as[i].ContextID, as[j].ContextID) < 0 })
	sort.Slice(bs, func(i, j int) bool { return bytes.Compare(bs[i].ContextID, bs[j].ContextID) < 0 })
	for i := range as {
		if !specEqual(as[i], bs[i]) {
			return false
		}
	}
	return true
}

// specEqual reports whether two specs match field-for-field.
func specEqual(a, b Spec) bool {
	return bytes.Equal(a.ContextID, b.ContextID) &&
		bytes.Equal(a.Metadata, b.Metadata) &&
		a.Slot == b.Slot &&
		a.EntriesKind == b.EntriesKind &&
		bytes.Equal(a.Entries, b.Entries)
}

// AdsToSpecs converts stored rows to Spec values.
func AdsToSpecs(rows []Ad) []Spec {
	out := make([]Spec, len(rows))
	for i, r := range rows {
		out[i] = Spec{
			ContextID:   r.ContextID,
			Metadata:    r.Metadata,
			Slot:        r.Slot,
			EntriesKind: r.EntriesKind,
			Entries:     r.Entries,
		}
	}
	return out
}

// ReplaceAds writes specs as the complete planned ad set for the piece.
// When the stored plan differs, it bumps ipni_epoch / ipni_plan_epoch and sets needs_ipni.
// When the plan matches but ipni_plan_epoch is still 0, it stamps the epoch and sets needs_ipni
// so the publisher can reconcile live ads. needIndex is OR'd into needs_indexing.
func ReplaceAds(ctx context.Context, db *harmonydb.DB, pieceCID string, pieceSize int64, specs []Spec, needIndex bool) (unchanged bool, err error) {
	existing, err := LoadAds(ctx, db, pieceCID, pieceSize)
	if err != nil {
		return false, err
	}
	same := SpecsEqual(AdsToSpecs(existing), specs)

	_, err = db.BeginTransaction(ctx, func(tx *harmonydb.Tx) (commit bool, err error) {
		if _, err := tx.Exec(`DELETE FROM pdp_ipni_ad WHERE piece_cid = $1 AND piece_size = $2`, pieceCID, pieceSize); err != nil {
			return false, xerrors.Errorf("clearing IPNI ads for %s: %w", pieceCID, err)
		}
		for _, s := range specs {
			entries := s.Entries
			if entries == nil {
				entries = []byte{}
			}
			if _, err := tx.Exec(`INSERT INTO pdp_ipni_ad
				(piece_cid, piece_size, context_id, metadata, slot, entries_kind, entries)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				pieceCID, pieceSize, s.ContextID, s.Metadata, s.Slot, s.EntriesKind, entries); err != nil {
				return false, xerrors.Errorf("inserting IPNI ad for %s: %w", pieceCID, err)
			}
		}

		if same {
			if _, err := tx.Exec(`UPDATE pdp_piecerefs
				SET ipni_plan_epoch = CASE WHEN ipni_plan_epoch = 0 THEN GREATEST(ipni_epoch, 1) ELSE ipni_plan_epoch END,
				    needs_ipni = needs_ipni OR (ipni_plan_epoch = 0),
				    needs_indexing = needs_indexing OR $2
				WHERE piece_cid = $1 AND indexed_at IS NOT NULL`, pieceCID, needIndex); err != nil {
				return false, xerrors.Errorf("stamping IPNI plan epoch for %s: %w", pieceCID, err)
			}
			return true, nil
		}

		if _, err := tx.Exec(`UPDATE pdp_piecerefs
			SET needs_ipni = TRUE,
			    ipni_epoch = ipni_epoch + 1,
			    ipni_plan_epoch = ipni_epoch + 1,
			    needs_indexing = needs_indexing OR $2
			WHERE piece_cid = $1
			  AND indexed_at IS NOT NULL`, pieceCID, needIndex); err != nil {
			return false, xerrors.Errorf("requeueing IPNI after plan change of %s: %w", pieceCID, err)
		}
		return true, nil
	}, harmonydb.OptionRetry())
	if err != nil {
		return false, err
	}
	return same, nil
}

// ClearAds deletes planned ads for a piece that is being fully removed from IPNI.
// The caller is inside the piece-GC transaction that also removes live ads.
func ClearAds(tx *harmonydb.Tx, pieceCID string, pieceSize int64) error {
	if _, err := tx.Exec(`DELETE FROM pdp_ipni_ad WHERE piece_cid = $1 AND piece_size = $2`, pieceCID, pieceSize); err != nil {
		return xerrors.Errorf("clearing IPNI ads for %s: %w", pieceCID, err)
	}
	if _, err := tx.Exec(`UPDATE pdp_piecerefs
		SET needs_ipni = FALSE,
		    ipni_plan_epoch = ipni_epoch + 1,
		    ipni_epoch = ipni_epoch + 1
		WHERE piece_cid = $1`, pieceCID); err != nil {
		return xerrors.Errorf("advancing IPNI plan epoch after clear of %s: %w", pieceCID, err)
	}
	return nil
}

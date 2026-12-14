package indexing

import (
	"bufio"
	"context"
	"fmt"
	"io"

	"github.com/ipfs/go-cid"
	carv2 "github.com/ipld/go-car/v2"
	"golang.org/x/xerrors"

	"github.com/filecoin-project/curio/lib/storiface"
)

// Chunk slots for explicit one-hash advertisements. They are not adjacent, so the
// serve path does not link a piece-CID chunk to a root chunk. Payload chains stay on slot 0
// with is_pdp false and do not share that key.
const (
	ipniSlotPrivatePiece = 0
	ipniSlotPrivateRoot  = 2
	ipniSlotPublicPiece  = 4
)

// carRoot reads the single CAR root from r.
// The caller passes a piece reader positioned anywhere; this seeks to the start.
func carRoot(r io.ReadSeeker) (cid.Cid, error) {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return cid.Undef, xerrors.Errorf("seeking to CAR start: %w", err)
	}
	br, err := carv2.NewBlockReader(bufio.NewReader(r), carv2.ZeroLengthSectionAsEOF(true))
	if err != nil {
		return cid.Undef, xerrors.Errorf("reading CAR header: %w", err)
	}
	if len(br.Roots) != 1 {
		return cid.Undef, fmt.Errorf("CAR has %d roots", len(br.Roots))
	}
	return br.Roots[0], nil
}

// readCarRoot opens pcidV2 and returns its single CAR root.
// The caller passes a piece CID v2 that this task can read.
func (P *PDPV0IPNITask) readCarRoot(ctx context.Context, pcidV2 cid.Cid) (cid.Cid, error) {
	reader, err := P.openPiece(ctx, pcidV2)
	if err != nil {
		return cid.Undef, err
	}
	defer func() { _ = reader.Close() }()
	root, err := carRoot(reader)
	if err != nil {
		return cid.Undef, xerrors.Errorf("reading CAR root of %s: %w", pcidV2, err)
	}
	return root, nil
}

// openPiece returns a reader for pcidV2. The caller closes it.
func (P *PDPV0IPNITask) openPiece(ctx context.Context, pcidV2 cid.Cid) (storiface.Reader, error) {
	if P.pieces == nil {
		return nil, xerrors.Errorf("piece reader is not configured")
	}
	reader, _, _, err := P.pieces.ReadPieceOrACL(ctx, pcidV2, false)
	if err != nil {
		return nil, xerrors.Errorf("opening piece %s: %w", pcidV2, err)
	}
	if reader == nil {
		return nil, fmt.Errorf("piece %s reader is empty", pcidV2)
	}
	return reader, nil
}

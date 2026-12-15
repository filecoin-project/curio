package ipniplan

import (
	"bufio"
	"fmt"
	"io"

	"github.com/ipfs/go-cid"
	carv2 "github.com/ipld/go-car/v2"
	"golang.org/x/xerrors"
)

// CarRoot reads the single CAR root from r.
// The caller opens the piece at the start of the file.
func CarRoot(r io.Reader) (cid.Cid, error) {
	br, err := carv2.NewBlockReader(bufio.NewReader(r), carv2.ZeroLengthSectionAsEOF(true))
	if err != nil {
		return cid.Undef, xerrors.Errorf("reading CAR header: %w", err)
	}
	if len(br.Roots) != 1 {
		return cid.Undef, fmt.Errorf("CAR has %d roots", len(br.Roots))
	}
	return br.Roots[0], nil
}

package ipniplan

import (
	"bytes"
	"testing"

	"github.com/ipfs/go-cid"
	car "github.com/ipld/go-car"
	"github.com/stretchr/testify/require"
)

func TestCarRoot(t *testing.T) {
	root, err := cid.Parse("bafkzcibfxx3meais3xzh6qn56y6hiasmrufhegoweu3o5ccofs74nfdfr4yn76pqz4pq")
	require.NoError(t, err)

	// CarRoot reads only the header, so the fixture has no blocks.
	var body bytes.Buffer
	require.NoError(t, car.WriteHeader(&car.CarHeader{Roots: []cid.Cid{root}, Version: 1}, &body))
	got, err := CarRoot(bytes.NewReader(body.Bytes()))
	require.NoError(t, err)
	require.True(t, root.Equals(got))

	var two bytes.Buffer
	require.NoError(t, car.WriteHeader(&car.CarHeader{Roots: []cid.Cid{root, root}, Version: 1}, &two))
	_, err = CarRoot(bytes.NewReader(two.Bytes()))
	require.Error(t, err)
}

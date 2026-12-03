package pdp

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCeilDiv(t *testing.T) {
	require.Equal(t, "0", ceilDiv(big.NewInt(0), big.NewInt(10)).String())
	require.Equal(t, "1", ceilDiv(big.NewInt(1), big.NewInt(10)).String())
	require.Equal(t, "1", ceilDiv(big.NewInt(10), big.NewInt(10)).String())
	require.Equal(t, "2", ceilDiv(big.NewInt(11), big.NewInt(10)).String())
	require.Equal(t, "3", ceilDiv(big.NewInt(21), big.NewInt(10)).String())
}


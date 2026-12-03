package pdpv0

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBackoffAfter(t *testing.T) {
	require.Equal(t, "0 seconds", backoffAfter(0))
	require.Equal(t, "5 minutes", backoffAfter(1))
	require.Equal(t, "15 minutes", backoffAfter(2))
	require.Equal(t, "45 minutes", backoffAfter(3))
	require.Equal(t, "2 hours", backoffAfter(4))
	require.Equal(t, "2 hours", backoffAfter(9))
}

func TestExtractRevertSelector(t *testing.T) {
	s := extractRevertSelector(errSelector("execution reverted: 0x96ed3e73"))
	require.Equal(t, "0x96ed3e73", s)
}

type errSelector string

func (e errSelector) Error() string { return string(e) }


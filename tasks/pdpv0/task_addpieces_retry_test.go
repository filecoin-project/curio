package pdpv0

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKickCoalescesBeforeFollowStarts(t *testing.T) {
	task := NewAddPiecesRetryTask(nil, nil, nil)
	starts := 0
	for i := 0; i < 50; i++ {
		if task.arm() {
			starts++
		}
	}
	require.Equal(t, 1, starts)
	require.True(t, task.pending)
	require.True(t, task.scheduled)
}

func TestBackoffAfter(t *testing.T) {
	require.Equal(t, 0, backoffAfter(0))
	require.Equal(t, 5*60, backoffAfter(1))
	require.Equal(t, 15*60, backoffAfter(2))
	require.Equal(t, 45*60, backoffAfter(3))
	require.Equal(t, 2*60*60, backoffAfter(4))
	require.Equal(t, 2*60*60, backoffAfter(9))
}

func TestExtractRevertSelector(t *testing.T) {
	s := extractRevertSelector(errSelector("execution reverted: 0x96ed3e73"))
	require.Equal(t, "0x96ed3e73", s)
}

type errSelector string

func (e errSelector) Error() string { return string(e) }

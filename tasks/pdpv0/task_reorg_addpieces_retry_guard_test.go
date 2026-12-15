package pdpv0

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRollbackAddPiecesTx_doesNotScheduleRetry(t *testing.T) {
	// Finality rollback runs after ChainFinality; the client session in extra_data
	// is expired by then, so it must not schedule AddPiecesRetryTask.
	body, err := os.ReadFile("task_reorg_check.go")
	require.NoError(t, err)
	src := string(body)
	start := strings.Index(src, "func (t *ReorgCheckTask) rollbackAddPiecesTx(")
	require.Greater(t, start, -1)
	rest := src[start:]
	end := strings.Index(rest[1:], "\nfunc ")
	require.Greater(t, end, -1)
	fn := rest[:end+1]
	require.NotContains(t, fn, "next_retry_at")
	require.NotContains(t, fn, "kickAddPiecesRetry")
	require.Contains(t, fn, "markWaitReorged")
}

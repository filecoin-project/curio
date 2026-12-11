package pdpv0

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSelectNextProvingPeriodChallengeEpoch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		height            int64
		windowStart       int64
		challengeWindow   int64
		challengeFinality int64
		maxFinality       int64
		wantSend          bool
		wantEpoch         int64
		wantRetryAt       int64
	}{
		{
			name:              "early in missed period sends window start",
			height:            6_000_000,
			windowStart:       6_002_000,
			challengeWindow:   60,
			challengeFinality: 150,
			maxFinality:       43_200,
			wantSend:          true,
			wantEpoch:         6_002_000,
		},
		{
			name:              "mainnet incident parks until next period",
			height:            6_597_247,
			windowStart:       6_597_247 - 32,
			challengeWindow:   60,
			challengeFinality: 150,
			maxFinality:       43_200,
			wantRetryAt:       6_597_276,
		},
		{
			name:              "mainnet finality band before window parks",
			height:            6_000_100,
			windowStart:       6_000_100 + 100, // less than finality ahead
			challengeWindow:   60,
			challengeFinality: 150,
			maxFinality:       43_200,
			wantRetryAt:       6_000_100 + 100 + 60 + 1,
		},
		{
			name:              "calibnet shape near window end parks",
			height:            1_000_025,
			windowStart:       1_000_000,
			challengeWindow:   20,
			challengeFinality: 10,
			maxFinality:       43_200,
			wantRetryAt:       1_000_021,
		},
		{
			name:              "calibnet early in period sends",
			height:            1_000_000,
			windowStart:       1_000_000 + 220,
			challengeWindow:   20,
			challengeFinality: 10,
			maxFinality:       43_200,
			wantSend:          true,
			wantEpoch:         1_000_220,
		},
		{
			name:              "exactly finality ahead sends",
			height:            5_000_000,
			windowStart:       5_000_150,
			challengeWindow:   60,
			challengeFinality: 150,
			maxFinality:       43_200,
			wantSend:          true,
			wantEpoch:         5_000_150,
		},
		{
			name:              "exactly max finality ahead sends",
			height:            1_000_000,
			windowStart:       1_000_000 + 43_200,
			challengeWindow:   60,
			challengeFinality: 150,
			maxFinality:       43_200,
			wantSend:          true,
			wantEpoch:         1_000_000 + 43_200,
		},
		{
			name:              "window 100 epochs past max finality waits until it is legal",
			height:            1_000_000,
			windowStart:       1_000_000 + 43_300,
			challengeWindow:   60,
			challengeFinality: 150,
			maxFinality:       43_200,
			wantRetryAt:       1_000_100,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := selectNextProvingPeriodChallengeEpoch(tc.height, tc.windowStart, tc.challengeWindow, tc.challengeFinality, tc.maxFinality)
			require.Equal(t, tc.wantSend, got.Send)
			if tc.wantSend {
				require.Equal(t, tc.wantEpoch, got.ChallengeEpoch)
				require.Zero(t, got.RetryAtEpoch)
				return
			}
			require.Equal(t, tc.wantRetryAt, got.RetryAtEpoch)
			require.Zero(t, got.ChallengeEpoch)
		})
	}
}

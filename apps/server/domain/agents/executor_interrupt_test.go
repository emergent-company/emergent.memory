package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// A run cancelled because its executor is going away must stay resumable. If it
// is treated as a failure instead, the terminal write hides it from the reclaim
// sweep (which only examines "working" runs) and the work restarts from step 0.
func TestRunInterruptedByTeardown(t *testing.T) {
	teardownCtx, cancelTeardown := context.WithCancelCause(context.Background())
	cancelTeardown(&QueueTeardownCause{ProjectID: "p", Queue: "coding", Reason: "worker pool stopping"})

	cases := []struct {
		name         string
		queued       bool
		ctxErr       error
		cancelReason string
		handleReason string
		want         bool
	}{
		{
			name:   "bare cancel from a shutting-down server is an interruption",
			queued: true,
			ctxErr: context.Canceled,
			want:   true,
		},
		{
			name:   "queue teardown is an interruption",
			queued: true,
			ctxErr: teardownCtx.Err(),
			want:   true,
		},
		{
			name:   "a foreground run has no job to return to and stays terminal",
			queued: false,
			ctxErr: context.Canceled,
			want:   false,
		},
		{
			name:   "a real timeout is a failure",
			queued: true,
			ctxErr: context.DeadlineExceeded,
			want:   false,
		},
		{
			name:         "step watchdog names its reason and is a failure",
			queued:       true,
			ctxErr:       context.Canceled,
			cancelReason: "agent stopped: step watchdog timeout — no progress within 10m0s",
			want:         false,
		},
		{
			name:         "doom loop names its reason and is a failure",
			queued:       true,
			ctxErr:       context.Canceled,
			cancelReason: "agent stopped: tool-only loop detected — 12 consecutive steps with no assistant text",
			want:         false,
		},
		{
			name:         "a person pressing cancel is terminal",
			queued:       true,
			ctxErr:       context.Canceled,
			handleReason: userCancelReason,
			want:         false,
		},
		{
			name:   "an uncancelled run is not interrupted",
			queued: true,
			ctxErr: nil,
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, runInterruptedByTeardown(tc.queued, tc.ctxErr, tc.cancelReason, tc.handleReason))
		})
	}
}

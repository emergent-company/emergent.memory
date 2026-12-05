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

// TestCancelTerminalOutcome locks how a run whose context ended is finalized.
// The regression it guards (issue #2010): a bare context cancellation — no
// detector reason, no person, no teardown — was recorded as RunStatusError, so
// the worker pool counted it against the agent's consecutive-failure breaker and
// a work run blocked its item as poison. A cancelled worker is not a failure.
func TestCancelTerminalOutcome(t *testing.T) {
	teardownMsg := `agent queue "coding" workers retired (worker pool stopping)`

	cases := []struct {
		name         string
		ctxErr       error
		cancelReason string
		handleReason string
		teardownMsg  string
		wantStatus   AgentRunStatus
		wantReason   string
		wantRecorded string
	}{
		{
			name:         "bare cancel is a lost worker, not a failure",
			ctxErr:       context.Canceled,
			wantStatus:   RunStatusCancelled,
			wantReason:   "worker_lost",
			wantRecorded: CancelReasonWorkerLost,
		},
		{
			name:         "step watchdog is a failure",
			ctxErr:       context.Canceled,
			cancelReason: "agent stopped: step watchdog timeout — no progress within 10m0s",
			wantStatus:   RunStatusError,
			wantReason:   "cancelled",
		},
		{
			name:         "doom loop is a failure",
			ctxErr:       context.Canceled,
			cancelReason: "agent stopped: tool-only loop detected",
			wantStatus:   RunStatusError,
		},
		{
			name:         "a person pressing cancel is a cancel by the operator",
			ctxErr:       context.Canceled,
			handleReason: userCancelReason,
			wantStatus:   RunStatusCancelled,
			wantReason:   "user_cancelled",
			wantRecorded: CancelReasonOperator,
		},
		{
			name:        "queue teardown keeps its own diagnosis and fails the run",
			ctxErr:      context.Canceled,
			teardownMsg: teardownMsg,
			wantStatus:  RunStatusError,
			wantReason:  "queue_teardown",
		},
		{
			name:       "a real timeout is a failure",
			ctxErr:     context.DeadlineExceeded,
			wantStatus: RunStatusError,
			wantReason: "timeout",
		},
		{
			name:         "a detector reason outranks a teardown message",
			ctxErr:       context.Canceled,
			cancelReason: "agent stopped: doom loop",
			teardownMsg:  teardownMsg,
			wantStatus:   RunStatusError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, reason, _, recorded := cancelTerminalOutcome(tc.ctxErr, tc.cancelReason, tc.handleReason, tc.teardownMsg)
			require.Equal(t, tc.wantStatus, status)
			if tc.wantReason != "" {
				require.Equal(t, tc.wantReason, reason)
			}
			require.Equal(t, tc.wantRecorded, recorded)
		})
	}
}

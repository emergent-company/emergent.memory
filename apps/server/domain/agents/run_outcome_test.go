package agents

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestClassifyRunOutcome locks the run-outcome policy from issue #1416: a
// terminal run's class is derived from its status, its error message and its
// tool calls, never from a GitHub lookup.
func TestClassifyRunOutcome(t *testing.T) {
	work := runOutcomeFacts{WorkRun: true}
	cases := []struct {
		name   string
		status AgentRunStatus
		errMsg string
		facts  runOutcomeFacts
		want   FailureClass
	}{
		{
			name:   "completed work run with no artifact is no_artifact",
			status: RunStatusSuccess,
			facts:  work,
			want:   FailureClassNoArtifact,
		},
		{
			name:   "completed work run with a write is not classified",
			status: RunStatusSuccess,
			facts:  runOutcomeFacts{WorkRun: true, HasArtifact: true, TailArtifact: true},
			want:   "",
		},
		{
			name:   "completed work run that stopped writing earlier is non_converging",
			status: RunStatusSuccess,
			facts:  runOutcomeFacts{WorkRun: true, HasArtifact: true, TailArtifact: false},
			want:   FailureClassNonConverging,
		},
		{
			name:   "a chat run completing is not judged on artifacts",
			status: RunStatusSuccess,
			facts:  runOutcomeFacts{WorkRun: false},
			want:   "",
		},
		{
			name:   "watchdog kill is step_watchdog",
			status: RunStatusError,
			errMsg: "agent stopped: step watchdog timeout — no progress within 10m0s",
			want:   FailureClassStepWatchdog,
		},
		{
			name:   "provider failure is provider_error",
			status: RunStatusError,
			errMsg: "openai-compatible: response had no choices",
			want:   FailureClassProviderError,
		},
		{
			name:   "restart is server_restarted",
			status: RunStatusError,
			errMsg: "server restarted while run was in progress",
			want:   FailureClassServerRestart,
		},
		{
			name:   "deadline is timeout",
			status: RunStatusError,
			errMsg: "Run cancelled: timeout exceeded",
			want:   FailureClassTimeout,
		},
		{
			name:   "provider spending-cap 429 is budget, not provider_error",
			status: RunStatusError,
			errMsg: `openai-compatible: endpoint returned 429 (url=https://llm.cloud.b4ng.link/v1 model=deepseek-v4-flash) {"error":{"message":"Budget has been exceeded! Current cost: 20.00317061, Max budget: 20.0","type":"budget_exceeded","code":"429"}}`,
			want:   FailureClassBudget,
		},
		{
			name:   "budget message is budget",
			status: RunStatusError,
			errMsg: "project 123 has exceeded its spending limit",
			want:   FailureClassBudget,
		},
		{
			name:   "unclassified error is failed",
			status: RunStatusError,
			errMsg: "boom",
			want:   FailureClassFailed,
		},
		{
			name:   "empty error message is failed",
			status: RunStatusError,
			want:   FailureClassFailed,
		},
		{
			name:   "user cancel is cancelled",
			status: RunStatusCancelled,
			errMsg: userCancelReason,
			want:   FailureClassCancelled,
		},
		{
			name:   "a step-budget cancel is a step-limit stop, not a person",
			status: RunStatusCancelled,
			errMsg: userCancelReason,
			facts:  runOutcomeFacts{CancelReason: CancelReasonStepBudget},
			want:   FailureClassStepLimit,
		},
		{
			name:   "a worker-lost cancel is worker_lost",
			status: RunStatusCancelled,
			facts:  runOutcomeFacts{CancelReason: CancelReasonWorkerLost},
			want:   FailureClassWorkerLost,
		},
		{
			name:   "a superseded cancel is superseded",
			status: RunStatusCancelled,
			facts:  runOutcomeFacts{CancelReason: CancelReasonSuperseded},
			want:   FailureClassSuperseded,
		},
		{
			name:   "an operator cancel stays cancelled",
			status: RunStatusCancelled,
			errMsg: userCancelReason,
			facts:  runOutcomeFacts{CancelReason: CancelReasonOperator},
			want:   FailureClassCancelled,
		},
		{
			name:   "a cancel with a watchdog reason keeps the real class",
			status: RunStatusCancelled,
			errMsg: "agent stopped: step watchdog timeout — no progress within 10m0s",
			want:   FailureClassStepWatchdog,
		},
		{
			name:   "skipped runs need no class",
			status: RunStatusSkipped,
			want:   "",
		},
		{
			name:   "paused runs are not terminal outcomes",
			status: RunStatusPaused,
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, classifyRunOutcome(tc.status, tc.errMsg, tc.facts))
		})
	}
}

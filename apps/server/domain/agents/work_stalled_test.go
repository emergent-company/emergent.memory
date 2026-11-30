package agents

import (
	"testing"
	"time"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestWorkItemStalled pins the board attention state added for issue #1438: a
// ready item with no live run and no pending job past the threshold is always
// abnormal, while a queued or running item is not.
func TestWorkItemStalled(t *testing.T) {
	now := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
	stale := now.Add(-workItemStallThreshold - time.Minute)
	fresh := now.Add(-time.Minute)
	base := func() *graph.WorkItem {
		return &graph.WorkItem{Status: "ready", UpdatedAt: stale, RunCount: 1, LatestRunStatus: "error"}
	}

	if !workItemStalled(base(), now) {
		t.Fatal("a ready item with no live run and no pending job past the threshold must be stalled")
	}
	queued := base()
	queued.LatestRunQueued = true
	if workItemStalled(queued, now) {
		t.Fatal("a queued run is a pending job, not a stall")
	}
	working := base()
	working.IsWorking = true
	if workItemStalled(working, now) {
		t.Fatal("a live run is not a stall")
	}
	blocked := base()
	blocked.Blocked = true
	if workItemStalled(blocked, now) {
		t.Fatal("a blocked item is a deliberate stop, not a stall")
	}
	freshItem := base()
	freshItem.UpdatedAt = fresh
	if workItemStalled(freshItem, now) {
		t.Fatal("a freshly readied item is still inside the grace window")
	}
	done := base()
	done.Status = "done"
	if workItemStalled(done, now) {
		t.Fatal("only a ready item is a stall")
	}
}

func TestWorkItemStallReasonCarriesLastDiagnostic(t *testing.T) {
	it := &graph.WorkItem{Status: "ready", UpdatedAt: time.Now(), RunCount: 2, LatestRunStatus: "error", LatestRunFailureClass: "model_error"}
	reason := workItemStallReason(it)
	if want := "ready with no live run and no pending job; last run error (failure_class: model_error)"; reason != want {
		t.Fatalf("reason = %q, want %q", reason, want)
	}

	never := &graph.WorkItem{Status: "ready", UpdatedAt: time.Now()}
	if want := "ready with no live run and no pending job; no run has been enqueued"; workItemStallReason(never) != want {
		t.Fatalf("reason = %q, want %q", workItemStallReason(never), want)
	}
}

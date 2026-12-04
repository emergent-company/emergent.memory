package agents

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

var (
	statsNow    = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	statsWindow = 30 * 24 * time.Hour
)

// ver builds a single version row for a work item.
func ver(canonical string, version int, status *string, at time.Time) *graph.WorkItemVersion {
	return &graph.WorkItemVersion{
		CanonicalID: uuid.MustParse(canonical),
		Version:     version,
		Status:      status,
		CreatedAt:   at,
	}
}

func dayCount(days []WorkItemActivityDay, date string) (created, completed, transitioned int) {
	for _, d := range days {
		if d.Date == date {
			return d.Created, d.Completed, d.Transitioned
		}
	}
	return 0, 0, 0
}

func TestComputeWorkItemStats_EmptyHistory(t *testing.T) {
	stats := computeWorkItemStats(nil, AgentWorkStatusConfig{}, statsNow, statsWindow)

	require.Equal(t, 0, stats.CycleTime.Completed)
	require.Equal(t, 0.0, stats.CycleTime.MeanHours)
	require.Equal(t, 0.0, stats.CycleTime.P50Hours)
	require.Equal(t, 0.0, stats.CycleTime.ThroughputPerWeek)
	require.Empty(t, stats.Dwell.Phases)
	require.Equal(t, 0.0, stats.Steps.Completed.Mean)
	require.Equal(t, 0.0, stats.Steps.Open.Mean)
	require.Len(t, stats.Activity.Days, 30)
	require.Equal(t, 0, stats.Rework.Completed)
	require.Equal(t, 0.0, stats.Rework.FirstPassYield)
	require.Empty(t, stats.Backlog.Phases)
}

func TestComputeWorkItemStats_OneItemThroughAllPhases(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000001"
	t0 := statsNow.Add(-10 * 24 * time.Hour)
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), t0),
		ver(id, 2, strptr("review"), t0.Add(2*time.Hour)),
		ver(id, 3, strptr("done"), t0.Add(10*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// Cycle time: created→done = 10h, one completion.
	require.Equal(t, 1, stats.CycleTime.Completed)
	require.Equal(t, 10.0, stats.CycleTime.MeanHours)
	require.Equal(t, 10.0, stats.CycleTime.P50Hours)
	// Throughput: one completion over the aligned 30d window, which at noon is
	// 29d12h = 708h of history (not the nominal 720h), so 708/168 weeks.
	require.InDelta(t, 168.0/708.0, stats.CycleTime.ThroughputPerWeek, 1e-9)

	// Dwell: ready 2h, review 8h.
	require.Len(t, stats.Dwell.Phases, 2)
	ready := stats.Dwell.Phases[0]
	require.Equal(t, "ready", ready.Phase)
	require.Equal(t, 2.0, ready.MeanHours)
	require.Equal(t, 1, ready.Count)
	require.InDelta(t, 0.2, ready.ShareOfCycle, 1e-9)
	review := stats.Dwell.Phases[1]
	require.Equal(t, "review", review.Phase)
	require.Equal(t, 8.0, review.MeanHours)
	require.InDelta(t, 0.8, review.ShareOfCycle, 1e-9)

	// Steps: 3 transitions (ready, review, done).
	require.Equal(t, 3.0, stats.Steps.Completed.Mean)
	require.Equal(t, 3.0, stats.Steps.Completed.P50)
	require.Equal(t, 0.0, stats.Steps.Open.Mean)

	// Rework: first pass.
	require.Equal(t, 1, stats.Rework.Completed)
	require.Equal(t, 0, stats.Rework.Reworked)
	require.Equal(t, 1.0, stats.Rework.FirstPassYield)

	// Activity: all events land on t0's date.
	created, completed, transitioned := dayCount(stats.Activity.Days, t0.UTC().Format("2006-01-02"))
	require.Equal(t, 1, created)
	require.Equal(t, 1, completed)
	require.Equal(t, 3, transitioned)

	require.Empty(t, stats.Backlog.Phases)
}

func TestComputeWorkItemStats_Rework(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000002"
	t0 := statsNow.Add(-5 * 24 * time.Hour)
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), t0),
		ver(id, 2, strptr("review"), t0.Add(2*time.Hour)),
		ver(id, 3, strptr("revision"), t0.Add(4*time.Hour)),
		ver(id, 4, strptr("review"), t0.Add(6*time.Hour)),
		ver(id, 5, strptr("done"), t0.Add(10*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	require.Equal(t, 5.0, stats.Steps.Completed.Mean)
	require.Equal(t, 1, stats.Rework.Reworked)
	require.Equal(t, 0.0, stats.Rework.FirstPassYield)

	// Review visited twice: 2h then 4h.
	var reviewDwell *WorkItemPhaseDwell
	for i := range stats.Dwell.Phases {
		if stats.Dwell.Phases[i].Phase == "review" {
			reviewDwell = &stats.Dwell.Phases[i]
		}
	}
	require.NotNil(t, reviewDwell)
	require.Equal(t, 2, reviewDwell.Count)
	require.Equal(t, 3.0, reviewDwell.MeanHours)
	require.Equal(t, 3.0, reviewDwell.P50Hours)
}

func TestComputeWorkItemStats_OpenItemsAndBacklogBuckets(t *testing.T) {
	const a = "00000000-0000-0000-0000-00000000000a"
	const b = "00000000-0000-0000-0000-00000000000b"
	versions := []*graph.WorkItemVersion{
		ver(a, 1, strptr("ready"), statsNow.Add(-100*24*time.Hour)),
		ver(b, 1, strptr("review"), statsNow.Add(-10*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// No completions in window.
	require.Equal(t, 0, stats.CycleTime.Completed)

	// Open steps: each has a single transition.
	require.Equal(t, 1.0, stats.Steps.Open.Mean)
	require.Equal(t, 1.0, stats.Steps.Open.P50)

	// Backlog: ready has a 100-day-old item (90+), review a 10-day-old (8-30).
	require.Len(t, stats.Backlog.Phases, 2)
	ready := stats.Backlog.Phases[0]
	require.Equal(t, "ready", ready.Phase)
	require.Equal(t, 4, len(ready.Buckets))
	require.Equal(t, 1, ready.Buckets[3].Count) // "90+"
	review := stats.Backlog.Phases[1]
	require.Equal(t, "review", review.Phase)
	require.Equal(t, 1, review.Buckets[1].Count) // "8-30"
}

func TestComputeWorkItemStats_WindowUsesFullHistoryForCycleTime(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000003"
	// Created 100d ago, moved to review 40d ago, done 5d ago: the done event is
	// in-window, so the item counts, and its cycle time spans the full history.
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), statsNow.Add(-100*24*time.Hour)),
		ver(id, 2, strptr("review"), statsNow.Add(-40*24*time.Hour)),
		ver(id, 3, strptr("done"), statsNow.Add(-5*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	require.Equal(t, 1, stats.CycleTime.Completed)
	require.Equal(t, 95.0*24.0, stats.CycleTime.MeanHours)

	// The ready dwell spans the pre-window history (60 days).
	require.Len(t, stats.Dwell.Phases, 2)
	require.Equal(t, "ready", stats.Dwell.Phases[0].Phase)
	require.Equal(t, 60.0*24.0, stats.Dwell.Phases[0].MeanHours)
}

func TestComputeWorkItemStats_CompletedOutsideWindowExcluded(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000004"
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), statsNow.Add(-100*24*time.Hour)),
		ver(id, 2, strptr("done"), statsNow.Add(-60*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)
	require.Equal(t, 0, stats.CycleTime.Completed)
	require.Equal(t, 0.0, stats.Steps.Completed.Mean)
	// Completed outside the window → not open either.
	require.Equal(t, 0.0, stats.Steps.Open.Mean)
	require.Empty(t, stats.Backlog.Phases)
}

func TestComputeWorkItemStats_RenamedPhases(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000005"
	phases := AgentWorkStatusConfig{
		Ready:      "ready",
		InProgress: "in_progress",
		Review:     "checking",
		Revision:   "revision",
		Blocked:    "blocked",
		Done:       "closed",
	}
	t0 := statsNow.Add(-3 * 24 * time.Hour)
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), t0),
		ver(id, 2, strptr("checking"), t0.Add(time.Hour)),
		ver(id, 3, strptr("closed"), t0.Add(3*time.Hour)),
	}

	stats := computeWorkItemStats(versions, phases, statsNow, statsWindow)

	// "closed" is recognised as done, "checking" as review — no hardcoding.
	require.Equal(t, 1, stats.CycleTime.Completed)
	require.Len(t, stats.Dwell.Phases, 2)
	require.Equal(t, "ready", stats.Dwell.Phases[0].Phase)
	require.Equal(t, "review", stats.Dwell.Phases[1].Phase)
	require.Equal(t, 1, stats.Rework.Completed)
}

func TestComputeWorkItemStats_OpenItemMultipleTransitions(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000006"
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), statsNow.Add(-10*24*time.Hour)),
		ver(id, 2, strptr("review"), statsNow.Add(-9*24*time.Hour)),
		ver(id, 3, strptr("in_progress"), statsNow.Add(-8*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// Open: no completion, three transitions counted.
	require.Equal(t, 0, stats.CycleTime.Completed)
	require.Equal(t, 3.0, stats.Steps.Open.Mean)
	require.Equal(t, 3.0, stats.Steps.Open.P50)
	require.Equal(t, 0.0, stats.Steps.Completed.Mean)

	// Backlogged in its current phase (in_progress, entered 8 days ago).
	require.Len(t, stats.Backlog.Phases, 1)
	phase := stats.Backlog.Phases[0]
	require.Equal(t, "in_progress", phase.Phase)
	require.Equal(t, 1, phase.Buckets[1].Count) // "8-30"
}

func TestComputeWorkItemStats_ReopenedItem(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000007"
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), statsNow.Add(-10*24*time.Hour)),
		ver(id, 2, strptr("done"), statsNow.Add(-8*24*time.Hour)),
		ver(id, 3, strptr("blocked"), statsNow.Add(-6*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// First completion is inside the window, so the item counts as completed
	// (creation→first done = 2d) ...
	require.Equal(t, 1, stats.CycleTime.Completed)
	require.Equal(t, 48.0, stats.CycleTime.MeanHours)
	require.Equal(t, 3.0, stats.Steps.Completed.Mean)

	// ... and the trailing blocked re-open also makes it open: both statements
	// are true, so it appears in both populations and is backlogged from the
	// re-open (6 days ago → "0-7").
	require.Equal(t, 3.0, stats.Steps.Open.Mean)
	require.Len(t, stats.Backlog.Phases, 1)
	require.Equal(t, "blocked", stats.Backlog.Phases[0].Phase)
	require.Equal(t, 1, stats.Backlog.Phases[0].Buckets[0].Count)

	// The trailing blocked dwell segment is dropped: only "ready" remains.
	require.Len(t, stats.Dwell.Phases, 1)
	require.Equal(t, "ready", stats.Dwell.Phases[0].Phase)
	require.Equal(t, 48.0, stats.Dwell.Phases[0].MeanHours)
}

// TestComputeWorkItemStats_ReopenedAfterCompletionOutsideWindow pins issue
// #1818: an item completed before the window and re-opened inside it, still
// open at the end, used to be counted nowhere — not a completion in this
// window, and not open because the first done latched. Openness now follows the
// item's current status, so it is backlogged from the re-open and counted among
// the open steps, while cycle time/dwell stay scoped to the first completion.
func TestComputeWorkItemStats_ReopenedAfterCompletionOutsideWindow(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000030"
	reopenedAt := statsNow.Add(-5 * 24 * time.Hour)
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), statsNow.Add(-100*24*time.Hour)),
		ver(id, 2, strptr("done"), statsNow.Add(-60*24*time.Hour)),
		ver(id, 3, strptr("blocked"), reopenedAt),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// Not a completion in this window: the first (and only) completion predates
	// the aligned 30d window.
	require.Equal(t, 0, stats.CycleTime.Completed)
	require.Equal(t, 0.0, stats.CycleTime.MeanHours)
	require.Equal(t, 0.0, stats.Steps.Completed.Mean)
	require.Equal(t, 0, stats.Rework.Completed)
	require.Empty(t, stats.Dwell.Phases, "post-re-open dwell is not accrued")

	// But it is open again, so it counts among open steps and is backlogged in
	// its re-open phase, aged from the re-open (5 days → "0-7").
	require.Equal(t, 3.0, stats.Steps.Open.Mean)
	require.Equal(t, 3.0, stats.Steps.Open.P50)
	require.Len(t, stats.Backlog.Phases, 1)
	phase := stats.Backlog.Phases[0]
	require.Equal(t, "blocked", phase.Phase)
	require.Equal(t, 1, phase.Buckets[0].Count) // "0-7"
	require.Equal(t, 0, phase.Buckets[3].Count) // not aged from the original creation

	// The re-open is visible in the activity series as a transition, but the
	// completion tick stays on the first-completion day (outside the window).
	_, completed, transitioned := dayCount(stats.Activity.Days, dayKey(reopenedAt))
	require.Equal(t, 0, completed)
	require.Equal(t, 1, transitioned)
}

func TestComputeWorkItemStats_ReopenedAndCompletedAgain(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000010"
	// ready@d0 → done@d0+1h → blocked@d1 → done@d1+100d. The second completion
	// is after the first done, so the post-re-open blocked dwell must be dropped;
	// otherwise shareOfCycle would balloon to ~2400.
	d0 := statsNow.Add(-24 * time.Hour)
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), d0),
		ver(id, 2, strptr("done"), d0.Add(time.Hour)),
		ver(id, 3, strptr("blocked"), d0.Add(2*time.Hour)),
		ver(id, 4, strptr("done"), d0.Add(2*time.Hour).Add(100*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// Cycle time is creation → first done (1h), not the second done.
	require.Equal(t, 1, stats.CycleTime.Completed)
	require.Equal(t, 1.0, stats.CycleTime.MeanHours)

	// All four transitions count as steps, but only the pre-completion dwell
	// (ready, 1h) is kept: no "blocked" phase, and share of cycle sums to 1.
	require.Equal(t, 4.0, stats.Steps.Completed.Mean)
	require.Len(t, stats.Dwell.Phases, 1)
	require.Equal(t, "ready", stats.Dwell.Phases[0].Phase)
	require.Equal(t, 1.0, stats.Dwell.Phases[0].MeanHours)
	require.Equal(t, 1.0, stats.Dwell.Phases[0].ShareOfCycle)
}

// TestComputeWorkItemStats_CancelledIsNotBacklog pins issue #1816: a human
// cancel writes the terminal cancelled status, and a cancelled item is closed —
// it must not appear in the backlog-age table nor in the open-item step mean.
func TestComputeWorkItemStats_CancelledIsNotBacklog(t *testing.T) {
	const cancelledID = "00000000-0000-0000-0000-000000000030"
	const openID = "00000000-0000-0000-0000-000000000031"
	versions := []*graph.WorkItemVersion{
		ver(cancelledID, 1, strptr("ready"), statsNow.Add(-10*24*time.Hour)),
		ver(cancelledID, 2, strptr("in_progress"), statsNow.Add(-9*24*time.Hour)),
		ver(cancelledID, 3, strptr("cancelled"), statsNow.Add(-8*24*time.Hour)),
		ver(openID, 1, strptr("ready"), statsNow.Add(-5*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// Only the genuinely open item is backlogged.
	require.Len(t, stats.Backlog.Phases, 1)
	require.Equal(t, "ready", stats.Backlog.Phases[0].Phase)
	require.Equal(t, 1, stats.Backlog.Phases[0].Buckets[0].Count)

	// Cancelled is terminal, so the open-step mean covers one item (the ready
	// one), not two. The cancelled item's three transitions still count toward
	// activity/rework history.
	require.Equal(t, 1.0, stats.Steps.Open.Mean)
	require.Equal(t, 0, stats.CycleTime.Completed)
}

// TestComputeWorkItemStats_CustomCancelledStatus pins that a project's custom
// cancelled status is recognised through the phase map rather than hardcoded.
func TestComputeWorkItemStats_CustomCancelledStatus(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000032"
	phases := AgentWorkStatusConfig{Blocked: "blocked", Cancelled: "wontfix"}
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), statsNow.Add(-4*24*time.Hour)),
		ver(id, 2, strptr("wontfix"), statsNow.Add(-3*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, phases, statsNow, statsWindow)

	require.Empty(t, stats.Backlog.Phases)
	require.Equal(t, 0.0, stats.Steps.Open.Mean)
}

func TestComputeWorkItemStats_CustomStatusBacklogBucket(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000008"
	// A status that matches no configured phase surfaces under its own name.
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("triaged"), statsNow.Add(-5*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	require.Equal(t, 0, stats.CycleTime.Completed)
	require.Len(t, stats.Backlog.Phases, 1)
	phase := stats.Backlog.Phases[0]
	require.Equal(t, "triaged", phase.Phase)
	require.Equal(t, 1, phase.Buckets[0].Count) // "0-7"
}

// TestComputeWorkItemStats_CustomBlockedStatusInBacklog pins that a project that
// spells blocked differently is bucketed under the phase name "blocked", not
// under its raw status string: the phase map translates at the edge
// (issue #1817).
func TestComputeWorkItemStats_CustomBlockedStatusInBacklog(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000008"
	phases := AgentWorkStatusConfig{Blocked: "parked"}
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), statsNow.Add(-9*24*time.Hour)),
		ver(id, 2, strptr("parked"), statsNow.Add(-8*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, phases, statsNow, statsWindow)

	require.Equal(t, 2.0, stats.Steps.Open.Mean, "both transitions count as open steps")
	require.Len(t, stats.Backlog.Phases, 1)
	phase := stats.Backlog.Phases[0]
	require.Equal(t, "blocked", phase.Phase)
	require.Equal(t, 1, phase.Buckets[1].Count) // "8-30"
}

func TestComputeWorkItemStats_OutOfOrderVersions(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000009"
	t0 := statsNow.Add(-10 * 24 * time.Hour)
	// Deliberately scrambled: the function must group and order by version.
	versions := []*graph.WorkItemVersion{
		ver(id, 3, strptr("done"), t0.Add(10*time.Hour)),
		ver(id, 1, strptr("ready"), t0),
		ver(id, 2, strptr("review"), t0.Add(2*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	require.Equal(t, 1, stats.CycleTime.Completed)
	require.Equal(t, 10.0, stats.CycleTime.MeanHours)
	require.Equal(t, 3.0, stats.Steps.Completed.Mean)
	require.Len(t, stats.Dwell.Phases, 2)
	require.Equal(t, "ready", stats.Dwell.Phases[0].Phase)
	require.Equal(t, 2.0, stats.Dwell.Phases[0].MeanHours)
	require.Equal(t, "review", stats.Dwell.Phases[1].Phase)
	require.Equal(t, 8.0, stats.Dwell.Phases[1].MeanHours)
}

// TestComputeWorkItemStats_ActivityTodayInSeriesAndTotals pins issue #1827: a
// wall-clock window start ended the series at yesterday's clock time, so today's
// events were accumulated into a slot the response never rendered and vanished
// from both the series and every total summed from it. Both assertions matter —
// one applied only to the slot list would still drop them from the totals.
func TestComputeWorkItemStats_ActivityTodayInSeriesAndTotals(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000020"
	// Both transitions are today: statsNow is noon UTC.
	versions := []*graph.WorkItemVersion{
		ver(id, 1, strptr("ready"), statsNow.Add(-2*time.Hour)),
		ver(id, 2, strptr("review"), statsNow.Add(-time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	last := stats.Activity.Days[len(stats.Activity.Days)-1]
	require.Equal(t, dayKey(statsNow), last.Date, "the last slot must be today")

	_, _, transitioned := dayCount(stats.Activity.Days, dayKey(statsNow))
	require.Equal(t, 2, transitioned, "today's transitions must be in today's slot")

	sum := 0
	for _, d := range stats.Activity.Days {
		sum += d.Transitioned
	}
	require.Equal(t, 2, sum, "today's transitions must be in the summed series, not only a date lookup")
}

// TestComputeWorkItemStats_ActivitySlotCount pins the axis the consuming page was
// designed against: N slots for an N-day window (it pages 10 days at a time, so a
// short axis also gives it a ragged final page), ending on today.
func TestComputeWorkItemStats_ActivitySlotCount(t *testing.T) {
	cases := []struct {
		name   string
		window time.Duration
		days   int
	}{
		{"7d", 7 * 24 * time.Hour, 7},
		{"30d", 30 * 24 * time.Hour, 30},
		{"90d", 90 * 24 * time.Hour, 90},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stats := computeWorkItemStats(nil, AgentWorkStatusConfig{}, statsNow, tc.window)

			require.Len(t, stats.Activity.Days, tc.days)
			require.Equal(t, "2026-12-02", stats.Activity.Days[tc.days-1].Date, "last slot is today")

			first := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(tc.days - 1))
			require.Equal(t, first.Format("2006-01-02"), stats.Activity.Days[0].Date, "first slot begins the aligned window")
		})
	}
}

// TestComputeWorkItemStats_ActivityWindowBoundaries pins both edges of the window
// — for the activity series and for the completion-gated metrics (cycle time,
// dwell, rework), which share the same windowStart. The bounds are spelled out
// here rather than taken from the code under test, so a wall-clock start
// (now-window = 2026-11-02T12:00Z for a 30d window at 2026-12-02T12:00Z) fails the
// low edge: it admits completions and transitions from before the first emitted
// slot.
func TestComputeWorkItemStats_ActivityWindowBoundaries(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000021"
	// A 30d window at statsNow is the 30 calendar days 2026-11-03 .. 2026-12-02.
	windowStart := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		at        time.Time
		inWindow  bool
		completes bool // the version at `at` moves the item to done
	}{
		{"one second before window start", windowStart.Add(-time.Second), false, false},
		{"one second after window start", windowStart.Add(time.Second), true, false},
		// The completion-gated metrics must agree with the series at both edges:
		// a completion just outside must not count toward cycle time, dwell or
		// rework, and one just inside must.
		{"completion one second before window start", windowStart.Add(-time.Second), false, true},
		{"completion one second after window start", windowStart.Add(time.Second), true, true},
		{"one second before now", statsNow.Add(-time.Second), true, false},
		{"exactly now", statsNow, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The item is open from before the window, so version 2's own
			// transition is the only one the window can contain. Its status must
			// differ from version 1's, or it is not a transition at all.
			status := "review"
			if tc.completes {
				status = "done"
			}
			versions := []*graph.WorkItemVersion{
				ver(id, 1, strptr("ready"), windowStart.Add(-time.Hour)),
				ver(id, 2, strptr(status), tc.at),
			}
			stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

			want := 0
			if tc.inWindow {
				want = 1
			}
			sum := 0
			for _, d := range stats.Activity.Days {
				sum += d.Transitioned
			}
			_, _, transitioned := dayCount(stats.Activity.Days, dayKey(tc.at))
			require.Equal(t, want, sum, "transitions in the summed series")
			require.Equal(t, want, transitioned, "and in the right day's slot")

			// Cycle time counts only completions inside the window; the low edge
			// is where a wall-clock windowStart over-counts.
			completedWant := 0
			if tc.completes && tc.inWindow {
				completedWant = 1
			}
			require.Equal(t, completedWant, stats.CycleTime.Completed, "completions counted must match the window")
			require.Equal(t, completedWant, stats.Rework.Completed, "and so must rework, which shares the flag")
		})
	}
}

// TestComputeWorkItemStats_ThroughputUsesAlignedWindow pins the throughput
// denominator to the window's actual elapsed length rather than the nominal
// selector value: the aligned window is up to a day shorter, so a nominal
// divisor (720h for 30d, 168h for 7d) reads low — worst for 7d just after
// midnight, where only 144h of history are scored as 168h.
func TestComputeWorkItemStats_ThroughputUsesAlignedWindow(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000022"

	cases := []struct {
		name   string
		now    time.Time
		window time.Duration
		days   int
	}{
		{"30d at noon", statsNow, 30 * 24 * time.Hour, 30},
		{"7d just after midnight", time.Date(2026, 12, 2, 0, 10, 0, 0, time.UTC), 7 * 24 * time.Hour, 7},
		{"90d at noon", statsNow, 90 * 24 * time.Hour, 90},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := tc.now.UTC()
			start := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(tc.days - 1))
			elapsedHours := tc.now.Sub(start).Hours()

			// One completion, well inside the window.
			versions := []*graph.WorkItemVersion{
				ver(id, 1, strptr("ready"), start.Add(2*time.Hour)),
				ver(id, 2, strptr("done"), start.Add(3*time.Hour)),
			}
			stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, tc.now, tc.window)

			require.Equal(t, 1, stats.CycleTime.Completed)
			require.InDelta(t, 168.0/elapsedHours, stats.CycleTime.ThroughputPerWeek, 1e-9,
				"throughput must divide by the aligned window's real length")

			// The aligned window is never longer than the nominal one, so the
			// real rate can only read higher than a nominal-denominator rate.
			require.Greater(t, stats.CycleTime.ThroughputPerWeek, 168.0/tc.window.Hours(),
				"a nominal denominator would understate the rate")
		})
	}
}

// TestWorkItemWindowStart pins the derived window start, so a refactor cannot
// reintroduce a wall-clock start: it must be UTC midnight, and the series it
// drives must be exactly N slots from that midnight to today — at any clock time,
// including exactly UTC midnight where a d.Before(now) loop loses a slot.
func TestWorkItemWindowStart(t *testing.T) {
	cases := []struct {
		name   string
		now    time.Time
		window time.Duration
		days   int
	}{
		{"7d at noon", statsNow, 7 * 24 * time.Hour, 7},
		{"30d at noon", statsNow, 30 * 24 * time.Hour, 30},
		{"90d at noon", statsNow, 90 * 24 * time.Hour, 90},
		{"30d on the last second of the day", time.Date(2026, 12, 2, 23, 59, 59, 0, time.UTC), 30 * 24 * time.Hour, 30},
		{"30d exactly at UTC midnight", time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), 30 * 24 * time.Hour, 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := tc.now.UTC()
			today := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
			want := today.AddDate(0, 0, -(tc.days - 1))

			start := workItemWindowStart(tc.now, tc.window)
			require.Equal(t, want, start)
			require.Equal(t, time.UTC, start.Location())
			require.Zero(t, start.Hour())
			require.Zero(t, start.Minute())
			require.Zero(t, start.Second())
			require.Zero(t, start.Nanosecond())

			stats := computeWorkItemStats(nil, AgentWorkStatusConfig{}, tc.now, tc.window)
			require.Len(t, stats.Activity.Days, tc.days)
			require.Equal(t, dayKey(start), stats.Activity.Days[0].Date)
			require.Equal(t, dayKey(tc.now), stats.Activity.Days[tc.days-1].Date)
		})
	}
}

func TestResolveWorkPhases(t *testing.T) {
	t.Run("empty defaults", func(t *testing.T) {
		m := resolveWorkPhases(nil)
		require.Equal(t, "done", m.Done)
		require.Equal(t, "ready", m.Ready)
		require.Equal(t, "review", m.Review)
		require.Equal(t, "cancelled", m.Cancelled)
	})

	t.Run("unanimous override", func(t *testing.T) {
		defs := []*AgentDefinition{
			{WorkConfig: AgentWorkConfig{Status: AgentWorkStatusConfig{Done: "closed", Review: "checking"}}},
			{WorkConfig: AgentWorkConfig{Status: AgentWorkStatusConfig{Done: "closed", Review: "checking"}}},
		}
		m := resolveWorkPhases(defs)
		require.Equal(t, "closed", m.Done)
		require.Equal(t, "checking", m.Review)
		require.Equal(t, "ready", m.Ready) // undeclared keeps default
	})

	t.Run("disagreement keeps default", func(t *testing.T) {
		defs := []*AgentDefinition{
			{WorkConfig: AgentWorkConfig{Status: AgentWorkStatusConfig{Done: "done"}}},
			{WorkConfig: AgentWorkConfig{Status: AgentWorkStatusConfig{Done: "closed"}}},
		}
		m := resolveWorkPhases(defs)
		require.Equal(t, "done", m.Done)
	})
}

func TestParseWorkItemWindow(t *testing.T) {
	d, err := parseWorkItemWindow("")
	require.NoError(t, err)
	require.Equal(t, 30*24*time.Hour, d)

	for _, tc := range []struct {
		in   string
		want time.Duration
	}{
		{"7d", 7 * 24 * time.Hour},
		{"30d", 30 * 24 * time.Hour},
		{"90d", 90 * 24 * time.Hour},
	} {
		d, err := parseWorkItemWindow(tc.in)
		require.NoError(t, err)
		require.Equal(t, tc.want, d)
		require.Equal(t, tc.in, formatWorkItemWindow(d))
	}

	_, err = parseWorkItemWindow("nope")
	require.Error(t, err)
}

// TestGetWorkItemStatsHandler_Validation pins the route sliver of the stats
// endpoint: a missing project id and an invalid window are rejected with a 400
// before the work-action service is reached (the handler has no workActions).
func TestGetWorkItemStatsHandler_Validation(t *testing.T) {
	t.Run("missing project id", func(t *testing.T) {
		h := &Handler{}
		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := h.GetWorkItemStats(c)
		require.Error(t, err)
		var appErr *apperror.Error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	})

	t.Run("invalid window", func(t *testing.T) {
		h := &Handler{}
		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/?window=99d", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetPathValues(echo.PathValues{{Name: "projectId", Value: "p1"}})

		err := h.GetWorkItemStats(c)
		require.Error(t, err)
		var appErr *apperror.Error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	})
}

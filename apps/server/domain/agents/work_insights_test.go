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
func ver(canonical string, version int, status *string, at time.Time) *graph.GraphObject {
	return &graph.GraphObject{
		CanonicalID: uuid.MustParse(canonical),
		Version:     version,
		Status:      status,
		CreatedAt:   at,
		UpdatedAt:   at,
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
	versions := []*graph.GraphObject{
		ver(id, 1, strptr("ready"), t0),
		ver(id, 2, strptr("review"), t0.Add(2*time.Hour)),
		ver(id, 3, strptr("done"), t0.Add(10*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// Cycle time: created→done = 10h, one completion.
	require.Equal(t, 1, stats.CycleTime.Completed)
	require.Equal(t, 10.0, stats.CycleTime.MeanHours)
	require.Equal(t, 10.0, stats.CycleTime.P50Hours)
	require.InDelta(t, 1.0/4.2857142857, stats.CycleTime.ThroughputPerWeek, 1e-9)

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
	versions := []*graph.GraphObject{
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
	versions := []*graph.GraphObject{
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
	versions := []*graph.GraphObject{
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
	versions := []*graph.GraphObject{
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
	versions := []*graph.GraphObject{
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
	versions := []*graph.GraphObject{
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
	versions := []*graph.GraphObject{
		ver(id, 1, strptr("ready"), statsNow.Add(-10*24*time.Hour)),
		ver(id, 2, strptr("done"), statsNow.Add(-8*24*time.Hour)),
		ver(id, 3, strptr("blocked"), statsNow.Add(-6*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	// Completion latches at the first done: cycle time is created→done (2d),
	// and the item is NOT backlogged despite the trailing blocked re-open.
	require.Equal(t, 1, stats.CycleTime.Completed)
	require.Equal(t, 48.0, stats.CycleTime.MeanHours)
	require.Equal(t, 3.0, stats.Steps.Completed.Mean)
	require.Equal(t, 0.0, stats.Steps.Open.Mean)
	require.Empty(t, stats.Backlog.Phases)

	// The trailing blocked dwell segment is dropped: only "ready" remains.
	require.Len(t, stats.Dwell.Phases, 1)
	require.Equal(t, "ready", stats.Dwell.Phases[0].Phase)
	require.Equal(t, 48.0, stats.Dwell.Phases[0].MeanHours)
}

func TestComputeWorkItemStats_ReopenedAndCompletedAgain(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000010"
	// ready@d0 → done@d0+1h → blocked@d1 → done@d1+100d. The second completion
	// is after the first done, so the post-re-open blocked dwell must be dropped;
	// otherwise shareOfCycle would balloon to ~2400.
	d0 := statsNow.Add(-24 * time.Hour)
	versions := []*graph.GraphObject{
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

func TestComputeWorkItemStats_CustomStatusBacklogBucket(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000008"
	// A status that matches no configured phase surfaces under its own name.
	versions := []*graph.GraphObject{
		ver(id, 1, strptr("triaged"), statsNow.Add(-5*24*time.Hour)),
	}

	stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

	require.Equal(t, 0, stats.CycleTime.Completed)
	require.Len(t, stats.Backlog.Phases, 1)
	phase := stats.Backlog.Phases[0]
	require.Equal(t, "triaged", phase.Phase)
	require.Equal(t, 1, phase.Buckets[0].Count) // "0-7"
}

func TestComputeWorkItemStats_OutOfOrderVersions(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000009"
	t0 := statsNow.Add(-10 * 24 * time.Hour)
	// Deliberately scrambled: the function must group and order by version.
	versions := []*graph.GraphObject{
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
	versions := []*graph.GraphObject{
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

// TestComputeWorkItemStats_ActivityWindowBoundaries pins both edges of the window.
// The bounds are spelled out here rather than taken from the code under test, so
// a wall-clock start (now-window = 2026-11-02T12:00Z for a 30d window at
// 2026-12-02T12:00Z) fails the low edge: aligning the axis to midnights would
// otherwise still record 2026-11-02T23:59Z into a bucket no slot renders.
func TestComputeWorkItemStats_ActivityWindowBoundaries(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000021"
	// A 30d window at statsNow is the 30 calendar days 2026-11-03 .. 2026-12-02.
	windowStart := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		at       time.Time
		inWindow bool
	}{
		{"one second before window start", windowStart.Add(-time.Second), false},
		{"one second after window start", windowStart.Add(time.Second), true},
		{"one second before now", statsNow.Add(-time.Second), true},
		{"exactly now", statsNow, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			versions := []*graph.GraphObject{ver(id, 1, strptr("ready"), tc.at)}
			stats := computeWorkItemStats(versions, AgentWorkStatusConfig{}, statsNow, statsWindow)

			sum := 0
			for _, d := range stats.Activity.Days {
				sum += d.Transitioned
			}
			_, _, transitioned := dayCount(stats.Activity.Days, dayKey(tc.at))
			if tc.inWindow {
				require.Equal(t, 1, sum, "the transition must be in the summed series")
				require.Equal(t, 1, transitioned, "and in its own day's slot")
			} else {
				require.Equal(t, 0, sum, "a transition outside the window must not be counted")
				require.Equal(t, 0, transitioned)
			}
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

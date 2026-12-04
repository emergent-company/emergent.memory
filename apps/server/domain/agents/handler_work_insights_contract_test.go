package agents

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWorkItemStatsResponseJSONContract pins the wire names of the six metric
// families the gateway's Insights page reads (issue #1811). The page defines its
// own mirror of this payload (apps/web-ui/gateway/work_insights.go), so a
// renamed or dropped JSON tag on this side still compiles, still passes every
// value-level test, and silently renders zeros on the page. Assert the
// marshalled keys, not the struct fields. The consumer-side twin is
// gateway.TestWorkItemStatsJSONContract.
func TestWorkItemStatsResponseJSONContract(t *testing.T) {
	resp := WorkItemStatsResponse{
		ProjectID: "p1",
		Window:    "30d",
		WorkItemStats: WorkItemStats{
			CycleTime: WorkItemCycleTime{
				Completed:         3,
				MeanHours:         12.5,
				P50Hours:          10,
				ThroughputPerWeek: 0.7,
			},
			Dwell: WorkItemDwell{Phases: []WorkItemPhaseDwell{{
				Phase:        "ready",
				MeanHours:    2,
				P50Hours:     1.5,
				Count:        3,
				ShareOfCycle: 0.2,
			}}},
			Steps: WorkItemSteps{
				Completed: WorkItemStepSummary{Mean: 4, P50: 3},
				Open:      WorkItemStepSummary{Mean: 1.5, P50: 1},
			},
			Activity: WorkItemActivity{Days: []WorkItemActivityDay{{
				Date:         "2026-12-02",
				Created:      2,
				Completed:    1,
				Transitioned: 5,
			}}},
			Rework: WorkItemRework{Completed: 3, Reworked: 1, FirstPassYield: 2.0 / 3.0},
			Backlog: WorkItemBacklog{Phases: []WorkItemBacklogPhase{{
				Phase:   "ready",
				Buckets: []WorkItemBacklogBucket{{Bucket: "0-7", Count: 4}},
			}}},
		},
	}

	raw, err := json.Marshal(resp)
	require.NoError(t, err)

	var obj map[string]any
	require.NoError(t, json.Unmarshal(raw, &obj))

	require.Equal(t, "p1", obj["projectId"])
	require.Equal(t, "30d", obj["window"])

	cycle := jsonObject(t, obj, "cycleTime")
	require.Equal(t, float64(3), cycle["completed"])
	require.Equal(t, 12.5, cycle["meanHours"])
	require.Equal(t, float64(10), cycle["p50Hours"])
	require.Equal(t, 0.7, cycle["throughputPerWeek"])

	dwell := jsonObject(t, obj, "dwell")
	dwellPhases := jsonArray(t, dwell, "phases")
	require.Len(t, dwellPhases, 1)
	phase := dwellPhases[0].(map[string]any)
	require.Equal(t, "ready", phase["phase"])
	require.Equal(t, float64(2), phase["meanHours"])
	require.Equal(t, 1.5, phase["p50Hours"])
	require.Equal(t, float64(3), phase["count"])
	require.Equal(t, 0.2, phase["shareOfCycle"])

	steps := jsonObject(t, obj, "steps")
	completedSteps := jsonObject(t, steps, "completed")
	require.Equal(t, float64(4), completedSteps["mean"])
	require.Equal(t, float64(3), completedSteps["p50"])
	openSteps := jsonObject(t, steps, "open")
	require.Equal(t, 1.5, openSteps["mean"])
	require.Equal(t, float64(1), openSteps["p50"])

	activity := jsonObject(t, obj, "activity")
	days := jsonArray(t, activity, "days")
	require.Len(t, days, 1)
	day := days[0].(map[string]any)
	require.Equal(t, "2026-12-02", day["date"])
	require.Equal(t, float64(2), day["created"])
	require.Equal(t, float64(1), day["completed"])
	require.Equal(t, float64(5), day["transitioned"])

	rework := jsonObject(t, obj, "rework")
	require.Equal(t, float64(3), rework["completed"])
	require.Equal(t, float64(1), rework["reworked"])
	require.InDelta(t, 2.0/3.0, rework["firstPassYield"], 1e-9)

	backlog := jsonObject(t, obj, "backlog")
	backlogPhases := jsonArray(t, backlog, "phases")
	require.Len(t, backlogPhases, 1)
	backlogPhase := backlogPhases[0].(map[string]any)
	require.Equal(t, "ready", backlogPhase["phase"])
	buckets := jsonArray(t, backlogPhase, "buckets")
	require.Len(t, buckets, 1)
	bucket := buckets[0].(map[string]any)
	require.Equal(t, "0-7", bucket["bucket"])
	require.Equal(t, float64(4), bucket["count"])
}

// jsonObject returns obj[key] as a JSON object, failing with the observed type
// when the key is missing or carries another shape.
func jsonObject(t *testing.T, obj map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := obj[key]
	require.True(t, ok, "%q must be present on the wire", key)
	m, ok := v.(map[string]any)
	require.True(t, ok, "%q must be a JSON object, got %T", key, v)
	return m
}

// jsonArray returns obj[key] as a JSON array.
func jsonArray(t *testing.T, obj map[string]any, key string) []any {
	t.Helper()
	v, ok := obj[key]
	require.True(t, ok, "%q must be present on the wire", key)
	a, ok := v.([]any)
	require.True(t, ok, "%q must be a JSON array, got %T", key, v)
	return a
}

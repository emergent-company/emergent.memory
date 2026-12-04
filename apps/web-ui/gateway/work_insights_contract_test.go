package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestWorkItemStatsJSONContract decodes a server-shaped stats envelope into the
// gateway's WorkItemStatsResponse and checks every field the Insights page reads
// survived the wire (issue #1811). The page defines its own mirror of the
// payload, so a renamed server tag decodes to zero here while every page test —
// which builds the struct directly — stays green. The producing side is pinned
// by agents.TestWorkItemStatsResponseJSONContract; together they make tag drift
// fail a test instead of silently rendering an empty page.
func TestWorkItemStatsJSONContract(t *testing.T) {
	const body = `{"success":true,"data":{
		"projectId":"p1",
		"window":"30d",
		"cycleTime":{"completed":3,"meanHours":12.5,"p50Hours":10,"throughputPerWeek":0.7},
		"dwell":{"phases":[{"phase":"ready","meanHours":2,"p50Hours":1.5,"count":3,"shareOfCycle":0.2}]},
		"steps":{"completed":{"mean":4,"p50":3},"open":{"mean":1.5,"p50":1}},
		"activity":{"days":[{"date":"2026-12-02","created":2,"completed":1,"transitioned":5}]},
		"rework":{"completed":3,"reworked":1,"firstPassYield":0.6666666666666666},
		"backlog":{"phases":[{"phase":"ready","buckets":[{"bucket":"0-7","count":4}]}]}
	}}`

	var env successEnvelope[WorkItemStatsResponse]
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("decode stats envelope: %v", err)
	}
	if !env.Success {
		t.Fatalf("success = false")
	}
	s := env.Data
	if s.ProjectID != "p1" || s.Window != "30d" {
		t.Errorf("identity = %q/%q, want p1/30d", s.ProjectID, s.Window)
	}

	if s.CycleTime.Completed != 3 || s.CycleTime.MeanHours != 12.5 ||
		s.CycleTime.P50Hours != 10 || s.CycleTime.ThroughputPerWeek != 0.7 {
		t.Errorf("cycleTime = %+v", s.CycleTime)
	}

	if len(s.Dwell.Phases) != 1 {
		t.Fatalf("dwell phases = %d, want 1", len(s.Dwell.Phases))
	}
	if p := s.Dwell.Phases[0]; p.Phase != "ready" || p.MeanHours != 2 ||
		p.P50Hours != 1.5 || p.Count != 3 || p.ShareOfCycle != 0.2 {
		t.Errorf("dwell phase = %+v", p)
	}

	if s.Steps.Completed.Mean != 4 || s.Steps.Completed.P50 != 3 ||
		s.Steps.Open.Mean != 1.5 || s.Steps.Open.P50 != 1 {
		t.Errorf("steps = %+v", s.Steps)
	}

	if len(s.Activity.Days) != 1 {
		t.Fatalf("activity days = %d, want 1", len(s.Activity.Days))
	}
	if d := s.Activity.Days[0]; d.Date != "2026-12-02" || d.Created != 2 ||
		d.Completed != 1 || d.Transitioned != 5 {
		t.Errorf("activity day = %+v", d)
	}

	if s.Rework.Completed != 3 || s.Rework.Reworked != 1 || s.Rework.FirstPassYield != 2.0/3.0 {
		t.Errorf("rework = %+v", s.Rework)
	}

	if len(s.Backlog.Phases) != 1 {
		t.Fatalf("backlog phases = %d, want 1", len(s.Backlog.Phases))
	}
	bp := s.Backlog.Phases[0]
	if bp.Phase != "ready" || len(bp.Buckets) != 1 || bp.Buckets[0].Bucket != "0-7" || bp.Buckets[0].Count != 4 {
		t.Errorf("backlog phase = %+v", bp)
	}

	// The decoded payload must drive the page's headline figures, not just
	// round-trip: a tag that decodes to zero would still pass a field compare
	// above only if the fixture were zero too, which it is not.
	created, completed, transitioned := workInsightsActivityTotals(s.Activity.Days)
	if created != 2 || completed != 1 || transitioned != 5 {
		t.Errorf("activity totals = %d/%d/%d, want 2/1/5", created, completed, transitioned)
	}
	if got := formatStatsShare(s.Rework.FirstPassYield); got != "67%" {
		t.Errorf("first-pass yield rendered = %q, want 67%%", got)
	}
}

// TestWorkItemStatsClientRequest pins the request the gateway issues for the
// Insights page: GET /api/projects/:projectId/work-items/stats with the selected
// window, since the server 400s an unsupported value and a wrong path would land
// on the board list. The page's window switcher depends on this exact target.
func TestWorkItemStatsClientRequest(t *testing.T) {
	var gotMethod, gotPath, gotWindow string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotWindow = r.Method, r.URL.Path, r.URL.Query().Get("window")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"projectId":"proj","window":"90d"}}`))
	}))
	defer ts.Close()

	m := NewMemoryClient(ts.URL, "proj")
	stats, err := m.WorkItemStats(t.Context(), "90d")
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/projects/proj/work-items/stats" {
		t.Errorf("request = %s %s, want GET /api/projects/proj/work-items/stats", gotMethod, gotPath)
	}
	if gotWindow != "90d" {
		t.Errorf("window query = %q, want 90d", gotWindow)
	}
	if stats == nil || stats.Window != "90d" {
		t.Fatalf("decoded stats = %+v, want window 90d", stats)
	}
}

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
)

// TestScheduleWorkSourceOptionsFromMetadata pins the picker derivation: every
// registered source the endpoint names becomes an option, a known source keeps
// its friendly label, an unknown one is labelled with its registry name, and a
// missing/failed read yields the v1 fallback.
func TestScheduleWorkSourceOptionsFromMetadata(t *testing.T) {
	opts := scheduleWorkSourceOptionsFromMetadata(&AgentTriggerMetadata{
		WorkSources: []string{"consolidation_pairs", "test_new_queue"},
	})
	if len(opts) != 2 {
		t.Fatalf("options = %d, want 2: %+v", len(opts), opts)
	}
	if opts[0].Name != "consolidation_pairs" || !strings.Contains(opts[0].Label, "Consolidation pairs") {
		t.Errorf("known source option = %+v, want its friendly label", opts[0])
	}
	if opts[1].Name != "test_new_queue" || opts[1].Label != "test_new_queue" {
		t.Errorf("unknown source option = %+v, want the registry name as its label", opts[1])
	}

	for _, tc := range []struct {
		name string
		meta *AgentTriggerMetadata
	}{
		{"nil metadata", nil},
		{"empty sources", &AgentTriggerMetadata{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scheduleWorkSourceOptionsFromMetadata(tc.meta)
			if len(got) != len(scheduleFallbackWorkSources) {
				t.Fatalf("options = %d, want the %d-source fallback: %+v", len(got), len(scheduleFallbackWorkSources), got)
			}
			if got[0].Name != scheduleFallbackWorkSources[0].Name {
				t.Errorf("fallback option = %q, want %q", got[0].Name, scheduleFallbackWorkSources[0].Name)
			}
		})
	}
}

// TestScheduleTriggerFormAcceptsRegisteredSource: a form that picks a source the
// endpoint registered must validate, even though it is not in the v1 fallback.
// This is the behaviour the endpoint exists for — a new RegisterWorkSource is
// selectable with no gateway change.
func TestScheduleTriggerFormAcceptsRegisteredSource(t *testing.T) {
	opts := scheduleWorkSourceOptionsFromMetadata(&AgentTriggerMetadata{
		WorkSources: []string{"consolidation_pairs", "test_new_queue"},
	})
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(url.Values{
		"workCheckEnabled": {"on"},
		"workCheckSource":  {"test_new_queue"},
		"workCheckMin":     {"2"},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	f, err := scheduleTriggerFromForm(e.NewContext(req, httptest.NewRecorder()), opts)
	if err != nil {
		t.Fatalf("registered source rejected: %v", err)
	}
	cond := f.conditionValue()
	checks, _ := cond["checks"].([]map[string]any)
	if len(checks) != 1 {
		t.Fatalf("checks = %+v, want one pending_work_min check", cond["checks"])
	}
	params, _ := checks[0]["params"].(map[string]any)
	if params["source"] != "test_new_queue" {
		t.Errorf("source = %v, want test_new_queue", params["source"])
	}
}

// TestTriggerMetadataCachesPerTTL pins the cache: repeated page renders within
// the TTL pay one backend read, and an expired entry is re-read.
func TestTriggerMetadataCachesPerTTL(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	f := &fakeMemory{triggerMetadata: &AgentTriggerMetadata{WorkSources: []string{"test_new_queue"}}}
	s := &Server{
		cfg:                  Config{MemoryProjectID: "proj"},
		memory:               f,
		triggerMetadataClock: func() time.Time { return now },
	}
	ctx := sessProjCtx("tok", "proj")

	meta := s.triggerMetadata(ctx)
	if meta == nil || len(meta.WorkSources) != 1 || meta.WorkSources[0] != "test_new_queue" {
		t.Fatalf("metadata = %+v, want the registered source", meta)
	}
	s.triggerMetadata(ctx)
	if f.triggerMetadataCalls != 1 {
		t.Fatalf("GetAgentTriggerMetadata calls = %d, want 1 inside the TTL", f.triggerMetadataCalls)
	}

	now = now.Add(triggerMetadataTTL)
	s.triggerMetadata(ctx)
	if f.triggerMetadataCalls != 2 {
		t.Fatalf("GetAgentTriggerMetadata calls = %d, want 2 after the TTL", f.triggerMetadataCalls)
	}
}

// TestTriggerMetadataFailureFallsBackUncached: a failed read yields nil (so the
// caller renders the fallback list) and is not cached, so the next render
// retries instead of pinning the fallback for the whole TTL.
func TestTriggerMetadataFailureFallsBackUncached(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	f := &fakeMemory{triggerMetadataErr: errors.New("memory 404 not_found")}
	s := &Server{
		cfg:                  Config{MemoryProjectID: "proj"},
		memory:               f,
		triggerMetadataClock: func() time.Time { return now },
	}
	ctx := sessProjCtx("tok", "proj")

	opts := s.scheduleWorkSourcesForPage(ctx)
	if len(opts) != len(scheduleFallbackWorkSources) || opts[0].Name != scheduleFallbackWorkSources[0].Name {
		t.Fatalf("options = %+v, want the v1 fallback", opts)
	}

	f.triggerMetadataErr = nil
	f.triggerMetadata = &AgentTriggerMetadata{WorkSources: []string{"test_new_queue"}}
	opts = s.scheduleWorkSourcesForPage(ctx)
	if len(opts) != 1 || opts[0].Name != "test_new_queue" {
		t.Fatalf("options = %+v, want the retried registry list", opts)
	}
	if f.triggerMetadataCalls != 2 {
		t.Fatalf("GetAgentTriggerMetadata calls = %d, want 2 (a failure must not be cached)", f.triggerMetadataCalls)
	}
}

// TestSchedulePageRendersRegisteredWorkSource drives the new-schedule page end
// to end: the picker offers the endpoint's source, not only the v1 fallback.
func TestSchedulePageRendersRegisteredWorkSource(t *testing.T) {
	f := &fakeMemory{triggerMetadata: &AgentTriggerMetadata{
		WorkSources: []string{"consolidation_pairs", "test_new_queue"},
	}}
	s := &Server{cfg: Config{MemoryProjectID: "proj", DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/schedules/new", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	html := renderHTML(t, SchedulesNewPage(nil, nil, s.scheduleWorkSourcesForPage(c.Request().Context())))
	if !strings.Contains(html, `value="test_new_queue"`) {
		t.Errorf("new-schedule picker does not offer the registered work source:\n%s", html)
	}
}

// TestSchedulePageRendersStoredMaxConcurrentRuns: an agent stored with
// maxConcurrentRuns > 1 must show it, since the form only toggles onOverlap and
// preserves the number on save. Hiding it made four allowed runs look like one.
func TestSchedulePageRendersStoredMaxConcurrentRuns(t *testing.T) {
	a := &ScheduledAgent{
		ID:           "a1",
		Name:         "Parallel lane",
		CronSchedule: "0 8 * * *",
		Config: map[string]any{
			scheduleConfigConcurrencyKey: map[string]any{
				"maxConcurrentRuns": 4,
				"onOverlap":         "skip",
			},
		},
	}
	html := renderHTML(t, ScheduleDetailPage(scheduleDetailData{Agent: a}))
	if !strings.Contains(html, "maxConcurrentRuns=4") {
		t.Errorf("detail page does not surface the stored maxConcurrentRuns=4:\n%s", html)
	}
}

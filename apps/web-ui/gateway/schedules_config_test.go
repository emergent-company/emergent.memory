package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// storedConsolidationConfig is the shape a real conditional lane carries: the
// scheduling keys this form models plus the lane's own keys (source, merge_cap,
// queue_limit), which memory's UpdateAgent would drop if the gateway sent a
// freshly-built config instead of merging.
const storedConsolidationConfig = `{
  "source": "operator:consolidation-lane",
  "merge_cap": 25,
  "queue_limit": 40,
  "triggerCondition": {
    "mode": "all",
    "checks": [{"type": "pending_work_min", "params": {"source": "consolidation_pairs", "min": 1}}]
  },
  "concurrency": {"maxConcurrentRuns": 1, "onOverlap": "skip"}
}`

// checkedInputRe matches a checkbox input with the given name and a checked
// attribute, whatever order templ emits the attributes in.
func checkedInputRe(name string) *regexp.Regexp {
	return regexp.MustCompile(`name="` + regexp.QuoteMeta(name) + `"[^>]*\bchecked\b`)
}

func decodeConfig(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	return m
}

// TestScheduleTriggerApplyToPreservesUnknownKeys is the load-bearing test for
// updates: memory's UpdateAgent replaces config wholesale when the field is
// present, so the form must send back every key it did not model.
func TestScheduleTriggerApplyToPreservesUnknownKeys(t *testing.T) {
	base := decodeConfig(t, storedConsolidationConfig)
	f := defaultScheduleTriggerForm()
	f.WorkEnabled = true
	f.WorkMin = 2
	f.WorkOnError = scheduleOnErrorSkip

	got := f.applyTo(base)

	for _, k := range []string{"source", "merge_cap", "queue_limit"} {
		if _, ok := got[k]; !ok {
			t.Errorf("applyTo dropped unknown config key %q: %v", k, got)
		}
	}
	if got["source"] != "operator:consolidation-lane" {
		t.Errorf("source = %v", got["source"])
	}
	// The base map must not be mutated: it is the fetched agent's map.
	if _, ok := base["concurrency"]; !ok {
		t.Error("applyTo mutated the base config")
	}
	if baseMin := base["triggerCondition"].(map[string]any)["checks"].([]any)[0].(map[string]any)["params"].(map[string]any)["min"]; baseMin != float64(1) {
		t.Errorf("base config was mutated: min = %v", baseMin)
	}

	cond, ok := got["triggerCondition"].(map[string]any)
	if !ok {
		t.Fatalf("triggerCondition = %v", got["triggerCondition"])
	}
	if cond["mode"] != "all" {
		t.Errorf("mode = %v", cond["mode"])
	}
	checks, _ := cond["checks"].([]map[string]any)
	if len(checks) != 1 {
		t.Fatalf("checks = %v", cond["checks"])
	}
	if checks[0]["type"] != scheduleCheckPendingWorkMin {
		t.Errorf("check type = %v", checks[0]["type"])
	}
	if checks[0]["onError"] != scheduleOnErrorSkip {
		t.Errorf("onError = %v", checks[0]["onError"])
	}
	params, _ := checks[0]["params"].(map[string]any)
	if params["source"] != "consolidation_pairs" || params["min"] != 2 {
		t.Errorf("params = %v", params)
	}

	conc, ok := got["concurrency"].(map[string]any)
	if !ok {
		t.Fatalf("concurrency = %v", got["concurrency"])
	}
	if conc["maxConcurrentRuns"] != 1 || conc["onOverlap"] != scheduleOnOverlapSkip {
		t.Errorf("concurrency = %v", conc)
	}
}

// TestScheduleTriggerApplyToClearsCondition: with both checks off the config
// keeps its other keys and loses triggerCondition, and concurrency is written
// explicitly so the toggle's state is visible.
func TestScheduleTriggerApplyToClearsCondition(t *testing.T) {
	base := decodeConfig(t, storedConsolidationConfig)
	f := defaultScheduleTriggerForm() // nothing enabled

	got := f.applyTo(base)

	if _, ok := got["triggerCondition"]; ok {
		t.Errorf("triggerCondition should be removed, got %v", got["triggerCondition"])
	}
	if got["source"] != "operator:consolidation-lane" || got["queue_limit"] != float64(40) {
		t.Errorf("unknown keys lost: %v", got)
	}
	conc, _ := got["concurrency"].(map[string]any)
	if conc == nil || conc["onOverlap"] != scheduleOnOverlapSkip {
		t.Errorf("concurrency = %v", got["concurrency"])
	}
}

func TestScheduleTriggerApplyToOverlapOnIsParallel(t *testing.T) {
	f := defaultScheduleTriggerForm()
	f.AllowOverlap = true
	got := f.applyTo(nil)
	conc, _ := got["concurrency"].(map[string]any)
	if conc == nil || conc["onOverlap"] != scheduleOnOverlapParallel {
		t.Errorf("concurrency = %v", got["concurrency"])
	}
	if _, ok := got["triggerCondition"]; ok {
		t.Error("no triggerCondition expected")
	}
}

func TestScheduleTriggerApplyToBothChecks(t *testing.T) {
	f := defaultScheduleTriggerForm()
	f.WorkEnabled = true
	f.WindowEnabled = true
	f.Mode = scheduleConditionModeAny
	f.WindowFrom = "22:00"
	f.WindowTo = "06:00"
	f.WindowTZ = "Europe/Berlin"

	cond := f.conditionValue()
	if cond["mode"] != scheduleConditionModeAny {
		t.Errorf("mode = %v", cond["mode"])
	}
	checks, _ := cond["checks"].([]map[string]any)
	if len(checks) != 2 {
		t.Fatalf("checks = %v", checks)
	}
	if checks[1]["type"] != scheduleCheckTimeWindow {
		t.Errorf("second check = %v", checks[1])
	}
	params, _ := checks[1]["params"].(map[string]any)
	if params["from"] != "22:00" || params["to"] != "06:00" || params["tz"] != "Europe/Berlin" {
		t.Errorf("window params = %v", params)
	}
}

func TestScheduleTriggerFromConfig(t *testing.T) {
	a := &ScheduledAgent{Config: decodeConfig(t, storedConsolidationConfig)}
	f := scheduleTriggerFromConfig(a)

	if !f.WorkEnabled {
		t.Error("work check should be enabled")
	}
	if f.WorkSource != "consolidation_pairs" {
		t.Errorf("source = %q", f.WorkSource)
	}
	if f.WorkMin != 1 {
		t.Errorf("min = %d", f.WorkMin)
	}
	if f.AllowOverlap {
		t.Error("overlap should be off (single-flight)")
	}
	if f.WindowEnabled {
		t.Error("window check should be off")
	}
	if f.Mode != scheduleConditionModeAll {
		t.Errorf("mode = %q", f.Mode)
	}
}

func TestScheduleTriggerFromConfigDefaults(t *testing.T) {
	// nil config, empty config, and an unparseable condition all degrade to the
	// defaults instead of failing the page.
	for name, cfg := range map[string]map[string]any{
		"nil":     nil,
		"empty":   {},
		"garbage": {"triggerCondition": "not-an-object", "concurrency": 7},
	} {
		f := scheduleTriggerFromConfig(&ScheduledAgent{Config: cfg})
		if f.WorkEnabled || f.WindowEnabled || f.AllowOverlap {
			t.Errorf("%s: unexpected enabled section: %+v", name, f)
		}
		if f.WorkSource != scheduleFallbackWorkSources[0].Name || f.WorkMin != scheduleDefaultWorkMin {
			t.Errorf("%s: defaults not applied: %+v", name, f)
		}
	}
}

func TestScheduleTriggerFromFormValidation(t *testing.T) {
	cases := []struct {
		name    string
		form    url.Values
		wantErr string
	}{
		{
			name:    "bad work source",
			form:    url.Values{"workCheckEnabled": {"on"}, "workCheckSource": {"nope"}},
			wantErr: "unknown pending-work source",
		},
		{
			name:    "non-numeric min",
			form:    url.Values{"workCheckEnabled": {"on"}, "workCheckMin": {"lots"}},
			wantErr: "whole number",
		},
		{
			name:    "negative min",
			form:    url.Values{"workCheckEnabled": {"on"}, "workCheckMin": {"-2"}},
			wantErr: "zero or more",
		},
		{
			name:    "missing window start",
			form:    url.Values{"windowCheckEnabled": {"on"}, "windowCheckFrom": {""}, "windowCheckTo": {"08:00"}},
			wantErr: "start must be HH:MM",
		},
		{
			name:    "equal window bounds",
			form:    url.Values{"windowCheckEnabled": {"on"}, "windowCheckFrom": {"08:00"}, "windowCheckTo": {"08:00"}},
			wantErr: "must differ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			_, err := scheduleTriggerFromForm(e.NewContext(req, httptest.NewRecorder()), nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestScheduleTriggerFromFormDefaults(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	f, err := scheduleTriggerFromForm(e.NewContext(req, httptest.NewRecorder()), nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.hasCondition() {
		t.Error("empty form must declare no condition")
	}
	if f.AllowOverlap {
		t.Error("overlap defaults off")
	}
	if f.Mode != scheduleConditionModeAll {
		t.Errorf("mode = %q", f.Mode)
	}
}

// TestScheduleUpdateMergesStoredConfig drives the edit handler end to end: the
// agent's stored lane config must survive an update that only touched the
// trigger condition and the overlap toggle.
func TestScheduleUpdateMergesStoredConfig(t *testing.T) {
	f := &fakeMemory{scheduledAgents: []ScheduledAgent{{
		ID:           "a1",
		Name:         "Consolidation decider",
		CronSchedule: "*/5 * * * *",
		Enabled:      true,
		TriggerType:  "schedule",
		Config:       decodeConfig(t, storedConsolidationConfig),
	}}}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/schedules/:id/update", s.uiScheduleUpdate)

	form := url.Values{
		"name":              {"Consolidation decider"},
		"cronSchedule":      {"*/5 * * * *"},
		"agentDefinitionId": {"def-1"},
		"enabled":           {"on"},
		"workCheckEnabled":  {"on"},
		"workCheckSource":   {"consolidation_pairs"},
		"workCheckMin":      {"4"},
		"conditionMode":     {"all"},
		"allowOverlap":      {"on"},
	}
	req := httptest.NewRequest(http.MethodPost, "/schedules/a1/update", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/schedules?updated=1" {
		t.Fatalf("update: status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	if f.updatedScheduled == nil {
		t.Fatal("update not forwarded")
	}
	cfg := f.updatedScheduled.Config
	for _, k := range []string{"source", "merge_cap", "queue_limit"} {
		if _, ok := cfg[k]; !ok {
			t.Errorf("stored config key %q lost on update: %v", k, cfg)
		}
	}
	cond, _ := cfg["triggerCondition"].(map[string]any)
	if cond == nil {
		t.Fatalf("triggerCondition not written: %v", cfg)
	}
	checks, _ := cond["checks"].([]map[string]any)
	if len(checks) != 1 {
		t.Fatalf("checks = %v", cond["checks"])
	}
	params, _ := checks[0]["params"].(map[string]any)
	if params["min"] != 4 {
		t.Errorf("min = %v, want 4", params["min"])
	}
	conc, _ := cfg["concurrency"].(map[string]any)
	if conc == nil || conc["onOverlap"] != scheduleOnOverlapParallel {
		t.Errorf("concurrency = %v", cfg["concurrency"])
	}
}

// TestScheduleUpdateClearsConditionWhenUnchecked: unticking the condition must
// delete the key rather than write an empty condition, and the lane's own keys
// still survive.
func TestScheduleUpdateClearsConditionWhenUnchecked(t *testing.T) {
	f := &fakeMemory{scheduledAgents: []ScheduledAgent{{
		ID: "a1", Name: "Lane", CronSchedule: "*/5 * * * *", Enabled: true,
		Config: decodeConfig(t, storedConsolidationConfig),
	}}}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/schedules/:id/update", s.uiScheduleUpdate)

	form := url.Values{
		"name":              {"Lane"},
		"cronSchedule":      {"*/5 * * * *"},
		"agentDefinitionId": {"def-1"},
	}
	req := httptest.NewRequest(http.MethodPost, "/schedules/a1/update", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e.ServeHTTP(httptest.NewRecorder(), req)

	if f.updatedScheduled == nil {
		t.Fatal("update not forwarded")
	}
	if _, ok := f.updatedScheduled.Config["triggerCondition"]; ok {
		t.Errorf("triggerCondition not cleared: %v", f.updatedScheduled.Config)
	}
	if f.updatedScheduled.Config["source"] != "operator:consolidation-lane" {
		t.Errorf("lane source lost: %v", f.updatedScheduled.Config)
	}
}

// TestScheduleCreateDraftKeepsTriggerSection: a rejected create must re-render
// the trigger section with what the operator typed, not the defaults.
func TestScheduleCreateDraftKeepsTriggerSection(t *testing.T) {
	f := &fakeMemory{}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/schedules", s.uiScheduleCreate)

	form := url.Values{
		"name":               {"X"},
		"cronSchedule":       {"*/5 * * * *"},
		"workCheckEnabled":   {"on"},
		"workCheckMin":       {"7"},
		"windowCheckEnabled": {"on"},
		"windowCheckFrom":    {"09:00"},
		"windowCheckTo":      {"17:00"},
		"allowOverlap":       {"on"},
		// no agentDefinitionId → validation error, re-render
	}
	req := httptest.NewRequest(http.MethodPost, "/schedules", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 re-render", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`name="workCheckMin"`,
		`value="7"`,
		`value="09:00"`,
		`value="17:00"`,
		`name="allowOverlap"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("re-rendered create form missing %q", want)
		}
	}
	// The overlap switch must come back checked (the toggle emits attributes in
	// component order, so match the input tag rather than adjacent text).
	if !checkedInputRe("allowOverlap").MatchString(body) {
		t.Error("re-rendered create form lost the checked overlap toggle")
	}
}

// TestSchedulePagesRenderTriggerFields asserts both forms carry the section,
// so an operator can set the condition at create time as well as on edit.
func TestSchedulePagesRenderTriggerFields(t *testing.T) {
	defs := []AgentDefinitionSummary{{ID: "def-1", Name: "memory"}}
	for name, html := range map[string]string{
		"new":    renderHTML(t, SchedulesNewPage(defs, nil, nil)),
		"detail": renderHTML(t, ScheduleDetailPage(scheduleDetailData{Agent: &ScheduledAgent{ID: "a1", Name: "S", CronSchedule: "0 8 * * *"}, Defs: defs})),
	} {
		for _, want := range []string{
			`name="workCheckEnabled"`,
			`name="workCheckSource"`,
			`name="workCheckMin"`,
			`name="workCheckOnError"`,
			`name="windowCheckEnabled"`,
			`name="windowCheckFrom"`,
			`name="windowCheckTo"`,
			`name="windowCheckTZ"`,
			`name="windowCheckOnError"`,
			`name="conditionMode"`,
			`name="allowOverlap"`,
			"consolidation_pairs",
			"Allow overlapping runs",
			"Run only when there is work",
		} {
			if !strings.Contains(html, want) {
				t.Errorf("%s page missing %q", name, want)
			}
		}
		// The cron hint must name both floors.
		if !strings.Contains(html, "5 minutes when a run condition") {
			t.Errorf("%s page missing the conditional cron floor hint", name)
		}
	}
}

// TestScheduleDetailShowsSkipReason: a skipped last run has to say why, both in
// the header badge row and on the run row.
func TestScheduleDetailShowsSkipReason(t *testing.T) {
	reason := "pending_work_min(consolidation_pairs)=0 (min 1)"
	status := "skipped"
	html := renderHTML(t, ScheduleDetailPage(scheduleDetailData{
		Agent: &ScheduledAgent{
			ID: "a1", Name: "Lane", CronSchedule: "*/5 * * * *",
			LastRunStatus: &status, Config: nil,
		},
		Runs: []ScheduledAgentRun{{
			ID: "r1", AgentID: "a1", Status: "skipped",
			StartedAt: "2026-08-26T08:00:00Z", SkipReason: &reason,
		}},
	}))

	if !strings.Contains(html, `data-testid="schedule-last-skip-reason"`) {
		t.Error("header skip-reason badge missing")
	}
	if !strings.Contains(html, "pending_work_min(consolidation_pairs)=0 (min 1)") {
		t.Error("skip reason text missing")
	}
	if !strings.Contains(html, "skipped: pending_work_min") {
		t.Error("run row skip reason missing")
	}
}

func TestScheduleRunSkipReason(t *testing.T) {
	reason := "condition: time_window outside 08:00–18:00"
	if got := scheduleRunSkipReason(ScheduledAgentRun{Status: "skipped", SkipReason: &reason}); got != reason {
		t.Errorf("got %q", got)
	}
	// Not skipped → no reason even if the field is somehow set.
	if got := scheduleRunSkipReason(ScheduledAgentRun{Status: "completed", SkipReason: &reason}); got != "" {
		t.Errorf("completed run reported a skip reason %q", got)
	}
	if got := scheduleRunSkipReason(ScheduledAgentRun{Status: "skipped"}); got != "" {
		t.Errorf("nil reason = %q", got)
	}
}

// TestCreateScheduledAgentForwardsConfig: the JSON create path must pass config
// through, and memory's validation copy must reach the caller rather than being
// flattened into a generic 502 body.
func TestCreateScheduledAgentForwardsConfigAndSurfacesValidation(t *testing.T) {
	f := &fakeMemory{}
	_, e := newSchedulesEcho(f)
	body := `{"name":"Lane","cronSchedule":"*/5 * * * *","agentDefinitionId":"def-1","config":{"concurrency":{"maxConcurrentRuns":1,"onOverlap":"skip"}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/schedules", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(f.createdScheduled) != 1 {
		t.Fatal("create not forwarded")
	}
	if _, ok := f.createdScheduled[0].Config["concurrency"]; !ok {
		t.Errorf("config not forwarded: %v", f.createdScheduled[0].Config)
	}

	// A 4xx from memory keeps its message and its status (agentMemoryError),
	// unlike the old generic 502 "memory service unavailable": a caller has to be
	// able to tell "your request was wrong" from "the service failed".
	f2 := &fakeMemory{schedErr: &memoryHTTPError{Status: http.StatusBadRequest, Message: "cron interval 5m is below minimum 15m"}}
	_, e2 := newSchedulesEcho(f2)
	req2 := httptest.NewRequest(http.MethodPost, "/api/schedules", strings.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	e2.ServeHTTP(rec2, req2)
	if !strings.Contains(rec2.Body.String(), "below minimum 15m") {
		t.Errorf("validation copy not surfaced: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if strings.Contains(rec2.Body.String(), "memory service unavailable") {
		t.Error("generic body used for a validation rejection")
	}
	if rec2.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 (memory's own status), body=%s", rec2.Code, rec2.Body.String())
	}

	// A 5xx is still an outage: 502, not the backend's status.
	f3 := &fakeMemory{schedErr: &memoryHTTPError{Status: http.StatusServiceUnavailable, Message: "boom"}}
	_, e3 := newSchedulesEcho(f3)
	req3 := httptest.NewRequest(http.MethodPost, "/api/schedules", strings.NewReader(body))
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	e3.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusBadGateway {
		t.Errorf("5xx status = %d, want 502", rec3.Code)
	}
}

// TestScheduleTriggerApplyToPreservesMaxConcurrentRuns: only onOverlap is
// modelled by the form, so a stored maxConcurrentRuns above 1 (honoured
// server-side) must survive an edit instead of being reset to 1.
func TestScheduleTriggerApplyToPreservesMaxConcurrentRuns(t *testing.T) {
	base := map[string]any{"concurrency": map[string]any{"maxConcurrentRuns": 4, "onOverlap": "skip"}}
	f := defaultScheduleTriggerForm()
	got := f.applyTo(base)
	conc, _ := got["concurrency"].(map[string]any)
	if conc == nil || conc["maxConcurrentRuns"] != 4 {
		t.Errorf("stored maxConcurrentRuns clobbered: %v", got["concurrency"])
	}

	// The overwrite branch: turning overlap on must not touch the stored max.
	f.AllowOverlap = true
	conc, _ = f.applyTo(base)["concurrency"].(map[string]any)
	if conc["maxConcurrentRuns"] != 4 || conc["onOverlap"] != scheduleOnOverlapParallel {
		t.Errorf("overlap-on clobbered the stored max: %v", conc)
	}

	// Absent, zero and unreadable all fall back to single-flight.
	for name, b := range map[string]map[string]any{
		"absent":     {},
		"nil value":  {"concurrency": nil},
		"zero":       {"concurrency": map[string]any{"maxConcurrentRuns": 0}},
		"unreadable": {"concurrency": "nope"},
	} {
		conc, _ := f.applyTo(b)["concurrency"].(map[string]any)
		if conc == nil || conc["maxConcurrentRuns"] != 1 {
			t.Errorf("%s: maxConcurrentRuns = %v, want 1", name, conc["maxConcurrentRuns"])
		}
	}
}

// TestScheduleTriggerFromFormIgnoresDisabledCheck: text left in a disabled
// check's fields must not block the save — the check is off, so nothing is sent.
func TestScheduleTriggerFromFormIgnoresDisabledCheck(t *testing.T) {
	e := echo.New()
	// workCheckEnabled absent (off) with stale, non-numeric text in the min field.
	form := url.Values{"workCheckMin": {"lots"}, "conditionMode": {"all"}}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	f, err := scheduleTriggerFromForm(e.NewContext(req, httptest.NewRecorder()), nil)
	if err != nil {
		t.Fatalf("disabled check blocked the save: %v", err)
	}
	if f.hasCondition() {
		t.Errorf("disabled check produced a condition: %+v", f)
	}
	got := f.applyTo(nil)
	if _, ok := got["triggerCondition"]; ok {
		t.Errorf("triggerCondition written for a disabled check: %v", got["triggerCondition"])
	}
}

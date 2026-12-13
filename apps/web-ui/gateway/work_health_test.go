package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// TestBoardAgentHealthRows pins the row policy: which run explains an agent's
// readout, what its line says (a cancellation is not a failure), the item it was
// bound to, and the one verb the row offers. Pure, so it needs no server.
func TestBoardAgentHealthRows(t *testing.T) {
	subject := "obj-1"
	subject2 := "obj-2"
	failed := "provider error: 503 unavailable"
	cancelledReason := map[string]any{"reason": "worker_lost"}

	agents := []ScheduledAgent{
		{ID: "a1", Name: "failing", TriggerType: "reaction", Enabled: true, ConsecutiveFailures: 2},
		{ID: "a2", Name: "cancelled-only", TriggerType: "reaction", Enabled: true, ConsecutiveFailures: 1},
		{ID: "a3", Name: "disabled", TriggerType: "reaction", Enabled: false, ConsecutiveFailures: 5,
			DisabledReason: strPtr("disabled after 5 consecutive failures")},
		{ID: "a4", Name: "unknown-history", TriggerType: "schedule", Enabled: true, ConsecutiveFailures: 4},
		{ID: "a5", Name: "live-work", TriggerType: "reaction", Enabled: true, ConsecutiveFailures: 1},
	}
	runs := map[string][]ScheduledAgentRun{
		"a1": {
			// A cancellation is evidence but a failure outranks it, whatever
			// the timestamps say.
			{ID: "r-cancel-newer", AgentID: "a1", Status: "cancelled", StartedAt: "2026-12-01T12:00:00Z", FailureClass: strPtr("worker_lost"), Summary: cancelledReason},
			{ID: "r-fail", AgentID: "a1", Status: "failed", StartedAt: "2026-12-01T11:00:00Z", SubjectObjectID: &subject, ErrorMessage: &failed},
		},
		"a2": {
			{ID: "r-cancel", AgentID: "a2", Status: "cancelled", StartedAt: "2026-12-01T11:00:00Z", FailureClass: strPtr("worker_lost"), Summary: cancelledReason},
		},
		"a3": {},
		// a4 is deliberately absent: the history read failed for it, which is
		// "unknown", not "no failed run".
		"a5": {
			{ID: "r-live", AgentID: "a5", Status: "failed", StartedAt: "2026-12-01T11:00:00Z", SubjectObjectID: &subject2},
		},
	}
	items := workItemsByID([]WorkItem{
		{CanonicalID: subject, Name: "Feedback on h4", Status: "blocked", Blocked: true, LatestRunStatus: "failed", LatestRunFailureClass: "step_watchdog"},
		{CanonicalID: subject2, Name: "Live ticket", Status: "in_progress", IsWorking: true, LatestRunStatus: "running"},
	})

	rows := boardAgentHealthRows(agents, runs, items)
	if len(rows) != len(agents) {
		t.Fatalf("rows = %d, want %d", len(rows), len(agents))
	}
	byName := map[string]boardAgentHealth{}
	for _, r := range rows {
		byName[r.Name] = r
	}

	failing := byName["failing"]
	if !failing.RunsKnown || failing.RunID != "r-fail" || failing.Cancelled {
		t.Errorf("a failing agent must resolve its newest failed run: %+v", failing)
	}
	if !strings.Contains(failing.Failure, "503 unavailable") {
		t.Errorf("failure text = %q", failing.Failure)
	}
	if !failing.SubjectBound || failing.SubjectLabel != "Feedback on h4" || !failing.SubjectBlocked {
		t.Errorf("the bound item was not joined: %+v", failing)
	}
	if failing.Action != "retry" {
		t.Errorf("a blocked item with a deterministic class retries, got %q", failing.Action)
	}

	cancelled := byName["cancelled-only"]
	if !cancelled.Cancelled || cancelled.RunID != "r-cancel" {
		t.Errorf("a cancelled-only history must still name its run: %+v", cancelled)
	}
	if !strings.Contains(cancelled.Failure, "Run was cancelled") || !strings.Contains(cancelled.Failure, "worker running it disappeared") {
		t.Errorf("cancellation line = %q", cancelled.Failure)
	}
	if cancelled.Action != "" {
		t.Errorf("a cancellation with no bound item offers no action, got %q", cancelled.Action)
	}

	disabled := byName["disabled"]
	if disabled.Action != "enable" {
		t.Errorf("a disabled agent's recovery verb is enable, got %q", disabled.Action)
	}
	if disabled.DisabledReason != "disabled after 5 consecutive failures" {
		t.Errorf("disabled reason = %q", disabled.DisabledReason)
	}

	unknown := byName["unknown-history"]
	if unknown.RunsKnown {
		t.Errorf("a missing history read must be unknown, not empty: %+v", unknown)
	}
	if unknown.RunID != "" || unknown.Failure != "" {
		t.Errorf("an unread history must not invent a cause: %+v", unknown)
	}

	live := byName["live-work"]
	if live.Action != "" {
		t.Errorf("a live item is not retried, got %q", live.Action)
	}
}

// TestBoardAgentHealthRowsStepLimitContinues pins the one place the verb differs:
// a step-limit or budget park continues, everything else retries.
func TestBoardAgentHealthRowsStepLimitContinues(t *testing.T) {
	subject := "obj-1"
	agents := []ScheduledAgent{{ID: "a1", Name: "reader", TriggerType: "reaction", Enabled: true, ConsecutiveFailures: 1}}
	runs := map[string][]ScheduledAgentRun{
		"a1": {{ID: "r1", AgentID: "a1", Status: "cancelled", StartedAt: "2026-12-01T11:00:00Z", SubjectObjectID: &subject, FailureClass: strPtr("step_limit")}},
	}
	items := workItemsByID([]WorkItem{{CanonicalID: subject, Name: "Long job", Status: "blocked", Blocked: true, LatestRunStatus: "cancelled", LatestRunFailureClass: "step_limit"}})

	rows := boardAgentHealthRows(agents, runs, items)
	if len(rows) != 1 || rows[0].Action != "continue" {
		t.Fatalf("step-limit park must continue: %+v", rows)
	}
}

// TestBoardAgentHealthFailureLineRedactsAndBounds pins that the row is a safe
// one-line summary: secret shapes are redacted (the run page's full text is
// already redacted too, but the row must not regress that), and a huge provider
// error is capped.
func TestBoardAgentHealthFailureLineRedactsAndBounds(t *testing.T) {
	errText := "call failed with key sk-abcdefghijklmnopqrstuvwxyz0123456789 and then " + strings.Repeat("x", 400)
	run := ScheduledAgentRun{ID: "r1", Status: "failed", ErrorMessage: &errText}
	line := boardHealthFailureLine(run)
	if strings.Contains(line, "sk-abcdefghijklmnopqrstuvwxyz") {
		t.Errorf("the row leaks a secret: %q", line)
	}
	if !strings.Contains(line, "[redacted]") {
		t.Errorf("the row must mark the redaction: %q", line)
	}
	if len([]rune(line)) > maxHealthFailureTextRunes {
		t.Errorf("line is %d runes, want <= %d", len([]rune(line)), maxHealthFailureTextRunes)
	}
}

// TestBoardHealthAlertMessage pins the banner copy against the state it claims.
// The blanket "their work is not running" was false for an enabled agent that was
// failing while its other runs were in flight.
func TestBoardHealthAlertMessage(t *testing.T) {
	if got := boardHealthAlertMessage([]boardAgentHealth{{Enabled: true, Failures: 2}}); got != "Some agents are failing their runs." {
		t.Errorf("failing-only copy = %q", got)
	}
	if got := boardHealthAlertMessage([]boardAgentHealth{{Enabled: false}}); got != "Some agents are disabled, so their work is not running." {
		t.Errorf("disabled-only copy = %q", got)
	}
	if got := boardHealthAlertMessage([]boardAgentHealth{{Enabled: true, Failures: 1}, {Enabled: false, Failures: 3}}); got != "Some agents are disabled or failing their runs." {
		t.Errorf("mixed copy = %q", got)
	}
}

// TestUIScheduleToggleReturnTo pins that the health row's Enable action comes
// back to the board it was posted from — and that an off-board or unsafe
// return_to still lands on the schedules page (the toggle's default).
func TestUIScheduleToggleReturnTo(t *testing.T) {
	post := func(returnTo string) *httptest.ResponseRecorder {
		f := &fakeMemory{scheduledAgents: []ScheduledAgent{{ID: "a1", Name: "worker", Enabled: false}}}
		s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
		e := echo.New()
		e.POST("/schedules/:id/toggle", s.uiScheduleToggle)
		form := url.Values{"enabled": {"on"}, "return_to": {returnTo}}
		req := httptest.NewRequest(http.MethodPost, "/schedules/a1/toggle", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	rec := post("/work/board?type=Task")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/work/board?type=Task" {
		t.Errorf("Location = %q, want the board it was posted from", loc)
	}

	// No return_to (the schedules page's own form) and an unsafe value both fall
	// back to /schedules.
	for _, returnTo := range []string{"", "https://evil.example/x", "//evil.example/x"} {
		if loc := post(returnTo).Header().Get("Location"); loc != "/schedules" {
			t.Errorf("return_to %q: Location = %q, want /schedules", returnTo, loc)
		}
	}
}

// TestBoardAgentHealthActionSkipsFinishedWork pins that the row never offers to
// re-dispatch work that finished: only a failed or cancelled run is a stopped
// run. A completed item bound to a failing agent is evidence, not a recovery
// target.
func TestBoardAgentHealthActionSkipsFinishedWork(t *testing.T) {
	for _, status := range []string{"completed", "skipped"} {
		subject := "obj-1"
		agents := []ScheduledAgent{{ID: "a1", Name: "worker", TriggerType: "reaction", Enabled: true, ConsecutiveFailures: 1}}
		runs := map[string][]ScheduledAgentRun{
			"a1": {{ID: "r1", AgentID: "a1", Status: "failed", StartedAt: "2026-12-01T11:00:00Z", SubjectObjectID: &subject}},
		}
		items := workItemsByID([]WorkItem{{CanonicalID: subject, Name: "Done thing", Status: status, LatestRunStatus: status}})
		rows := boardAgentHealthRows(agents, runs, items)
		if len(rows) != 1 || rows[0].Action != "" {
			t.Errorf("%s item: Action = %q, want none", status, rows[0].Action)
		}
	}
}

package main

import (
	"strings"
	"testing"
)

// TestWorkRunStatusLabel pins the humanisation of the run wire vocabulary. The
// canonical values are machine-shaped and must never be printed verbatim.
func TestWorkRunStatusLabel(t *testing.T) {
	cases := map[string]string{
		"input-required": "needs input",
		"input_required": "needs input",
		"paused":         "needs input",
		"submitted":      "queued",
		"queued":         "queued",
		"working":        "running",
		"running":        "running",
		"completed":      "completed",
		"failed":         "failed",
		"cancelled":      "cancelled",
		"skipped":        "skipped",
		"":               "unknown",
		"awaiting-qa":    "Awaiting qa",
	}
	for in, want := range cases {
		if got := workRunStatusLabel(in); got != want {
			t.Errorf("workRunStatusLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBoardRunRows covers the row projection: agent name, human status, steps
// against the limit, duration, outcome and the discovered PR link. The server's
// runs arrive newest first and that order must survive.
func TestBoardRunRows(t *testing.T) {
	runs := []WorkItemRun{
		{
			ID:        "run-2",
			AgentName: "coding",
			Status:    "input-required",
			StartedAt: "2026-11-18T10:00:00Z",
			StepCount: 120,
			MaxSteps:  intPtr(120),
			Summary:   map[string]any{"reason": "step_limit_reached"},
		},
		{
			ID:          "run-1",
			AgentName:   "researcher",
			Status:      "completed",
			StartedAt:   "2026-11-18T09:00:00Z",
			CompletedAt: strPtr("2026-11-18T09:01:24Z"),
			DurationMs:  intPtr(84000),
			StepCount:   12,
			MaxSteps:    intPtr(30),
			Summary: map[string]any{
				"summary": "Opened https://github.com/acme/repo/pull/42.",
			},
		},
	}
	rows := boardRunRows(runs)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	first := rows[0]
	if first.ID != "run-2" || first.AgentName != "coding" || first.StatusLabel != "needs input" {
		t.Errorf("first row = %+v", first)
	}
	if first.Steps != "120/120 steps" {
		t.Errorf("first row steps = %q", first.Steps)
	}
	if first.Outcome != "Step limit reached" || first.OutcomeTone != "warning" {
		t.Errorf("first row outcome = %q/%q", first.Outcome, first.OutcomeTone)
	}
	// A run that used its whole budget says the budget was fixed at dispatch, so
	// "120/120" beside an agent configured for 200 does not read as stale config
	// (#1719).
	if !strings.Contains(first.BudgetNote, "120 steps was fixed when this run was queued") {
		t.Errorf("first row budget note = %q", first.BudgetNote)
	}
	second := rows[1]
	if second.Steps != "12/30 steps" || second.Duration != "1m" {
		t.Errorf("second row steps/duration = %q/%q", second.Steps, second.Duration)
	}
	if second.BudgetNote != "" {
		t.Errorf("a run under its budget carries no note, got %q", second.BudgetNote)
	}
	// A step budget can also be reported on a run that finished with room left,
	// and on a run with no recorded limit at all: neither gets a note.
	if got := boardRunBudgetNote(WorkItemRun{StepCount: 66, MaxSteps: intPtr(120)}); got != "" {
		t.Errorf("unused budget note = %q", got)
	}
	if got := boardRunBudgetNote(WorkItemRun{StepCount: 7}); got != "" {
		t.Errorf("no-limit note = %q", got)
	}
	if second.PRURL != "https://github.com/acme/repo/pull/42" {
		t.Errorf("second row PR = %q", second.PRURL)
	}

	// A run with no recorded limit still shows its step count; an unfinished run
	// has no duration.
	noLimit := boardRunRows([]WorkItemRun{{ID: "r", Status: "running", StartedAt: "2026-11-18T10:00:00Z", StepCount: 7}})[0]
	if noLimit.Steps != "7 steps" || noLimit.Duration != "" || noLimit.Started == "" {
		t.Errorf("no-limit row = %+v", noLimit)
	}
}

// TestBoardRunPRURL pins the best-effort PR discovery: known summary keys,
// nested pull_request objects, artefacts, and free-text summaries. It must not
// invent a link from an unrelated URL.
func TestBoardRunPRURL(t *testing.T) {
	cases := []struct {
		name string
		run  WorkItemRun
		want string
	}{
		{"plain key", WorkItemRun{Summary: map[string]any{"pr_url": "https://github.com/acme/repo/pull/9"}}, "https://github.com/acme/repo/pull/9"},
		{"nested", WorkItemRun{Summary: map[string]any{"pull_request": map[string]any{"html_url": "https://github.com/acme/repo/pull/10"}}}, "https://github.com/acme/repo/pull/10"},
		{"artifact", WorkItemRun{Summary: map[string]any{"artifacts": []any{"https://github.com/acme/repo/pull/11"}}}, "https://github.com/acme/repo/pull/11"},
		{"text punctuation", WorkItemRun{Summary: map[string]any{"final_response": "PR: https://github.com/acme/repo/pull/12."}}, "https://github.com/acme/repo/pull/12"},
		{"markdown link", WorkItemRun{Summary: map[string]any{"summary": "Opened [the PR](https://github.com/acme/repo/pull/14)."}}, "https://github.com/acme/repo/pull/14"},
		{"error text", WorkItemRun{ErrorMessage: strPtr("see https://github.com/acme/repo/pull/13")}, "https://github.com/acme/repo/pull/13"},
		{"unrelated", WorkItemRun{Summary: map[string]any{"summary": "Read https://example.com/docs"}}, ""},
		{"missing", WorkItemRun{}, ""},
	}
	for _, tc := range cases {
		if got := boardRunPRURL(tc.run); got != tc.want {
			t.Errorf("%s: boardRunPRURL = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestWorkPreviewBoardSlotRendersWorkRuns pins the visibility half of the issue:
// the preview lists one row per run above Activity, naming the agent, humanising
// the status, showing step usage and the outcome, and linking to the run page.
func TestWorkPreviewBoardSlotRendersWorkRuns(t *testing.T) {
	item := &WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "ready", Assignee: "coding"}
	runs := []WorkItemRun{
		{
			ID:        "run-2",
			AgentName: "coding",
			Status:    "input-required",
			StartedAt: "2026-11-18T10:00:00Z",
			StepCount: 120,
			MaxSteps:  intPtr(120),
			Summary:   map[string]any{"reason": "step_limit_reached"},
		},
		{
			ID:          "run-1",
			AgentName:   "researcher",
			Status:      "completed",
			StartedAt:   "2026-11-18T09:00:00Z",
			CompletedAt: strPtr("2026-11-18T09:01:24Z"),
			StepCount:   12,
			MaxSteps:    intPtr(30),
			Summary: map[string]any{
				"summary": "Opened https://github.com/acme/repo/pull/42.",
			},
		},
	}
	body := renderHTML(t, workPreviewBoardSlot(item, defaultBoardStatusMap(), nil, nil, runs, nil, nil))

	for _, want := range []string{
		"Work runs",
		`data-testid="board-run-row"`,
		`data-testid="board-run-attention"`,
		"Run paused at 120/120 steps",
		"Continue",
		`href="/runs/run-2"`,
		`/work/items/w1/cancel`,
		"coding",
		"needs input",
		"120/120 steps",
		"Step limit reached",
		"researcher",
		"completed",
		"12/30 steps",
		"1m",
		`href="https://github.com/acme/repo/pull/42"`,
		`Opened <a href="https://github.com/acme/repo/pull/42"`,
		`href="/runs/run-1"`,
		`data-testid="board-run-link"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("preview work runs missing %q:\n%s", want, body)
		}
	}
	if strings.Count(body, `data-testid="board-run-row"`) != 2 {
		t.Errorf("expected two run rows:\n%s", body)
	}
	if strings.Contains(body, ">input-required<") {
		t.Errorf("raw wire status leaked into the preview:\n%s", body)
	}
	// Work runs must precede Activity, and the newest run its older sibling.
	if wi, ai := strings.Index(body, "Work runs"), strings.Index(body, ">Activity<"); wi < 0 || ai < 0 || wi > ai {
		t.Errorf("Work runs (%d) must render above Activity (%d)", wi, ai)
	}
	if r2, r1 := strings.Index(body, "run-2"), strings.Index(body, "run-1"); r2 < 0 || r1 < 0 || r2 > r1 {
		t.Errorf("runs must render newest first: run-2=%d run-1=%d", r2, r1)
	}
	// The Activity empty state no longer claims nothing happened at all.
	if !strings.Contains(body, `data-testid="board-preview-comment-empty"`) || !strings.Contains(body, "No comments yet") {
		t.Errorf("activity empty state must say comments, not activity:\n%s", body)
	}
}

// TestWorkPreviewRunOutcomeRendersMarkdown is the regression for the captured
// feedback on [data-testid="board-run-outcome"]: a run's outcome is
// agent-authored markdown, so it renders as authored (headings, bold, links)
// instead of printing "## PR" and "**URL:**" literally. The drawer body is
// clamped to ten lines so one summary cannot push the section off the narrow
// pane, and "Full text" opens a modal carrying the complete, unclamped outcome.
func TestWorkPreviewRunOutcomeRendersMarkdown(t *testing.T) {
	outcome := "## PR\n- **URL:** https://github.com/acme/repo/pull/7\n\n<script>alert(1)</script>"
	body := renderHTML(t, workPreviewRuns([]WorkItemRun{{
		ID:        "run-md",
		AgentName: "coding",
		Status:    "completed",
		StartedAt: "2026-11-18T09:00:00Z",
		Summary:   map[string]any{"summary": outcome},
	}}))

	for _, want := range []string{
		`data-testid="board-run-outcome"`,
		"<h2>PR</h2>",
		"<strong>URL:</strong>",
		`data-testid="board-run-outcome-expand"`,
		`data-dialog-open="board-run-outcome-modal-run-md"`,
		`id="board-run-outcome-modal-run-md"`,
		`data-testid="board-run-outcome-full"`,
		"Run outcome",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("run outcome missing %q:\n%s", want, body)
		}
	}
	for _, not := range []string{"## PR", "**URL:**", "<script"} {
		if strings.Contains(body, not) {
			t.Errorf("run outcome still contains %q:\n%s", not, body)
		}
	}
	// The clamp belongs to the drawer body only: the modal exists to show the
	// whole outcome, so clamping it too would defeat the control.
	if got := strings.Count(body, "line-clamp-10"); got != 1 {
		t.Errorf("line-clamp-10 appears %d times, want only the drawer body:\n%s", got, body)
	}
	// Both the clamped body and the modal carry the rendered markdown.
	if got := strings.Count(body, "<h2>PR</h2>"); got != 2 {
		t.Errorf("rendered markdown appears %d times, want drawer + modal:\n%s", got, body)
	}
}

// TestWorkPreviewRunBudgetNote pins the rendered note: a run that used its whole
// step budget says the budget was fixed at dispatch, so "120/120 steps" beside an
// agent configured for 200 cannot read as stale configuration (#1719). A run that
// finished with room left carries no note.
func TestWorkPreviewRunBudgetNote(t *testing.T) {
	body := renderHTML(t, workPreviewRuns([]WorkItemRun{
		{ID: "capped", AgentName: "coding", Status: "cancelled", StartedAt: "2026-11-29T09:00:00Z", StepCount: 120, MaxSteps: intPtr(120)},
		{ID: "room", AgentName: "coding", Status: "completed", StartedAt: "2026-11-29T08:00:00Z", StepCount: 66, MaxSteps: intPtr(120)},
	}))

	if !strings.Contains(body, "Budget of 120 steps was fixed when this run was queued") {
		t.Errorf("capped run must explain its budget:\n%s", body)
	}
	if got := strings.Count(body, `data-testid="board-run-budget-note"`); got != 1 {
		t.Errorf("budget note rendered %d times, want only for the capped run:\n%s", got, body)
	}
}

// TestWorkPreviewRunOutcomeKeepsToneClass pins that rendering the outcome as
// markdown does not drop its severity: a failure still reads in the error
// colour and a parked run in the warning colour.
func TestWorkPreviewRunOutcomeKeepsToneClass(t *testing.T) {
	cases := []struct {
		tone  string
		class string
	}{
		{"error", "text-error"},
		{"warning", "text-warning"},
		{"", "text-muted"},
	}
	for _, c := range cases {
		body := renderHTML(t, workPreviewRunOutcome(boardRunRow{ID: "run-1", Outcome: "outcome", OutcomeTone: c.tone}))
		if !strings.Contains(body, "memory-md line-clamp-10 text-xs break-words "+c.class) {
			t.Errorf("tone %q: outcome body missing %q:\n%s", c.tone, c.class, body)
		}
	}
}

// TestWorkPreviewBoardSlotRunsEmptyState pins the explicit empty state: a
// never-run object states it, rather than leaving the section looking missing.
func TestWorkPreviewBoardSlotRunsEmptyState(t *testing.T) {
	body := renderHTML(t, workPreviewBoardSlot(
		&WorkItem{CanonicalID: "w1", Type: "Task", Status: "ready"},
		defaultBoardStatusMap(), nil, nil, nil, nil, nil,
	))
	if !strings.Contains(body, `data-testid="board-run-empty"`) || !strings.Contains(body, "No runs yet") {
		t.Errorf("missing runs empty state:\n%s", body)
	}
	if strings.Contains(body, `data-testid="board-run-attention"`) {
		t.Errorf("an object with no runs must not render an attention strip:\n%s", body)
	}
}

// TestWorkPreviewRunAttentionOnlyForLatestPausedRun pins that the strip is
// derived from the latest run and that an older paused run does not resurrect
// the alarm once a newer run has run.
func TestWorkPreviewRunAttentionOnlyForLatestPausedRun(t *testing.T) {
	olderPaused := WorkItemRun{ID: "run-old", AgentName: "coding", Status: "input-required", StartedAt: "2026-11-18T08:00:00Z"}
	newerDone := WorkItemRun{ID: "run-new", AgentName: "coding", Status: "completed", StartedAt: "2026-11-18T09:00:00Z", CompletedAt: strPtr("2026-11-18T09:01:00Z"), Summary: map[string]any{"summary": "done"}}
	if got := boardRunAttention([]WorkItemRun{newerDone, olderPaused}); got != nil {
		t.Errorf("newest run is completed, attention must be nil, got %+v", got)
	}
	if got := boardRunAttention([]WorkItemRun{olderPaused, newerDone}); got == nil || got.ID != "run-old" {
		t.Errorf("newest run is paused, attention = %+v", got)
	}
	if got := boardRunAttention(nil); got != nil {
		t.Errorf("no runs must produce no attention, got %+v", got)
	}
}

// TestWorkPreviewRunAttentionForQuestion pins the other park reason: a run
// paused for input says so instead of citing a step limit it never hit.
func TestWorkPreviewRunAttentionForQuestion(t *testing.T) {
	run := WorkItemRun{
		ID: "run-q", AgentName: "coding", Status: "input-required", StartedAt: "2026-11-18T10:00:00Z",
		StepCount: 3, MaxSteps: intPtr(30),
		Summary: map[string]any{"reason": "awaiting_user_input"},
	}
	row := boardRunRows([]WorkItemRun{run})[0]
	if got := boardRunAttentionTitle(run, row); !strings.Contains(got, "waiting for your response") {
		t.Errorf("attention title = %q", got)
	}
}

// TestWorkCardSurfacesPausedRun pins the card-level honesty: a paused run is
// visible even though IsWorking is false, the chip says "paused" rather than the
// wire value, and the card carries the latest run identity and count.
func TestWorkCardSurfacesPausedRun(t *testing.T) {
	html := renderHTML(t, workCard(WorkItem{
		CanonicalID:     "w1",
		Type:            "Task",
		Key:             "ship-1",
		Status:          "ready",
		Assignee:        "coding",
		LatestRunID:     "run-9",
		LatestRunStatus: "input-required",
		RunCount:        3,
	}, workData{}))
	for _, want := range []string{
		`data-latest-run-id="run-9"`,
		`data-run-count="3"`,
		">paused<",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("work card missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "input-required") {
		t.Errorf("card leaked the raw wire status:\n%s", html)
	}
}

// TestBoardRunOutcomeIgnoresStaleErrorOnCompleted pins the status gate: a
// terminal success with a stale error message must show its summary, not a
// failure line.
func TestBoardRunOutcomeIgnoresStaleErrorOnCompleted(t *testing.T) {
	outcome, tone := boardRunOutcome(WorkItemRun{
		Status:       "completed",
		ErrorMessage: strPtr("stale failure"),
		Summary:      map[string]any{"summary": "opened the PR"},
	})
	if outcome != "opened the PR" || tone != "" {
		t.Errorf("boardRunOutcome = %q/%q, want the completed summary", outcome, tone)
	}
}

// TestBoardRunOutcomeNamesCancellationReason pins issue #1266 on the read side:
// a cancelled run's recorded summary.reason must say why, instead of the board
// guessing "cancelled by a person" for every stop.
func TestBoardRunOutcomeNamesCancellationReason(t *testing.T) {
	cases := []struct {
		reason string
		want   string
		tone   string
	}{
		{"step-budget", "Stopped at its step budget", "warning"},
		{"operator", "Cancelled by an operator", "warning"},
		{"worker-lost", "Cancelled — the worker was lost", "error"},
		{"superseded", "Superseded by a newer run", "warning"},
	}
	for _, tc := range cases {
		outcome, tone := boardRunOutcome(WorkItemRun{
			Status:  "cancelled",
			Summary: map[string]any{"reason": tc.reason},
		})
		if outcome != tc.want || tone != tc.tone {
			t.Errorf("reason %q: boardRunOutcome = %q/%q, want %q/%q", tc.reason, outcome, tone, tc.want, tc.tone)
		}
	}
}

// TestWorkAttentionTextNamesWorkerLostAndSuperseded pins the board's wording for
// the two new cancel outcome classes, so they never fall through as a raw
// snake_case identifier.
func TestWorkAttentionTextNamesWorkerLostAndSuperseded(t *testing.T) {
	cases := map[string]string{
		"worker_lost": "the worker running it disappeared",
		"superseded":  "replaced by a newer run",
	}
	for class, want := range cases {
		if got := workAttentionText(class); got != want {
			t.Errorf("workAttentionText(%q) = %q, want %q", class, got, want)
		}
	}
	if got := workFailureClassLabel("worker_lost"); got != "worker lost" {
		t.Errorf("workFailureClassLabel(worker_lost) = %q", got)
	}
}

// TestWorkWaitLabel pins the compact wait format a queued card shows. The board
// prints it next to the run state, so it must stay short and must not round a
// long wait down to something that reads as recent.
func TestWorkWaitLabel(t *testing.T) {
	cases := map[int]string{
		-1:            "",
		0:             "0s",
		45:            "45s",
		60:            "1m",
		49 * 60:       "49m",
		3599:          "59m",
		3600:          "1h",
		2*3600 + 5*60: "2h 5m",
	}
	for in, want := range cases {
		if got := workWaitLabel(in); got != want {
			t.Errorf("workWaitLabel(%d) = %q, want %q", in, got, want)
		}
	}
}

// TestWorkCardRunLabel pins the observation that separates a healthy backlog
// from a stuck item: a live run's chip carries how long it has been live. A bare
// "queued" is what made the two indistinguishable on the board.
func TestWorkCardRunLabel(t *testing.T) {
	cases := []struct {
		name string
		item WorkItem
		want string
	}{
		{
			name: "queued run shows its wait",
			item: WorkItem{LatestRunStatus: "submitted", LatestRunQueued: true, LatestRunAgeSeconds: 49 * 60},
			want: "queued · 49m",
		},
		{
			name: "executing run shows its runtime",
			item: WorkItem{LatestRunStatus: "working", LatestRunAgeSeconds: 12 * 60},
			want: "running · 12m",
		},
		{
			// A claimed job means the worker has it, even while the run row
			// still reads submitted.
			name: "claimed job reads as running",
			item: WorkItem{LatestRunStatus: "submitted", LatestRunQueued: false, LatestRunAgeSeconds: 12 * 60},
			want: "running · 12m",
		},
		{
			name: "terminal run shows no age",
			item: WorkItem{LatestRunStatus: "completed", LatestRunAgeSeconds: 3600},
			want: "completed",
		},
		{
			name: "paused run shows no age",
			item: WorkItem{LatestRunStatus: "input-required", LatestRunAgeSeconds: 600},
			want: "paused",
		},
		{
			name: "no run",
			item: WorkItem{},
			want: "unknown",
		},
	}
	for _, c := range cases {
		if got := workCardRunLabel(c.item); got != c.want {
			t.Errorf("%s: workCardRunLabel() = %q, want %q", c.name, got, c.want)
		}
	}
}

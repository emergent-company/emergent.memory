package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestBuildWorkMatrixBuckets(t *testing.T) {
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"draft", "review", "done"}},
	}}
	items := []WorkItem{
		{Type: "Task", CanonicalID: "t1", Status: "draft", IsWorking: true, LatestRunStatus: "working"},
		{Type: "Task", CanonicalID: "t2", Status: "draft", IsWorking: true, LatestRunStatus: runStatusSubmitted},
		{Type: "Task", CanonicalID: "t3", Status: "draft", IsWorking: true, LatestRunStatus: runStatusSubmitted, NextRunAt: "2026-01-01T00:00:00Z"},
		{Type: "Task", CanonicalID: "t4", Status: "draft", Blocked: true, BlockReason: "missing"},
		{Type: "Task", CanonicalID: "t5", Status: "review", NeedsReview: true},
		{Type: "Task", CanonicalID: "t6", Status: "done"},
		{Type: "Task", CanonicalID: "t7", Status: "suggested"},
		{Type: "Other", CanonicalID: "o1", Status: "draft"},
	}
	m := buildWorkMatrix("Task", items, compiled, defaultBoardStatusMap().Cancelled)
	if m.Total != 7 {
		t.Fatalf("total = %d, want 7 (other type excluded)", m.Total)
	}
	if len(m.Columns) != 4 || m.Columns[0].Status != "" || m.Columns[0].Label != "No status" || m.Columns[0].Count != 1 {
		t.Fatalf("columns = %#v", m.Columns)
	}
	if m.Columns[1].Status != "draft" || m.Columns[1].Count != 4 {
		t.Fatalf("draft column = %#v", m.Columns[1])
	}
	if got := m.Columns[1].Items; len(got) != 4 || got[0].CanonicalID != "t1" || got[3].CanonicalID != "t4" {
		t.Fatalf("draft column items = %#v", got)
	}
	// Every item appears exactly once, in its status column.
	if got := workColumnItems(m, "draft"); len(got) != 4 {
		t.Fatalf("draft column = %d items, want 4", len(got))
	}
	if got := workColumnItems(m, ""); len(got) != 1 || got[0].Status != "suggested" {
		t.Fatalf("no-status column = %#v", got)
	}
}

// TestBucketFor pins the six execution buckets the filter is built from.
func TestBucketFor(t *testing.T) {
	cases := []struct {
		name string
		item WorkItem
		want string
	}{
		{"blocked", WorkItem{Blocked: true}, "blocked"},
		{"retrying", WorkItem{IsWorking: true, LatestRunStatus: runStatusSubmitted, NextRunAt: "2026-01-01T00:00:00Z"}, "retrying"},
		{"queued", WorkItem{IsWorking: true, LatestRunStatus: runStatusSubmitted}, "queued"},
		{"working", WorkItem{IsWorking: true, LatestRunStatus: "working"}, "working"},
		{"needs review", WorkItem{NeedsReview: true}, "review"},
		{"idle", WorkItem{}, "idle"},
	}
	for _, tc := range cases {
		if got := bucketFor(tc.item); got != tc.want {
			t.Errorf("%s: bucketFor = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestRulesForDefinition(t *testing.T) {
	def := &AgentDefinition{
		ID: "a1", Name: "worker",
		WorkConfig: &AgentWorkConfig{ObjectRules: []AgentObjectRule{{ObjectType: "Task"}}},
	}
	rows := rulesForDefinition(def)
	if len(rows) != 1 || rows[0].AgentName != "worker" || rows[0].ObjectType != "Task" {
		t.Fatalf("rows = %#v", rows)
	}
}

func TestWorkRuleEditHref(t *testing.T) {
	got := workRuleEditHref(workRuleRow{AgentID: "a 1", ObjectType: "Task/One"})
	want := "/work/settings/rules/edit?agent=a+1&type=Task%2FOne"
	if got != want {
		t.Fatalf("href = %q, want %q", got, want)
	}
}

func TestWorkRulePageRenders(t *testing.T) {
	html := renderHTML(t, WorkRulePage(workRuleFormData{
		Mode:            "new",
		Agents:          []AgentDefinitionSummary{{ID: "a1", Name: "worker"}},
		ObjectTypes:     []CompiledType{{Name: "Task"}},
		SelectedAgentID: "",
		SelectedType:    "",
		Rule:            AgentObjectRule{CanCreate: boolPtr(true), CanUpdate: boolPtr(true), CanDelete: boolPtr(true)},
	}))
	for _, want := range []string{"New rule", "Create rule", "worker", "Task", `name="mode"`, `name="ruleTriggers"`, "Cancel"} {
		if !strings.Contains(html, want) {
			t.Errorf("new rule page missing %q", want)
		}
	}
}

func TestWorkPageHasNoInPageTabs(t *testing.T) {
	html := renderHTML(t, WorkPage(workData{Section: workSettingsSection}))
	for _, unwanted := range []string{`>Board</a>`, `>Settings</a>`} {
		if strings.Contains(html, unwanted) {
			t.Errorf("Work page still renders in-page tab link %q", unwanted)
		}
	}
}

func TestResolveBoardType(t *testing.T) {
	board := []CompiledType{{Name: "Bug"}, {Name: "Task"}}
	if got := resolveBoardType(board, "Task"); got != "Task" {
		t.Fatalf("explicit type = %q, want Task", got)
	}
	if got := resolveBoardType(board, " Nope "); got != "Bug" {
		t.Fatalf("unknown type = %q, want the first type Bug", got)
	}
	if got := resolveBoardType(board, ""); got != "Bug" {
		t.Fatalf("blank type = %q, want the first type Bug", got)
	}
	if got := resolveBoardType(nil, "Task"); got != "" {
		t.Fatalf("no board types = %q, want empty", got)
	}
}

func TestWorkBoardReturnPath(t *testing.T) {
	if got := workBoardReturnPath(nil); got != "/work/board" {
		t.Fatalf("default path = %q", got)
	}
	if got := workBoardReturnPath([]string{"Task", "Bug"}); got != "/work/board?type=Task" {
		t.Fatalf("type path = %q, want /work/board?type=Task", got)
	}
}

// TestWorkBoardTabsRenderTypePillsWithIcons pins the strip's shape (#2000): one
// pill per type, carrying the type's own icon and label. The item counter is gone
// — the board fetches a capped window per type, so the number stopped at the cap
// instead of naming the workload.
func TestWorkBoardTabsRenderTypePillsWithIcons(t *testing.T) {
	data := workData{
		BoardTypes: []CompiledType{
			{Name: "Task", Label: "Task", UI: json.RawMessage(`{"icon":"lucide--file-text","color":"#4F46E5"}`)},
			{Name: "Bug"},
		},
		SelectedType: "Task",
		TypeCounts:   map[string]int{"Task": 200, "Bug": 1},
	}
	html := renderHTML(t, workBoardTabs(data))
	for _, want := range []string{
		`role="tablist"`,
		`data-testid="work-type-tab-Task"`,
		`data-testid="work-type-tab-Bug"`,
		`aria-selected="true"`,
		`aria-selected="false"`,
		`lucide--file-text`, // the type's declared icon rides in its pill
		`rounded-full`,      // the pill outline
		`href="/work/board?type=Bug"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("tabs missing %q:\n%s", want, html)
		}
	}
	for _, unwanted := range []string{"Task · 200", "Bug · 1", "· 200"} {
		if strings.Contains(html, unwanted) {
			t.Errorf("tab strip still prints an item count %q:\n%s", unwanted, html)
		}
	}
}

func TestWorkStatusClasses(t *testing.T) {
	if workStatusAccentClass("done") != "border-l-success" {
		t.Fatal("done accent")
	}
	if workStatusDotClass("review") != "bg-warning" {
		t.Fatal("review dot")
	}
	if workStatusAccentClass("custom") != "border-l-base-content/20" {
		t.Fatal("custom accent must be neutral")
	}
}

func TestWorkCardIsInteractive(t *testing.T) {
	html := renderHTML(t, workCard(WorkItem{
		CanonicalID:        "c1",
		Key:                "article-1",
		Type:               "Article",
		Status:             "review",
		Assignee:           "Ada Lovelace",
		IsWorking:          true,
		LatestRunStatus:    "working",
		LatestRunAgentName: "editor-agent",
	}, workData{}))
	for _, want := range []string{
		`data-board-open-preview`,
		`data-board-card`,
		`draggable="true"`,
		`data-board-status="review"`,
		`border-l-warning`,
		"Ada Lovelace",
		"editor-agent",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("work card missing %q", want)
		}
	}
	if strings.Contains(html, `Label: "review"`) || strings.Contains(html, `>review<`) {
		t.Error("card must not render a review badge")
	}
}

// TestWorkCardRendersObjectHeader pins the card's identity block to the shared
// object header: the type tile, the type · ref line, the object's built-in name
// and a prose excerpt — the same five things the objects page card shows. The
// machine key must never stand in for the title.
func TestWorkCardRendersObjectHeader(t *testing.T) {
	const name = "Add rate limiting to the public API"
	data := workData{
		TypeUI: map[string]typeUI{"Task": {Icon: "lucide--file-text", Color: "#ff0000"}},
	}
	html := renderHTML(t, workCard(WorkItem{
		CanonicalID: "9cc039e3-8ea3-42f0-a43d-2dda1a9f7ae9",
		Ref:         "#000000000c1",
		Name:        name,
		Key:         "github:357590e8-6cbf-4d54-9a6f-0a6e0b1c2d3e:emergent-company/emergent.memory#772",
		Type:        "Task",
		Status:      "ready",
		Assignee:    "Ada Lovelace",
		Properties:  map[string]any{"description": "The token bucket is exhausted under burst traffic."},
	}, data))
	for _, want := range []string{
		name,
		"#000000000c1",
		"Task",
		"lucide--file-text", // the type's declared icon
		"#ff0000",           // and its declared colour
		"The token bucket",  // the prose excerpt from properties
		"Ada Lovelace",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("work card missing %q", want)
		}
	}
	if strings.Contains(html, "github:357590e8") {
		t.Error("card must not render the machine key when the object has a name")
	}
}

// TestWorkItemLabelFallsBack pins the label chain every object surface shares:
// name, then a human key, then type + short id, and never a machine key.
func TestWorkItemLabelFallsBack(t *testing.T) {
	cases := []struct {
		name string
		item WorkItem
		want string
	}{
		{"name wins", WorkItem{Name: "Ship it", Key: "task-1", Type: "Task"}, "Ship it"},
		{"human key", WorkItem{Key: "fix-login", Type: "Task", CanonicalID: "abc"}, "fix-login"},
		{"machine key skipped", WorkItem{Key: "task-0123456789ab", Type: "Task", CanonicalID: "0123456789abcdef"}, "Task 0123456789"},
		{"type and short id", WorkItem{Type: "Task", CanonicalID: "0123456789abcdef"}, "Task 0123456789"},
	}
	for _, tc := range cases {
		if got := workItemLabel(tc.item); got != tc.want {
			t.Errorf("%s: label = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestResolveWorkExecFilter(t *testing.T) {
	// Default: every bucket is selected.
	all := resolveWorkExecFilter(nil, false)
	if len(all) != len(workExecBuckets) {
		t.Fatalf("default filter = %#v, want all six buckets", all)
	}
	// Explicit subset: validated and returned in canonical order.
	got := resolveWorkExecFilter([]string{"idle", "working", "idle", "Nope"}, true)
	if len(got) != 2 || got[0] != "working" || got[1] != "idle" {
		t.Fatalf("explicit filter = %#v, want [working idle]", got)
	}
	// Explicit nothing selects nothing.
	if got := resolveWorkExecFilter(nil, true); len(got) != 0 {
		t.Fatalf("empty explicit filter = %#v, want none", got)
	}
}

// TestWorkItemsForExec pins that the filter runs before the matrix: only the
// selected buckets' items survive.
func TestWorkItemsForExec(t *testing.T) {
	items := []WorkItem{
		{CanonicalID: "w1", IsWorking: true, LatestRunStatus: "working"},
		{CanonicalID: "q1", IsWorking: true, LatestRunStatus: runStatusSubmitted},
		{CanonicalID: "b1", Blocked: true},
		{CanonicalID: "i1"},
	}
	got := workItemsForExec(items, []string{"working", "idle"})
	if len(got) != 2 || got[0].CanonicalID != "w1" || got[1].CanonicalID != "i1" {
		t.Fatalf("filtered items = %#v, want working + idle", got)
	}
	if got := workItemsForExec(items, workExecBuckets); len(got) != len(items) {
		t.Fatalf("all buckets dropped items: %#v", got)
	}
}

func TestBuildWorkMatrixNoStatusHiddenWhenUnused(t *testing.T) {
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "done"}},
	}}
	m := buildWorkMatrix("Task", []WorkItem{{Type: "Task", CanonicalID: "t1", Status: "ready"}}, compiled, defaultBoardStatusMap().Cancelled)
	for _, c := range m.Columns {
		if c.Status == "" {
			t.Fatalf("empty No status column rendered without no-status items: %#v", m.Columns)
		}
	}
}

// TestBuildWorkMatrixCancelledLaneShowsEvenWhenUndeclared pins issue #1816: a
// type whose declared vocabulary predates the cancelled status must still render
// a cancelled item in its own lane instead of collapsing it into "No status".
// The lane is added only when the type is not already unconstrained and an item
// actually needs it, so an empty board does not grow a permanent empty column.
func TestBuildWorkMatrixCancelledLaneShowsEvenWhenUndeclared(t *testing.T) {
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "blocked", "done"}},
	}}

	withItem := buildWorkMatrix("Task", []WorkItem{
		{Type: "Task", CanonicalID: "t1", Status: "ready"},
		{Type: "Task", CanonicalID: "t2", Status: "cancelled"},
	}, compiled, "cancelled")
	if got := workColumnItems(withItem, "cancelled"); len(got) != 1 || got[0].CanonicalID != "t2" {
		t.Fatalf("cancelled column = %#v, columns = %#v", got, withItem.Columns)
	}
	if len(workColumnItems(withItem, "")) != 0 {
		t.Fatalf("a cancelled item must not fall into the No status column: %#v", withItem.Columns)
	}

	withoutItem := buildWorkMatrix("Task", []WorkItem{{Type: "Task", CanonicalID: "t1", Status: "ready"}}, compiled, "cancelled")
	for _, c := range withoutItem.Columns {
		if c.Status == "cancelled" {
			t.Fatalf("an unused cancelled lane must not be added: %#v", withoutItem.Columns)
		}
	}
}

// TestBuildWorkMatrixDefaultLanesHaveNoInProgress pins the retired lane. A
// worker's claim is an assertion, not a status write, so nothing ever sets
// in_progress; the lane only ever held items a human dragged there before the
// reaper moved them back. Liveness is the card's glowing run dot instead, so a
// type that declares no statuses must not be offered the lane at all.
func TestBuildWorkMatrixDefaultLanesHaveNoInProgress(t *testing.T) {
	m := buildWorkMatrix("Task", nil, &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Task", BoardEnabled: true},
	}}, defaultBoardStatusMap().Cancelled)
	seen := map[string]bool{}
	for _, c := range m.Columns {
		seen[c.Status] = true
		if c.Status == "in_progress" {
			t.Fatal("the default lane order must not include in_progress")
		}
	}
	for _, want := range []string{"ready", "review", "revision", "blocked", "cancelled", "done"} {
		if !seen[want] {
			t.Errorf("default lane order is missing %q", want)
		}
	}
}

// TestWorkCardFooterRunBadge pins issue #2003's card feedback: the execution and
// assignee chips sit in a rule-separated footer, the run state is an outline
// badge whose own dot glows while a run is live (no separate spinner), and run
// status the short label cannot carry rides on the badge as a tooltip.
func TestWorkCardFooterRunBadge(t *testing.T) {
	busy := renderHTML(t, workCard(WorkItem{
		CanonicalID:        "card-1",
		Type:               "GitHubIssue",
		Status:             "ready",
		IsWorking:          true,
		LatestRunStatus:    "working",
		LatestRunAgentName: "coding",
	}, workData{}))
	for _, want := range []string{
		`data-testid="work-card-footer-card-1"`,
		`data-testid="work-card-busy-card-1"`,
		"border-t",
		"badge-outline",
		"work-run-badge",
		`title="coding is working on this now"`,
		"coding",
	} {
		if !strings.Contains(busy, want) {
			t.Errorf("working card missing %q:\n%s", want, busy)
		}
	}
	if strings.Contains(busy, "lucide--loader-circle") || strings.Contains(busy, "animate-spin") {
		t.Errorf("a live run's dot replaces the spinner; the card must not render one:\n%s", busy)
	}

	// A paused run is live, so its chip shows, but it is not executing: no glow,
	// and the reason for the pause is the tooltip.
	paused := renderHTML(t, workCard(WorkItem{
		CanonicalID:     "card-2",
		Type:            "GitHubIssue",
		Status:          "ready",
		LatestRunStatus: "input-required",
	}, workData{}))
	if !strings.Contains(paused, `title="Run paused — waiting for your response"`) {
		t.Errorf("paused card missing its tooltip:\n%s", paused)
	}
	if strings.Contains(paused, "work-run-badge") {
		t.Errorf("a paused run is not executing; its dot must not glow:\n%s", paused)
	}

	// A scheduled retry is additional status: it belongs in the tooltip, not in
	// a second badge repeating the run state.
	retry := renderHTML(t, workCard(WorkItem{
		CanonicalID:     "card-3",
		Type:            "GitHubIssue",
		Status:          "ready",
		LatestRunStatus: "submitted",
		LatestRunQueued: true,
		NextRunAt:       "2026-12-05T17:00:00Z",
	}, workData{}))
	if !strings.Contains(retry, `title="Retry scheduled — a new run starts automatically"`) {
		t.Errorf("retry card missing its tooltip:\n%s", retry)
	}
	if strings.Contains(retry, ">retry scheduled<") {
		t.Errorf("the retry note belongs in the tooltip, not a second badge:\n%s", retry)
	}

	idle := renderHTML(t, workCard(WorkItem{
		CanonicalID: "card-4",
		Type:        "GitHubIssue",
		Status:      "ready",
	}, workData{}))
	for _, unwanted := range []string{"work-card-run-", "work-run-badge", "badge-outline"} {
		if strings.Contains(idle, unwanted) {
			t.Errorf("an idle card must not carry a run badge (%q):\n%s", unwanted, idle)
		}
	}
}

// TestWorkCardShowsOneAssignee pins issue #1990's feedback: a running agent is
// the card's effective assignee, so the empty "Unassigned" chip must not appear
// beside the agent chip in the same row.
func TestWorkCardShowsOneAssignee(t *testing.T) {
	busy := renderHTML(t, workCard(WorkItem{
		CanonicalID:        "card-1",
		Type:               "GitHubIssue",
		Status:             "ready",
		IsWorking:          true,
		LatestRunStatus:    "working",
		LatestRunAgentName: "coding",
	}, workData{}))
	if !strings.Contains(busy, "coding") {
		t.Error("working card must name the agent that owns it")
	}
	if strings.Contains(busy, "Unassigned") {
		t.Errorf("working card must not render the empty assignee chip beside the agent:\n%s", busy)
	}

	idle := renderHTML(t, workCard(WorkItem{
		CanonicalID: "card-2",
		Type:        "GitHubIssue",
		Status:      "ready",
	}, workData{}))
	if !strings.Contains(idle, "Unassigned") {
		t.Error("an idle card with no assignee must still render the empty assignee chip")
	}

	assigned := renderHTML(t, workCard(WorkItem{
		CanonicalID: "card-3",
		Type:        "GitHubIssue",
		Status:      "ready",
		Assignee:    "Ada Lovelace",
	}, workData{}))
	if strings.Contains(assigned, "Unassigned") {
		t.Error("an assigned card must not render the empty assignee chip")
	}
}

// TestWorkBoardLimit pins the fetch-window arithmetic behind scrolling (#2004):
// the board starts at one page, grows by whole pages, and never asks for more than
// the work-items API accepts. A value that is not a page multiple is rounded up,
// so a load-more always advances instead of re-reading the same rows.
func TestWorkBoardLimit(t *testing.T) {
	tests := []struct {
		in   string
		want int
	}{
		{"", boardItemLimit},
		{"abc", boardItemLimit},
		{"0", boardItemLimit},
		{"-400", boardItemLimit},
		{"200", boardItemLimit},
		{"201", 400},
		{"250", 400},
		{"400", 400},
		{"401", 600},
		{"999", boardItemMaxLimit},
		{"1000", boardItemMaxLimit},
		{"99999", boardItemMaxLimit},
	}
	for _, tt := range tests {
		if got := workBoardLimit(tt.in); got != tt.want {
			t.Errorf("workBoardLimit(%q) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

// TestWorkBoardLoadMore pins when the board offers the next window and what the
// request asks for. Only the selected type's own count matters — another type
// filling its window does not mean the drawn lanes are incomplete — and a count
// that merely reaches the API cap offers nothing, because the API will not return
// more. The URL carries the board's view state, so a load-more keeps the filter
// the reader chose.
func TestWorkBoardLoadMore(t *testing.T) {
	if workBoardHasMore(workData{}) {
		t.Error("a board with no selected type must not offer a load")
	}
	if workBoardHasMore(workData{SelectedType: "Task", ItemLimit: boardItemLimit, TypeCounts: map[string]int{"Task": boardItemLimit - 1}}) {
		t.Error("a type below the fetch window has nothing older to load")
	}
	if workBoardHasMore(workData{SelectedType: "Task", ItemLimit: boardItemLimit, TypeCounts: map[string]int{"Task": 1, "Other": boardItemLimit}}) {
		t.Error("another type's full window must not offer more of the selected type")
	}
	if workBoardHasMore(workData{SelectedType: "Task", ItemLimit: boardItemMaxLimit, TypeCounts: map[string]int{"Task": boardItemMaxLimit}}) {
		t.Error("a window at the API cap cannot grow, so no load is offered")
	}

	full := workData{
		SelectedType: "Task",
		ItemLimit:    boardItemLimit,
		TypeCounts:   map[string]int{"Task": boardItemLimit},
		Query:        url.Values{"type": {"Task"}},
	}
	if !workBoardHasMore(full) {
		t.Fatal("a type that filled the window must offer the next one")
	}
	if got, want := workBoardMoreURL(full), "/work/board/more?limit=400&type=Task"; got != want {
		t.Errorf("workBoardMoreURL = %q, want %q", got, want)
	}

	filtered := full
	filtered.ItemLimit = 400
	filtered.TypeCounts = map[string]int{"Task": 400}
	filtered.Query = url.Values{"type": {"Task"}, "execFilter": {"1"}, "exec": {"idle"}}
	if got, want := workBoardMoreURL(filtered), "/work/board/more?exec=idle&execFilter=1&limit=600&type=Task"; got != want {
		t.Errorf("filtered workBoardMoreURL = %q, want %q", got, want)
	}
}

// TestWorkCardAttentionStrip pins issue #1416's board-case: a completed run
// that produced nothing must no longer read as success. The strip is driven by
// the existing latest-run failure class and disappears once a run is live.
func TestWorkCardAttentionStrip(t *testing.T) {
	finished := WorkItem{
		CanonicalID:           "c1",
		Type:                  "Task",
		Status:                "in_progress",
		LatestRunStatus:       "completed",
		LatestRunFailureClass: "no_artifact",
	}
	html := renderHTML(t, workCard(finished, workData{}))
	for _, want := range []string{"work-card-attention-c1", "no artifact", "finished without producing a change"} {
		if !strings.Contains(html, want) {
			t.Errorf("completed-with-nothing card missing %q:\n%s", want, html)
		}
	}

	live := finished
	live.IsWorking = true
	live.LatestRunStatus = "working"
	if html := renderHTML(t, workCard(live, workData{})); strings.Contains(html, "work-card-attention-c1") {
		t.Errorf("a live run must not render the attention strip:\n%s", html)
	}

	blocked := finished
	blocked.Blocked = true
	if html := renderHTML(t, workCard(blocked, workData{})); strings.Contains(html, "work-card-attention-c1") {
		t.Errorf("a blocked item keeps its block panel, not the attention strip:\n%s", html)
	}
}

// TestUIWorkAgentDefaultsRoute exercises the Agent defaults save end-to-end
// (#1574): the form posts to /work/settings/agents/:id and its body carries no
// agentId, so the handler must take the agent from the route and persist the
// guardrails and the graph type scope. A render-only test missed this bug; this
// one posts the fields the template actually renders.
func TestUIWorkAgentDefaultsRoute(t *testing.T) {
	f := &fakeMemory{
		defs: map[string]*AgentDefinition{"a1": {
			ID: "a1", Name: "diane",
			WorkConfig: &AgentWorkConfig{ObjectRules: []AgentObjectRule{{ObjectType: "Task"}}},
		}},
		agents: []AgentDefinitionSummary{{ID: "a1", Name: "diane"}},
	}
	s := &Server{memory: f}
	e := echo.New()
	e.POST("/work/settings/agents/:id", s.uiWorkAgentDefaults)

	// The rendered form's fields, with no agentId: the id travels in the action.
	form := url.Values{
		"workRequiresReview":      {"false"},
		"failureLimit":            {"5"},
		"revisionLimit":           {"7"},
		"maxAttempts":             {"4"},
		"workRequireArtifacts":    {"false"},
		"requiredDeliverableType": {"kb.documents"},
		"objectType":              {"", "Task"},
		"relationshipType":        {""},
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/work/settings/agents/a1", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d (%s), want 303", rec.Code, rec.Header().Get("Location"))
	}
	if loc := rec.Header().Get("Location"); loc != "/work/settings?updated=1" {
		t.Fatalf("redirect = %q, want the success redirect, not an error flash", loc)
	}
	if len(f.defFetches) != 1 || f.defFetches[0] != "a1" {
		t.Fatalf("GetAgentDefinition ids = %v, want [a1]", f.defFetches)
	}
	u := f.updatedAgent
	if u == nil {
		t.Fatal("UpdateAgentDefinition not called")
	}
	if u.WorkConfig == nil {
		t.Fatal("WorkConfig must survive the update")
	}
	wc := u.WorkConfig
	if wc.RequiresReview || wc.FailureLimit != 5 || wc.RevisionLimit != 7 || wc.RetryPolicy.MaxAttempts != 4 {
		t.Errorf("guardrails not saved: %+v", wc)
	}
	if len(wc.ObjectRules) != 1 || wc.ObjectRules[0].ObjectType != "Task" {
		t.Errorf("per-type rules must be preserved: %+v", wc.ObjectRules)
	}
	if got, ok := u.Config["objectTypes"].([]string); !ok || len(got) != 1 || got[0] != "Task" {
		t.Errorf("object scope not saved: %#v", u.Config["objectTypes"])
	}
	if _, ok := u.Config["relationshipTypes"]; ok {
		t.Errorf("empty relationship scope must stay cleared: %#v", u.Config["relationshipTypes"])
	}
}

// TestWorkAgentDefaultsFormCarriesAgentID pins the body half of #1574: the form
// submits its agent id as a hidden field, like the per-type rule form does, so a
// save is not solely dependent on the route.
func TestWorkAgentDefaultsFormCarriesAgentID(t *testing.T) {
	a := AgentDefinitionSummary{ID: "a1", Name: "diane"}
	html := renderHTML(t, workAgentDefaultsForm(a, &AgentDefinition{ID: "a1", Name: "diane"}, workData{}))
	for _, want := range []string{
		`action="/work/settings/agents/a1"`,
		`name="agentId"`,
		`value="a1"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("agent defaults form missing %q", want)
		}
	}
}

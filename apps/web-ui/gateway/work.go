package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
)

// Work section keys (global, project-scoped).
const (
	workBoardSection    = "board"
	workSettingsSection = "settings"
	// workInsightsSection is the stats-only peer of the board: the board shows
	// the items, this shows what happened to them (#1811). It lives under the
	// Work group but reads a different endpoint and has its own window state.
	workInsightsSection = "insights"
)

var workSections = []string{workBoardSection, workInsightsSection, workSettingsSection}

// workData is the payload for the global Work Board / Settings pages.
type workData struct {
	Section string
	// FocusedAgentID is the ?agent= the page was opened with. Settings uses it
	// to expand that agent's defaults group, because the two things that link
	// here by agent — the /agents/:id/settings/graph 308 and an
	// objectTypesNeedsMigration notice a reader is trying to act on — land on a
	// collapsed <details> otherwise.
	FocusedAgentID    string
	Agents            []AgentDefinitionSummary
	Definitions       map[string]*AgentDefinition
	ObjectTypes       []CompiledType
	RelationshipTypes []CompiledType
	// TypeUI indexes the compiled types' declared icon/colour by type name, so a
	// card renders the same tile the objects page does.
	TypeUI         map[string]typeUI
	BoardTypes     []CompiledType
	SelectedTypes  []string
	TypeCounts     map[string]int
	Matrices       []workMatrix
	FilterExplicit bool
	// Query is the board's view state (the type filter) as it arrived, reduced to
	// the board's own parameters. Every surface that re-renders the board — the
	// live stream, the deferred partial refresh, a drawer action's response — has
	// to name the same view: the filter control deliberately sits outside the swap
	// region, so a frame that fell back to "all types" would widen the board under
	// a control that still shows the selected subset. The frame republishes it as
	// data-board-query, the stream connects with it, and every board request
	// carries it forward.
	Query      url.Values
	ScopeBase  string
	LaneOpen   map[string]bool
	Items      []WorkItem
	Allowances boardAllowances
	Rules      []workRuleRow
	FlashMsg   string
	FlashErr   error
	LoadErr    error
	// StatusMap is the project's work-path status mapping. The board renders it
	// as `data-board-status-map` on its swap container, which is where the drag
	// handler reads the allowed moves from — without it a custom-mapped project
	// falls back to the built-in statuses.
	StatusMap boardStatusMap
	// Unhealthy is the agent circuit-breaker readout: reaction agents that are
	// disabled or repeatedly failing. Empty means all healthy.
	Unhealthy []ScheduledAgent
	// Queues is the dispatch-queue depth readout. Nil when the read failed, so
	// the board renders the health it does know instead of asserting an empty
	// queue (the same "unknown is not healthy" rule the banner already follows
	// for a failed agent read).
	Queues []AgentQueueStat
	// Insights is the Work → Insights payload: the six metric families over the
	// selected window. The day series is split into InsightsDays (the current
	// feed page) at load time, so paging is server-side and the template holds no
	// page arithmetic or client-side state.
	Insights           *WorkItemStatsResponse
	InsightsWindow     string
	InsightsPage       int
	InsightsTotalPages int
	InsightsTotalDays  int
	InsightsDays       []WorkItemActivityDay
	// InsightsErr is section-local: a failed stats read degrades the insights
	// panel (with a retry affordance) instead of replacing the whole page.
	InsightsErr error
}

// workRuleRow is one (agent, object type) rule in the aggregated table.
type workRuleRow struct {
	AgentID    string
	AgentName  string
	ObjectType string
	Rule       AgentObjectRule
}

// uiWork redirects the bare Work route to Board.
func (s *Server) uiWork(c echo.Context) error {
	return c.Redirect(http.StatusSeeOther, "/work/"+workBoardSection)
}

// uiWorkSection renders Work → Board, Insights or Settings.
func (s *Server) uiWorkSection(c echo.Context) error {
	section := c.Param("section")
	if !containsString(workSections, section) {
		return c.NoContent(http.StatusNotFound)
	}
	data := workData{Section: section}
	if c.QueryParam("updated") != "" {
		data.FlashMsg = "Work updated."
	}
	data.FlashErr = flashError(c)
	if err := s.loadWorkData(c.Request().Context(), c, &data); err != nil {
		data.LoadErr = userFacingError(err)
	}
	// A window switch or a feed page is a region swap, not a navigation: htmx
	// asks the page URL (so the pushed address is reloadable) and names the
	// insights region in HX-Target, and the response is that region alone.
	if section == workInsightsSection && targetsResultsRegion(c.Request(), workInsightsRegionID) {
		renderPartial(c.Response().Writer, c.Request(), workInsightsRegion(data))
		return nil
	}
	title := "Work"
	if section == workInsightsSection {
		title = "Insights"
	}
	return s.page(c, pageTitle(title), WorkPage(data))
}

// loadWorkData loads the Work section's data. Board and Settings need different
// halves of it: the board renders matrices from compiled types and items and
// needs no agent definition at all, while settings aggregates every definition's
// rules. Loading both on the board path meant one GetAgentDefinition call per
// agent on every board render — and, once the board has a live stream, on every
// re-render — so the two paths are separate.
func (s *Server) loadWorkData(ctx context.Context, c echo.Context, data *workData) error {
	switch data.Section {
	case workBoardSection:
		return s.loadWorkBoard(ctx, c, data)
	case workInsightsSection:
		return s.loadWorkInsights(ctx, c, data)
	}
	return s.loadWorkSettings(ctx, c, data)
}

// loadWorkInsights loads the stats payload for one window and slices its day
// series into the requested feed page. The read is deliberately section-local: a
// failure lands in InsightsErr so the page keeps its header and nav (and offers a
// retry) rather than being swallowed by the page-level error state, which exists
// for a section whose data IS the page.
func (s *Server) loadWorkInsights(ctx context.Context, c echo.Context, data *workData) error {
	data.InsightsWindow = normalizeWorkInsightsWindow(strings.TrimSpace(c.QueryParam("window")))
	// A malformed page is page 1; workInsightsPage clamps it to the real range
	// once the day count is known.
	page, _ := strconv.Atoi(strings.TrimSpace(c.QueryParam("page")))
	stats, err := s.memory.WorkItemStats(ctx, data.InsightsWindow)
	if err != nil {
		data.InsightsErr = userFacingError(err)
		return nil
	}
	// A nil payload with no error is an empty window, not a panic. The template
	// routes nil to the empty state through workInsightsIsEmpty, but the day-series
	// slice below reads the type directly — guard here so the type is non-nil from
	// this point on instead of relying on a predicate downstream.
	if stats == nil {
		stats = &WorkItemStatsResponse{Window: data.InsightsWindow}
	}
	data.Insights = stats
	days, page, total := workInsightsPage(stats.Activity.Days, page)
	data.InsightsDays = days
	data.InsightsPage = page
	data.InsightsTotalPages = total
	data.InsightsTotalDays = len(stats.Activity.Days)
	return nil
}

// loadWorkSettings loads the aggregated rules and agent defaults.
func (s *Server) loadWorkSettings(ctx context.Context, c echo.Context, data *workData) error {
	data.FocusedAgentID = strings.TrimSpace(c.QueryParam("agent"))
	defs, err := s.memory.ListAgentDefinitions(ctx)
	if err != nil {
		return err
	}
	data.Agents = defs
	data.Definitions = map[string]*AgentDefinition{}
	for _, d := range defs {
		full, derr := s.memory.GetAgentDefinition(ctx, d.ID)
		if derr != nil || full == nil {
			continue
		}
		data.Definitions[d.ID] = full
		data.Rules = append(data.Rules, rulesForDefinition(full)...)
	}
	sort.Slice(data.Rules, func(i, j int) bool {
		if data.Rules[i].AgentName != data.Rules[j].AgentName {
			return data.Rules[i].AgentName < data.Rules[j].AgentName
		}
		return data.Rules[i].ObjectType < data.Rules[j].ObjectType
	})
	s.loadWorkSchema(ctx, c, data)
	return nil
}

// loadWorkBoard loads the board: the schema-derived frame inputs, the health
// readout and the work items themselves.
func (s *Server) loadWorkBoard(ctx context.Context, c echo.Context, data *workData) error {
	s.loadWorkSchema(ctx, c, data)
	s.loadWorkHealth(ctx, data)
	items, err := s.memory.ListWorkItems(ctx, "", "", boardItemLimit, true)
	if err != nil {
		return err
	}
	view := boardViewQuery(c.Request().URL.Query(), data.BoardTypes)
	data.Query = view
	applyWorkBoardItems(data, items, view)
	return nil
}

// loadWorkSchema fills the compiled-type inputs a board frame renders from:
// board types, their declared icons/colours, the per-type status allowances and
// the persisted lane preferences. A compiled-types failure is tolerated — the
// matrices fall back to the built-in status order — because a schema hiccup must
// not take the board away; it is captured and the page still renders.
func (s *Server) loadWorkSchema(ctx context.Context, c echo.Context, data *workData) {
	var compiled *CompiledSchemaTypes
	if c, err := s.memory.GetCompiledTypes(ctx); err != nil {
		captureError(err)
	} else {
		compiled = c
	}
	if compiled != nil {
		data.ObjectTypes = compiled.ObjectTypes
		data.RelationshipTypes = compiled.RelationshipTypes
	}
	data.TypeUI = objectTypeUIMap(data.ObjectTypes)
	data.BoardTypes = boardTypesFromCompiled(compiled)
	data.Allowances = boardAllowancesFromCompiled(compiled)
	data.StatusMap = s.boardStatusMap(ctx)
	data.ScopeBase = linkBaseFromContext(ctx)
	data.LaneOpen = workLanePrefs(c, data.ScopeBase)
}

// loadWorkHealth loads the agent circuit-breaker readout and the dispatch-queue
// depth. A failed fetch is "unknown", not "healthy": the banner is left empty and
// the error captured, exactly as the live stream treats it (see
// workStreamState.pushHealth). The two reads are independent — a queue readout
// that fails must not hide an unhealthy agent.
func (s *Server) loadWorkHealth(ctx context.Context, data *workData) {
	if agents, err := s.memory.ListScheduledAgents(ctx); err != nil {
		captureError(err)
	} else {
		data.Unhealthy = boardUnhealthyAgents(agents)
	}
	if queues, err := s.memory.QueueStats(ctx); err != nil {
		captureError(err)
	} else {
		data.Queues = queues
	}
}

// applyWorkBoardItems fills the projection a board frame renders: the type
// counts, the selected types and one matrix per selected type. It is the half of
// the board that changes when an item moves, so the live stream calls it again
// per frame while keeping the schema-derived inputs it loaded at connect time.
func applyWorkBoardItems(data *workData, items []WorkItem, q url.Values) {
	compiled := &CompiledSchemaTypes{ObjectTypes: data.ObjectTypes}
	data.Items = items
	data.FilterExplicit = q.Get("filter") == "1"
	data.SelectedTypes = resolveWorkTypeFilter(data.BoardTypes, q["type"], data.FilterExplicit)
	data.TypeCounts = map[string]int{}
	data.Matrices = nil
	for _, it := range items {
		data.TypeCounts[it.Type]++
	}
	selected := map[string]bool{}
	for _, name := range data.SelectedTypes {
		selected[name] = true
	}
	for _, t := range data.BoardTypes {
		if !selected[t.Name] {
			continue
		}
		if !data.FilterExplicit && data.TypeCounts[t.Name] == 0 {
			continue // default view hides empty types
		}
		data.Matrices = append(data.Matrices, buildWorkMatrix(t.Name, items, compiled, data.StatusMap.Cancelled))
	}
}

// rulesForDefinition flattens one definition's rules.
func rulesForDefinition(d *AgentDefinition) []workRuleRow {
	if d == nil || d.WorkConfig == nil {
		return nil
	}
	out := make([]workRuleRow, 0, len(d.WorkConfig.ObjectRules))
	for _, r := range d.WorkConfig.ObjectRules {
		out = append(out, workRuleRow{AgentID: d.ID, AgentName: d.Name, ObjectType: r.ObjectType, Rule: r})
	}
	return out
}

// resolveWorkTypeFilter resolves the board's type selection from the query.
// With no explicit filter the board shows every board type (checked in the
// dropdown); an explicit filter is the validated, de-duplicated subset. An
// explicit filter with no type params selects nothing.
func resolveWorkTypeFilter(boardTypes []CompiledType, raw []string, explicit bool) []string {
	if !explicit {
		out := make([]string, 0, len(boardTypes))
		for _, t := range boardTypes {
			out = append(out, t.Name)
		}
		return out
	}
	known := make(map[string]bool, len(boardTypes))
	for _, t := range boardTypes {
		known[t.Name] = true
	}
	seen := make(map[string]bool, len(raw))
	var out []string
	for _, name := range raw {
		if name == "" || !known[name] || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// --- matrix ---

type workMatrix struct {
	Type    string
	Columns []workColumn
	Groups  []workGroup
	Total   int
}

type workColumn struct {
	Status string
	Label  string
	Count  int
}

// workColumnStatusList publishes a matrix's status order to the column-resize
// client (#1484) as the comma-separated value of data-work-columns. Statuses
// are schema keys (letters, digits, underscores), so a comma separator is
// unambiguous without HTML-escaped JSON.
func workColumnStatusList(cols []workColumn) string {
	names := make([]string, 0, len(cols))
	for _, c := range cols {
		if c.Status != "" {
			names = append(names, c.Status)
		}
	}
	return strings.Join(names, ",")
}

type workGroup struct {
	Key   string // active | attention | idle
	Label string
	Rows  []workRow
}

type workRow struct {
	Key   string // working | queued | retrying | blocked | review
	Label string
	// Cells is keyed by status.
	Cells map[string][]WorkItem
	Count int
}

// workItemsHaveStatus reports whether any item of typeName carries status. It is
// used to add a lane for a status a type's declared vocabulary omits (the
// cancelled terminal status, issue #1816) only when an item actually needs it.
func workItemsHaveStatus(items []WorkItem, typeName, status string) bool {
	for _, it := range items {
		if it.Type == typeName && it.Status == status {
			return true
		}
	}
	return false
}

// buildWorkMatrix buckets one type's items into status columns and
// active/attention/idle rows. Every item appears once.
//
// cancelledStatus is the project's configured cancelled phase. A type whose
// declared allowedStatuses omit it would otherwise collapse a cancelled item
// into the "No status" column; when such an item exists its lane is appended so
// the item is visible. Types with no declared statuses already carry the lane
// through boardStatusOrder.
func buildWorkMatrix(typeName string, items []WorkItem, compiled *CompiledSchemaTypes, cancelledStatus string) workMatrix {
	m := workMatrix{Type: typeName}
	if typeName == "" {
		return m
	}
	var typeDef *CompiledType
	if compiled != nil {
		for i := range compiled.ObjectTypes {
			t := compiled.ObjectTypes[i]
			if t.Name == typeName && !t.Shadowed {
				typeDef = &t
				break
			}
		}
	}
	statuses := boardStatusOrder
	if typeDef != nil {
		statuses = boardLanesForType(*typeDef)
	}
	if cancelledStatus != "" && !slices.Contains(statuses, cancelledStatus) && workItemsHaveStatus(items, typeName, cancelledStatus) {
		statuses = append(append([]string(nil), statuses...), cancelledStatus)
	}
	known := make(map[string]bool, len(statuses))
	for _, s := range statuses {
		known[s] = true
	}
	byStatus := map[string]int{}
	rows := map[string]map[string][]WorkItem{
		"working": {}, "queued": {}, "retrying": {}, "blocked": {}, "review": {}, "idle": {},
	}
	for _, it := range items {
		if it.Type != typeName {
			continue
		}
		// Statuses outside the type's declared vocabulary (including an empty
		// status) collapse into the first "No status" column rather than
		// inventing new lanes.
		key := it.Status
		if !known[key] {
			key = ""
		}
		m.Total++
		byStatus[key]++
		rows[bucketFor(it)][key] = append(rows[bucketFor(it)][key], it)
	}
	if byStatus[""] > 0 {
		m.Columns = append(m.Columns, workColumn{Status: "", Label: "No status", Count: byStatus[""]})
	}
	for _, s := range statuses {
		m.Columns = append(m.Columns, workColumn{Status: s, Label: s, Count: byStatus[s]})
	}
	m.Groups = []workGroup{
		{Key: "active", Label: "Active", Rows: []workRow{
			{Key: "working", Label: "Working", Cells: rows["working"]},
			{Key: "queued", Label: "Queued", Cells: rows["queued"]},
			{Key: "retrying", Label: "Retrying", Cells: rows["retrying"]},
		}},
		{Key: "attention", Label: "Attention", Rows: []workRow{
			{Key: "blocked", Label: "Blocked", Cells: rows["blocked"]},
			{Key: "review", Label: "Needs review", Cells: rows["review"]},
		}},
		{Key: "idle", Label: "Idle", Rows: []workRow{
			{Key: "idle", Label: "Idle", Cells: rows["idle"]},
		}},
	}
	for gi := range m.Groups {
		for ri := range m.Groups[gi].Rows {
			r := &m.Groups[gi].Rows[ri]
			for _, cell := range r.Cells {
				r.Count += len(cell)
			}
		}
	}
	return m
}

// workLanePrefs reads the persisted open/closed matrix lane preferences from
// the work_lanes cookie. Keys are "<scope>|<type>|<group>"; a missing key uses
// the default (Active/Attention open, Idle closed).
func workLanePrefs(c echo.Context, scope string) map[string]bool {
	out := map[string]bool{}
	ck, err := c.Cookie(workLanesCookie)
	if err != nil || ck.Value == "" {
		return out
	}
	raw, err := url.QueryUnescape(ck.Value)
	if err != nil {
		return out
	}
	var stored map[string]bool
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return out
	}
	prefix := scope + "|"
	for k, v := range stored {
		if strings.HasPrefix(k, prefix) {
			out[k] = v
		}
	}
	return out
}

// workLaneKey is the stable preference key for one type's execution group.
func workLaneKey(data workData, objectType, group string) string {
	return data.ScopeBase + "|" + objectType + "|" + group
}

// workLaneOpen reports whether one matrix group should render expanded.
func workLaneOpen(data workData, objectType, group string) bool {
	if v, ok := data.LaneOpen[workLaneKey(data, objectType, group)]; ok {
		return v
	}
	return group != "idle"
}

// workLanesCookie persists per-user matrix lane open/closed preferences.
const workLanesCookie = "memory_work_lanes"

// workStatusAccentClass is the card's left-border color for a workflow status.
func workStatusAccentClass(status string) string {
	switch status {
	case "done":
		return "border-l-success"
	case "review":
		return "border-l-warning"
	case "revision":
		return "border-l-accent"
	case "in_progress":
		return "border-l-info"
	case "ready":
		return "border-l-primary"
	case "blocked":
		return "border-l-error"
	default:
		return "border-l-base-content/20"
	}
}

// workStatusDotClass is the column-header dot color for a workflow status.
func workStatusDotClass(status string) string {
	switch status {
	case "done":
		return "bg-success"
	case "review":
		return "bg-warning"
	case "revision":
		return "bg-accent"
	case "in_progress":
		return "bg-info"
	case "ready":
		return "bg-primary"
	case "blocked":
		return "bg-error"
	default:
		return "bg-base-content/25"
	}
}

// workTypeByName returns a board type by name, or a bare CompiledType.
func workTypeByName(types []CompiledType, name string) CompiledType {
	for _, t := range types {
		if t.Name == name {
			return t
		}
	}
	return CompiledType{Name: name}
}

// workTypeLabel returns a type's display label, falling back to its name.
func workTypeLabel(t CompiledType, fallback string) string {
	if t.Label != "" {
		return t.Label
	}
	if t.Name != "" {
		return t.Name
	}
	return fallback
}

// workTypeChecked reports whether a type is selected in the filter. With no
// explicit filter the dropdown shows every type checked.
func workTypeChecked(data workData, name string) bool {
	if !data.FilterExplicit {
		return true
	}
	return slices.Contains(data.SelectedTypes, name)
}

// boardViewQuery reduces a request's query to the board's own view state. The
// type filter is that state, and it has to survive the three surfaces that
// re-render the board without the user's filter form: the live stream (which
// renders from the query it connected with), the deferred partial refresh, and a
// drawer action's response. Each carries this query forward, so a filtered board
// cannot silently widen to every type while the filter control still shows the
// subset. Everything else in the request's query is dropped.
//
// The type values are resolved through the same validation the board renders
// with, rather than copied verbatim (#878): a repeated or non-board-enabled type
// would otherwise ride into the stream URL, data-board-query and every action
// URL, and the published query would then name types the rendered matrices do not
// contain — the exact drift this field exists to prevent.
//
// boardTypes is the board's own type set (boardTypesFromCompiled). Empty means
// the schema is unknown — the object preview renders even when GetCompiledTypes
// fails — and then only values that cannot mean anything (blank, repeated) are
// dropped, because validating against an empty set would strip a real filter.
func boardViewQuery(q url.Values, boardTypes []CompiledType) url.Values {
	out := url.Values{}
	if q.Get("filter") == "1" {
		out.Set("filter", "1")
	}
	for _, t := range boardViewTypes(boardTypes, q["type"]) {
		out.Add("type", t)
	}
	return out
}

// boardViewTypes validates and de-dupes the requested types. With a known board
// type set it is resolveWorkTypeFilter's explicit selection — the same call the
// matrices are built from — so the published query and the rendered board come
// from one set. Without one it keeps the request's order and drops only blanks
// and repeats.
func boardViewTypes(boardTypes []CompiledType, raw []string) []string {
	trimmed := make([]string, 0, len(raw))
	for _, t := range raw {
		trimmed = append(trimmed, strings.TrimSpace(t))
	}
	if len(boardTypes) > 0 {
		return resolveWorkTypeFilter(boardTypes, trimmed, true)
	}
	seen := make(map[string]bool, len(trimmed))
	var out []string
	for _, t := range trimmed {
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// workBoardStreamURL is the live stream's address, carrying the board's view
// state. hx-sse opens a bare EventSource, so the query cannot be added by the
// client afterwards: it has to be in the rendered URL or the mandatory catch-up
// frame renders the all-types board.
func workBoardStreamURL(data workData) string {
	if q := data.Query.Encode(); q != "" {
		return "/work/board/stream?" + q
	}
	return "/work/board/stream"
}

// workRuleEditHref builds the edit-page URL for one rule.
func workRuleEditHref(r workRuleRow) string {
	q := url.Values{}
	q.Set("agent", r.AgentID)
	q.Set("type", r.ObjectType)
	return "/work/settings/rules/edit?" + q.Encode()
}

// workAgentNameByID resolves an agent's display name, falling back to the id.
func workAgentNameByID(agents []AgentDefinitionSummary, id string) string {
	for _, a := range agents {
		if a.ID == id {
			return a.Name
		}
	}
	return id
}

// workGroupCount sums a group's row counts for its header.
func workGroupCount(g workGroup) int {
	n := 0
	for _, r := range g.Rows {
		n += r.Count
	}
	return n
}

// workColumnItems flattens one status column across the matrix rows, preserving
// group/row order.
func workColumnItems(m workMatrix, status string) []WorkItem {
	var out []WorkItem
	for _, g := range m.Groups {
		for _, row := range g.Rows {
			out = append(out, row.Cells[status]...)
		}
	}
	return out
}

// bucketFor assigns an item to exactly one execution/attention row.
func bucketFor(it WorkItem) string {
	if it.Blocked {
		return "blocked"
	}
	if it.IsWorking {
		if it.LatestRunStatus == runStatusSubmitted && it.NextRunAt != "" {
			return "retrying"
		}
		if it.LatestRunStatus == runStatusSubmitted {
			return "queued"
		}
		return "working"
	}
	if it.NeedsReview {
		return "review"
	}
	return "idle"
}

// --- actions ---

// reviewToggleData seeds the Alpine state that reveals the review fields only
// while the rule is marked as a reviewer registration.
func reviewToggleData(r AgentObjectRule) string {
	if r.Review != nil {
		return "{ review: true }"
	}
	return "{ review: false }"
}

// reviewSubjectTypeOptions lists the compiled types a review rule may point at,
// keeping a stored type that is no longer compiled so editing a rule cannot
// silently retarget it.
func reviewSubjectTypeOptions(types []CompiledType, r AgentObjectRule) []string {
	out := make([]string, 0, len(types))
	for _, t := range types {
		if t.Name != "" {
			out = append(out, t.Name)
		}
	}
	if r.Review != nil && r.Review.SubjectType != "" && !slices.Contains(out, r.Review.SubjectType) {
		out = append(out, r.Review.SubjectType)
	}
	return out
}

// workRuleFormData is the payload for the New/Edit rule pages.
type workRuleFormData struct {
	Mode            string // new | edit
	Agents          []AgentDefinitionSummary
	ObjectTypes     []CompiledType
	SelectedAgentID string
	SelectedType    string
	Rule            AgentObjectRule
	FlashErr        error
}

// uiWorkRuleNew renders the create-rule page.
func (s *Server) uiWorkRuleNew(c echo.Context) error {
	rule := AgentObjectRule{
		CanCreate: boolPtr(true),
		CanUpdate: boolPtr(true),
		CanDelete: boolPtr(true),
	}
	return s.renderWorkRuleForm(c, "new", c.QueryParam("agent"), c.QueryParam("type"), rule, nil)
}

// uiWorkRuleEdit renders the edit-rule page for an existing (agent, type) rule.
func (s *Server) uiWorkRuleEdit(c echo.Context) error {
	ctx := c.Request().Context()
	agentID := c.QueryParam("agent")
	objectType := c.QueryParam("type")
	if agentID == "" || objectType == "" {
		return redirectWithError(c, "/work/"+workSettingsSection, fmt.Errorf("agent and object type are required"))
	}
	def, err := s.memory.GetAgentDefinition(ctx, agentID)
	if err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	rule := def.WorkConfig.RuleFor(objectType)
	if rule == nil {
		return c.NoContent(http.StatusNotFound)
	}
	return s.renderWorkRuleForm(c, "edit", agentID, objectType, *rule, nil)
}

// renderWorkRuleForm loads the selects and renders the shared rule form.
func (s *Server) renderWorkRuleForm(c echo.Context, mode, agentID, objectType string, rule AgentObjectRule, flashErr error) error {
	ctx := c.Request().Context()
	agents, err := s.memory.ListAgentDefinitions(ctx)
	if err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	var types []CompiledType
	if compiled, err := s.memory.GetCompiledTypes(ctx); err == nil && compiled != nil {
		types = visibleCompiledTypes(compiled.ObjectTypes)
	}
	// Keep an existing selection visible even if the type is no longer compiled.
	if objectType != "" && !slices.ContainsFunc(types, func(t CompiledType) bool { return t.Name == objectType }) {
		types = append(types, CompiledType{Name: objectType})
	}
	title := "New rule"
	if mode == "edit" {
		title = "Edit rule"
	}
	return s.page(c, pageTitle(title), WorkRulePage(workRuleFormData{
		Mode:            mode,
		Agents:          agents,
		ObjectTypes:     types,
		SelectedAgentID: agentID,
		SelectedType:    objectType,
		Rule:            rule,
		FlashErr:        flashErr,
	}))
}

// uiWorkRuleSave creates or replaces one (agent, object type) rule.
func (s *Server) uiWorkRuleSave(c echo.Context) error {
	ctx := c.Request().Context()
	if err := c.Request().ParseForm(); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	mode := strings.TrimSpace(c.FormValue("mode"))
	if mode == "" {
		mode = "edit"
	}
	agentID := strings.TrimSpace(c.FormValue("agentId"))
	objectType := strings.TrimSpace(c.FormValue("ruleObjectType"))
	rule, ruleErr := parseRuleRow(c, objectType)
	if agentID == "" || objectType == "" {
		return s.renderWorkRuleForm(c, mode, agentID, objectType, rule, fmt.Errorf("agent and object type are required"))
	}
	if ruleErr != nil {
		return s.renderWorkRuleForm(c, mode, agentID, objectType, rule, ruleErr)
	}
	def, err := s.memory.GetAgentDefinition(ctx, agentID)
	if err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	if def.WorkConfig == nil {
		def.WorkConfig = &AgentWorkConfig{}
	}
	existing := def.WorkConfig.RuleFor(objectType)
	if (mode == "create" || mode == "new") && existing != nil {
		return s.renderWorkRuleForm(c, mode, agentID, objectType, rule, fmt.Errorf("a rule for %s and %s already exists — edit it instead", def.Name, objectType))
	}
	if mode == "edit" && existing == nil {
		return s.renderWorkRuleForm(c, mode, agentID, objectType, rule, fmt.Errorf("the rule no longer exists"))
	}
	replaced := false
	for i := range def.WorkConfig.ObjectRules {
		if def.WorkConfig.ObjectRules[i].ObjectType == objectType {
			def.WorkConfig.ObjectRules[i] = rule
			replaced = true
			break
		}
	}
	if !replaced {
		def.WorkConfig.ObjectRules = append(def.WorkConfig.ObjectRules, rule)
	}
	if compiled, cerr := s.memory.GetCompiledTypes(ctx); cerr == nil {
		if verr := validateGatewayWorkRules(def, compiled); verr != nil {
			return s.renderWorkRuleForm(c, mode, agentID, objectType, rule, verr)
		}
	}
	deriveDelegation(def)
	if err := applyDelegation(def); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	if _, err := s.memory.UpdateAgentDefinition(ctx, agentID, def); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	return c.Redirect(http.StatusSeeOther, "/work/"+workSettingsSection+"?updated=1")
}

// uiWorkRuleDelete removes one rule row.
func (s *Server) uiWorkRuleDelete(c echo.Context) error {
	ctx := c.Request().Context()
	if err := c.Request().ParseForm(); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	agentID := strings.TrimSpace(c.FormValue("agentId"))
	objectType := strings.TrimSpace(c.FormValue("objectType"))
	def, err := s.memory.GetAgentDefinition(ctx, agentID)
	if err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	if def.WorkConfig != nil {
		out := def.WorkConfig.ObjectRules[:0]
		for _, r := range def.WorkConfig.ObjectRules {
			if r.ObjectType != objectType {
				out = append(out, r)
			}
		}
		def.WorkConfig.ObjectRules = out
	}
	deriveDelegation(def)
	if err := applyDelegation(def); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	if _, err := s.memory.UpdateAgentDefinition(ctx, agentID, def); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	return c.Redirect(http.StatusSeeOther, "/work/"+workSettingsSection+"?updated=1")
}

// uiWorkAgentDefaults saves scope + guardrails for one agent without touching
// its per-type rules.
func (s *Server) uiWorkAgentDefaults(c echo.Context) error {
	ctx := c.Request().Context()
	if err := c.Request().ParseForm(); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	// The form's action carries the agent in the route; the hidden agentId
	// field is a fallback, so a save never depends on the body alone.
	agentID := strings.TrimSpace(c.Param("id"))
	if agentID == "" {
		agentID = strings.TrimSpace(c.FormValue("agentId"))
	}
	def, err := s.memory.GetAgentDefinition(ctx, agentID)
	if err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	if def.WorkConfig == nil {
		def.WorkConfig = &AgentWorkConfig{}
	}
	def.WorkConfig.RequiresReview = lastFormBool(c, "workRequiresReview")
	if def.WorkConfig.FailureLimit, err = workIntField(c, "failureLimit", "Failure limit", 0); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	if def.WorkConfig.RevisionLimit, err = workIntField(c, "revisionLimit", "Revision limit", 0); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	if def.WorkConfig.RetryPolicy.MaxAttempts, err = workIntField(c, "maxAttempts", "Max attempts", 1); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	def.WorkConfig.WorkContract.RequireArtifacts = lastFormBool(c, "workRequireArtifacts")
	def.WorkConfig.WorkContract.RequiredDeliverableTypes = splitCSV(c.FormValue("requiredDeliverableType"))
	if err := applyAgentGraphSection(def, c); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	deriveDelegation(def)
	if err := applyDelegation(def); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	if _, err := s.memory.UpdateAgentDefinition(ctx, agentID, def); err != nil {
		return redirectWithError(c, "/work/"+workSettingsSection, err)
	}
	// This form lives inside the boosted shell (ui.templ boosts <main>), so a
	// bare 303 is followed by htmx itself: it discards the Location and swaps
	// the target page's markup into #main-content (#1572). redirectAfterMutation
	// answers 200 + HX-Redirect for a boosted post and 303 + Location for a
	// plain one. The error paths above already go through redirectWithError.
	redirectAfterMutation(c, "/work/"+workSettingsSection+"?updated=1")
	return nil
}

// uiWorkUnblock clears a block from the board.
func (s *Server) uiWorkUnblock(c echo.Context) error {
	type unblocker interface {
		UnblockWorkItem(ctx context.Context, canonicalID, note string) (*WorkItemAction, error)
	}
	note := strings.TrimSpace(c.FormValue("note"))
	_ = c.Request().ParseForm()
	returnTo := workBoardReturnPath(c.Request().Form["type"])
	u, ok := s.memory.(unblocker)
	if !ok {
		return redirectWithError(c, returnTo, fmt.Errorf("unblock is not supported by this backend"))
	}
	if _, err := u.UnblockWorkItem(c.Request().Context(), c.Param("canonicalId"), note); err != nil {
		return redirectWithError(c, returnTo, err)
	}
	return c.Redirect(http.StatusSeeOther, returnTo)
}

// uiWorkClearBlock removes a stale block without retrying the work item. It is
// the state-repair action shown on an object detail page and in the shared
// preview drawer; the drawer surface re-renders its own body instead of
// navigating.
func (s *Server) uiWorkClearBlock(c echo.Context) error {
	returnTo := safeLocalPath(c.FormValue("return_to"))
	if returnTo == "" {
		returnTo = workBoardReturnPath(c.Request().Form["type"])
	}
	_, err := s.memory.ClearWorkItemBlock(c.Request().Context(), c.Param("canonicalId"))
	if surface := objectWorkSurfaceFromForm(c); surface.Preview {
		return s.renderWorkBlockPreview(c, surface, err)
	}
	if err != nil {
		return redirectWithError(c, returnTo, err)
	}
	return c.Redirect(http.StatusSeeOther, returnTo)
}

// uiWorkSetStatus applies an exact-status move for a board drop. An htmx request
// gets the rendered board back, exactly like the canonical actions
// (uiWorkApprove/uiWorkRetry/uiWorkCancel) and for the same reason: the drop is
// confirmed by the frame the card lands in. Answering with JSON made the client
// reload the document, which abandoned the live stream and re-drew the page for
// a one-cell change. A refusal renders its reason inside the frame; the JSON
// shape is kept for a non-htmx caller.
func (s *Server) uiWorkSetStatus(c echo.Context) error {
	isHTMX := c.Request().Header.Get("HX-Request") == "true"
	status := strings.TrimSpace(c.FormValue("status"))
	if status == "" {
		if isHTMX {
			return s.renderWorkBoard(c, fmt.Errorf("status is required"))
		}
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "status is required"})
	}
	_, err := s.memory.SetWorkItemStatus(c.Request().Context(), c.Param("canonicalId"), status)
	if isHTMX {
		return s.renderWorkBoard(c, err)
	}
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	return c.JSON(http.StatusOK, map[string]any{"ok": true})
}

// workBoardReturnPath builds the board URL for a set of selected type names,
// preserving an explicit filter; no types means the all-types board.
func workBoardReturnPath(types []string) string {
	var kept []string
	for _, t := range types {
		if t = strings.TrimSpace(t); t != "" {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return "/work/" + workBoardSection
	}
	q := url.Values{"filter": {"1"}}
	for _, t := range kept {
		q.Add("type", t)
	}
	return "/work/" + workBoardSection + "?" + q.Encode()
}

// parseRuleRow reads one rule's fields from the form.
func parseRuleRow(c echo.Context, objectType string) (AgentObjectRule, error) {
	create := lastFormBool(c, "ruleCreate")
	update := lastFormBool(c, "ruleUpdate")
	del := lastFormBool(c, "ruleDelete")
	rule := AgentObjectRule{
		ObjectType:              objectType,
		CanCreate:               &create,
		CanUpdate:               &update,
		CanDelete:               &del,
		Fields:                  splitCSV(c.FormValue("ruleFields")),
		Triggers:                parseRuleTriggers(c.FormValue("ruleTriggers")),
		Transitions:             parseRuleTransitions(c.FormValue("ruleTransitions")),
		ClearAssigneeOnComplete: lastFormBool(c, "ruleClearAssignee"),
	}
	rawInvocation := c.FormValue("rule-" + objectType + "-invocation")
	if strings.TrimSpace(rawInvocation) == "" {
		rawInvocation = c.FormValue("ruleInvocation")
	}
	invocation, err := parseRuleInvocation(rawInvocation)
	if err != nil {
		return rule, err
	}
	if invocation != nil {
		for i := range rule.Triggers {
			rule.Triggers[i].Invocation = invocation
		}
	}
	if lastFormBool(c, "ruleReview") {
		rule.Review = &AgentObjectRuleReview{
			SubjectType: strings.TrimSpace(c.FormValue("ruleReviewSubjectType")),
			Match:       parseReviewMatchLines(c.FormValue("ruleReviewMatch")),
		}
	}
	return rule, nil
}

func ruleInvocationFieldName(rule AgentObjectRule, selectedType string) string {
	objectType := rule.ObjectType
	if objectType == "" {
		objectType = selectedType
	}
	if objectType == "" {
		return "ruleInvocation"
	}
	return "rule-" + objectType + "-invocation"
}

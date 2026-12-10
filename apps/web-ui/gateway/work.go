package main

import (
	"context"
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
	TypeUI     map[string]typeUI
	BoardTypes []CompiledType
	// SelectedType is the one board-enabled type this page draws: the validated
	// ?type=, or the first board type when it is absent or unknown. The tab strip
	// switches between types, so the page never stacks several matrices.
	SelectedType string
	// TypeCounts is the per-type count over the whole fetch. The load-more
	// predicate reads it against ItemLimit: a type that filled the fetch window may
	// have older items beyond it (#2004). It deliberately ignores the execution
	// filter — the window is about which rows the fetch returned, not about how
	// many of them the filter then draws. The tab strip no longer prints it
	// (#2000): the fetch window caps it, so it could not name the workload.
	TypeCounts map[string]int
	// ItemLimit is the per-type fetch window this frame was loaded with. The
	// board starts at boardItemLimit and grows it by boardPageSize as the reader
	// scrolls a lane to its end; the live stream and every action response carry
	// it in Query so they re-render the same window instead of dropping the
	// older cards that were loaded on demand.
	ItemLimit int
	// Matrix is the selected type's status columns. Execution is a filter here,
	// not a second dimension: each card appears once in its status column.
	Matrix workMatrix
	// ExecFilters is the selected execution buckets (bucketFor's six), in
	// canonical order. All six by default; ExecFilterExplicit records that the
	// reader narrowed the checklist.
	ExecFilters        []string
	ExecFilterExplicit bool
	// Query is the board's view state (the selected type and the execution
	// filter) as it arrived, reduced to the board's own parameters. Every surface
	// that re-renders the board — the live stream, the deferred partial refresh, a
	// drawer action's response — has to name the same view: the filter control
	// deliberately sits outside the swap region, so a frame that fell back to the
	// defaults would widen the board under a control that still shows the selected
	// subset. The frame republishes it as data-board-query, the stream connects
	// with it, and every board request carries it forward.
	Query      url.Values
	ScopeBase  string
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
	// Health is the agent circuit-breaker readout: agents that are disabled or
	// carrying consecutive failures, resolved with the run that explains the
	// count and the work item it was bound to. Empty means all healthy.
	Health []boardAgentHealth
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

// loadWorkBoard loads the board: the schema-derived frame inputs, the work items
// and the health readout. Items are read before health because the readout joins
// each failing agent's bound run to the item projection for its title, status and
// action. A failed item read returns before the health reads: the board's body
// cannot render, so resolving the banner would only spend backend calls on a page
// that shows the error state.
func (s *Server) loadWorkBoard(ctx context.Context, c echo.Context, data *workData) error {
	s.loadWorkSchema(ctx, c, data)
	// The view state is resolved before the read: it carries the fetch window a
	// load-more request asked for, and the frame has to publish the same window
	// it drew so the stream and the action URLs keep it.
	view := boardViewQuery(c.Request().URL.Query(), data.BoardTypes)
	data.Query = view
	data.ItemLimit = workBoardLimit(view.Get("limit"))
	items, err := s.memory.ListWorkItems(ctx, "", "", data.ItemLimit, true)
	if err != nil {
		return err
	}
	s.loadWorkHealth(ctx, data, items)
	applyWorkBoardItems(data, items, view)
	return nil
}

// loadWorkSchema fills the compiled-type inputs a board frame renders from:
// board types, their declared icons/colours and the per-type status allowances.
// A compiled-types failure is tolerated — the matrix falls back to the built-in
// status order — because a schema hiccup must not take the board away; it is
// captured and the page still renders.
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
}

// loadWorkHealth loads the agent circuit-breaker readout and the dispatch-queue
// depth. A failed fetch is "unknown", not "healthy": the banner is left empty and
// the error captured, exactly as the live stream treats it (see
// workStreamState.pushHealth). The two reads are independent — a queue readout
// that fails must not hide an unhealthy agent.
//
// Each unhealthy agent's run history is read to resolve *why* it is unhealthy;
// items is the board projection the newest failed run's subject is joined
// against for its title, status and action.
func (s *Server) loadWorkHealth(ctx context.Context, data *workData, items []WorkItem) {
	if agents, err := s.memory.ListScheduledAgents(ctx); err != nil {
		captureError(err)
	} else {
		unhealthy := boardUnhealthyAgents(agents)
		data.Health = boardAgentHealthRows(unhealthy, s.loadAgentHealthRuns(ctx, unhealthy), workItemsByID(items))
	}
	if queues, err := s.memory.QueueStats(ctx); err != nil {
		captureError(err)
	} else {
		data.Queues = queues
	}
}

// applyWorkBoardItems fills the projection a board frame renders: the selected
// type, the execution filter, the counts and the one status matrix. It is the
// half of the board that changes when an item moves, so the live stream calls it
// again per frame while keeping the schema-derived inputs it loaded at connect
// time.
//
// The execution filter is applied to the matrix, so its column header counts and
// the cards on screen describe the filtered set. TypeCounts is taken from the
// unfiltered slice, because the tab strip is a "which type has work?" signal and
// must not go empty when the filter hides a type's items. The load-more predicate
// reads the same unfiltered count against the fetch window: it is about what the
// per-type fetch returned, not about what the filter shows.
func applyWorkBoardItems(data *workData, items []WorkItem, q url.Values) {
	compiled := &CompiledSchemaTypes{ObjectTypes: data.ObjectTypes}
	data.Items = items
	data.ItemLimit = workBoardLimit(q.Get("limit"))
	data.SelectedType = resolveBoardType(data.BoardTypes, q.Get("type"))
	data.ExecFilterExplicit = q.Get("execFilter") == "1"
	data.ExecFilters = resolveWorkExecFilter(q["exec"], data.ExecFilterExplicit)
	data.TypeCounts = map[string]int{}
	for _, it := range items {
		data.TypeCounts[it.Type]++
	}
	filtered := workItemsForExec(items, data.ExecFilters)
	data.Matrix = workMatrix{}
	if data.SelectedType != "" {
		data.Matrix = buildWorkMatrix(data.SelectedType, filtered, compiled, data.StatusMap.Cancelled)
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

// resolveBoardType resolves the board's one selected type. An unknown or blank
// ?type= falls back to the first board type, so the page always has a type to
// draw while a stale bookmark still lands on something real. With no board types
// at all it is the empty string (the page renders its empty state).
func resolveBoardType(boardTypes []CompiledType, raw string) string {
	name := strings.TrimSpace(raw)
	for _, t := range boardTypes {
		if t.Name == name {
			return t.Name
		}
	}
	if len(boardTypes) > 0 {
		return boardTypes[0].Name
	}
	return ""
}

// workExecBuckets is the execution checklist, in bucketFor's canonical display
// order. Execution is a property of the item, not a matrix dimension: filtering
// on these buckets only removes cards from their status columns.
var workExecBuckets = []string{"working", "queued", "retrying", "blocked", "review", "idle"}

// workExecBucketLabel is the human label for a bucketFor value.
func workExecBucketLabel(key string) string {
	switch key {
	case "working":
		return "Working"
	case "queued":
		return "Queued"
	case "retrying":
		return "Retrying"
	case "blocked":
		return "Blocked"
	case "review":
		return "Needs review"
	case "idle":
		return "Idle"
	default:
		return key
	}
}

// resolveWorkExecFilter resolves the execution checklist from the query. With no
// explicit execFilter every bucket is selected; an explicit filter is the
// validated subset (an explicit filter with no values selects nothing). Values
// are returned in canonical bucket order so the rendered checklist and the
// published query agree.
func resolveWorkExecFilter(raw []string, explicit bool) []string {
	if !explicit {
		return append([]string(nil), workExecBuckets...)
	}
	selected := make(map[string]bool, len(raw))
	for _, key := range raw {
		selected[strings.TrimSpace(key)] = true
	}
	out := make([]string, 0, len(workExecBuckets))
	for _, key := range workExecBuckets {
		if selected[key] {
			out = append(out, key)
		}
	}
	return out
}

// workItemsForExec keeps the items whose execution bucket is selected.
func workItemsForExec(items []WorkItem, selected []string) []WorkItem {
	if len(selected) == len(workExecBuckets) {
		return items
	}
	keep := make(map[string]bool, len(selected))
	for _, key := range selected {
		keep[key] = true
	}
	out := make([]WorkItem, 0, len(items))
	for _, it := range items {
		if keep[bucketFor(it)] {
			out = append(out, it)
		}
	}
	return out
}

// --- matrix ---

type workMatrix struct {
	Type    string
	Columns []workColumn
	Total   int
}

type workColumn struct {
	Status string
	Label  string
	Count  int
	Items  []WorkItem
}

// workNoStatusColumnKey is the resize key for the "No status" lane. That lane's
// schema status is the empty string, which cannot be published as an entry of a
// comma-separated list (an empty entry reads as a missing column) nor used as a
// non-empty localStorage/map key. A dash is outside the schema-key alphabet the
// workColumnStatusList comment documents (letters, digits, underscores), so it
// cannot collide with a real column (#1987).
const workNoStatusColumnKey = "-"

// workColumnResizeKey maps a column's schema status to the token the column
// resize contract publishes on the grip (data-work-col-resize) and in
// data-work-columns.
func workColumnResizeKey(status string) string {
	if status == "" {
		return workNoStatusColumnKey
	}
	return status
}

// workColumnStatusList publishes a matrix's column order to the column-resize
// client (#1484) as the comma-separated value of data-work-columns. Every
// rendered column must appear, including the "No status" lane: the client
// builds one grid track per published entry, and a count short of the rendered
// cells makes CSS Grid wrap the surplus column onto a second row (the done lane
// dropping under "No status" in #1987). Statuses are schema keys (letters,
// digits, underscores), so a comma separator is unambiguous without
// HTML-escaped JSON; the unstatused lane is published as
// workNoStatusColumnKey.
func workColumnStatusList(cols []workColumn) string {
	names := make([]string, 0, len(cols))
	for _, c := range cols {
		names = append(names, workColumnResizeKey(c.Status))
	}
	return strings.Join(names, ",")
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

// buildWorkMatrix buckets one type's items into status columns. Every item
// appears exactly once, in the column for its status; execution is not a row
// dimension any more (the board filters on it before the matrix is built).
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
	byStatus := map[string][]WorkItem{}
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
		byStatus[key] = append(byStatus[key], it)
	}
	if len(byStatus[""]) > 0 {
		m.Columns = append(m.Columns, workColumn{Status: "", Label: "No status", Count: len(byStatus[""]), Items: byStatus[""]})
	}
	for _, status := range statuses {
		m.Columns = append(m.Columns, workColumn{Status: status, Label: status, Count: len(byStatus[status]), Items: byStatus[status]})
	}
	return m
}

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

// workExecChecked reports whether an execution bucket is selected. With no
// explicit filter every bucket is checked.
func workExecChecked(data workData, key string) bool {
	return slices.Contains(data.ExecFilters, key)
}

// boardViewQuery reduces a request's query to the board's own view state: the
// selected type, the execution checklist and the fetch window. That state has to
// survive the surfaces that re-render the board without the user's filter form:
// the live stream (which renders from the query it connected with), the deferred
// partial refresh, a drawer action's response and a load-more request. Each
// carries this query forward, so a filtered board cannot silently reset to the
// defaults while the controls still show the selected subset, and a board that
// loaded older cards on scroll does not lose them on the next live frame.
// Everything else in the request's query is dropped.
//
// The type is resolved through the same validation the board renders with, and
// the execution keys through the same bucket set the checklist draws. A stale
// type therefore cannot ride into the stream URL, data-board-query and every
// action URL and name a type the page does not draw — the exact drift this field
// exists to prevent (#878).
//
// boardTypes is the board's own type set (boardTypesFromCompiled). Empty means
// the schema is unknown — the object preview renders even when GetCompiledTypes
// fails — and then the request's own type value is kept (only blank/duplicates
// dropped), because validating against an empty set would strip a real filter.
func boardViewQuery(q url.Values, boardTypes []CompiledType) url.Values {
	out := url.Values{}
	if raw := strings.TrimSpace(q.Get("type")); raw != "" {
		if len(boardTypes) > 0 {
			if name := resolveBoardType(boardTypes, raw); name == raw {
				out.Set("type", name)
			}
		} else {
			out.Set("type", raw)
		}
	}
	if q.Get("execFilter") == "1" {
		out.Set("execFilter", "1")
		for _, key := range resolveWorkExecFilter(q["exec"], true) {
			out.Add("exec", key)
		}
	}
	// Only a window beyond the default is published: the initial board's URLs stay
	// free of a limit param, and an invalid one cannot ride into the stream and
	// every action URL. workBoardLimit normalizes and clamps it.
	if limit := workBoardLimit(q.Get("limit")); limit > boardItemLimit {
		out.Set("limit", strconv.Itoa(limit))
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

// workColumnItems returns the cards drawn in one status column.
func workColumnItems(m workMatrix, status string) []WorkItem {
	for _, col := range m.Columns {
		if col.Status == status {
			return col.Items
		}
	}
	return nil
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

// workBoardTypeHref is a tab's destination: the same board view (execution
// checklist included) with this type selected. Switching types must not reset
// the execution filter the reader chose.
func workBoardTypeHref(data workData, name string) string {
	q := url.Values{}
	for k, vs := range data.Query {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	q.Set("type", name)
	return "/work/" + workBoardSection + "?" + q.Encode()
}

// workBoardReturnPath builds the board URL for a posted type; no type means the
// board's default (first) type.
func workBoardReturnPath(types []string) string {
	for _, t := range types {
		if t = strings.TrimSpace(t); t != "" {
			q := url.Values{"type": {t}}
			return "/work/" + workBoardSection + "?" + q.Encode()
		}
	}
	return "/work/" + workBoardSection
}

// workBoardSelfPath is the board's own URL with the current view state. Health
// rows post it as return_to so an action's PRG lands on the same board view
// instead of widening a filtered board to the defaults.
func workBoardSelfPath(q url.Values) string {
	path := "/work/" + workBoardSection
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return path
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
		Match:                   parseMatchLines(c.FormValue("ruleMatch")),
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

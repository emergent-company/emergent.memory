package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/emergent-company/go-daisy/components/ui"
	"github.com/labstack/echo/v4"
)

// boardStatusOrder is the canonical column order for the board. Statuses not in
// this list (custom per-agent mappings) are appended after it, sorted, so the
// board always renders a stable, predictable set of lanes.
//
// in_progress is deliberately absent: a worker's claim is an assertion, not a
// status write, so no producer ever sets it and a lane for it only ever showed
// items a human had dragged there before the reaper moved them back. Execution
// is shown on the card instead (live-run spinner + agent), which is true the
// moment a worker picks the item up.
var boardStatusOrder = []string{"ready", "review", "revision", "blocked", "cancelled", "done"}

// The board's fetch window. The page starts at boardItemLimit items per type and
// grows by boardPageSize each time the reader scrolls a lane to its end, up to the
// work-items API's own cap (boardItemMaxLimit). There is no separate notice that
// older items exist: the missing cards are loaded on demand instead (#2004).
const (
	boardItemLimit    = 200
	boardItemMaxLimit = 1000
	boardPageSize     = 200
)

// workBoardMorePath is the load-more endpoint: it re-renders the board frame with
// the next window and re-points the live stream at it.
const workBoardMorePath = "/work/board/more"

// workBoardLimit resolves the ?limit= view value to the fetch window the board
// uses. A missing, malformed or below-default value is the initial window; a
// larger one is rounded up to a whole page (so every load-more advances) and
// clamped to the API's per-type maximum.
func workBoardLimit(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= boardItemLimit {
		return boardItemLimit
	}
	if n >= boardItemMaxLimit {
		return boardItemMaxLimit
	}
	n = ((n + boardPageSize - 1) / boardPageSize) * boardPageSize
	if n > boardItemMaxLimit {
		return boardItemMaxLimit
	}
	return n
}

// workBoardItemLimit is the fetch window a frame is rendering, falling back to
// the initial window for a zero workData (the preview and tests build one).
func workBoardItemLimit(data workData) int {
	if data.ItemLimit <= 0 {
		return boardItemLimit
	}
	return data.ItemLimit
}

// workBoardHasMore reports whether the selected type filled the current fetch
// window, so older items of that type may exist beyond it. Only the selected
// type matters: the board draws one type, and the other types' tab counts say
// nothing about whether the drawn lanes are complete. At the API's maximum window
// there is nothing left to ask for, so no further load is offered.
//
// The count is the unfiltered per-type count: the window is about which rows the
// fetch returned, not about how many the execution filter then draws.
func workBoardHasMore(data workData) bool {
	if data.SelectedType == "" {
		return false
	}
	limit := workBoardItemLimit(data)
	if limit >= boardItemMaxLimit {
		return false
	}
	return data.TypeCounts[data.SelectedType] >= limit
}

// workBoardMoreURL is the next window's URL, carrying the board's view state
// (selected type, execution filter) and the increased limit. The endpoint reads
// it from the request query exactly as the page does.
func workBoardMoreURL(data workData) string {
	q := url.Values{}
	for k, vs := range data.Query {
		q[k] = append([]string(nil), vs...)
	}
	next := workBoardItemLimit(data) + boardPageSize
	q.Set("limit", strconv.Itoa(workBoardLimit(strconv.Itoa(next))))
	return workBoardMorePath + "?" + q.Encode()
}

// boardStatusLabel humanises a work status for the column header.
func boardStatusLabel(status string) string {
	if status == "in_progress" {
		return "In progress"
	}
	if status == "" {
		return "Unknown"
	}
	parts := strings.Split(status, "_")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " ")
}

// boardStatusIntent maps a work status to its badge tone (L1 adapter).
func boardStatusIntent(status string) ui.BadgeIntent {
	switch status {
	case "done":
		return ui.BadgeSuccess
	case "review":
		return ui.BadgeWarning
	case "revision":
		return ui.BadgeAccent
	case "in_progress":
		return ui.BadgeInfo
	case "blocked":
		return ui.BadgeError
	default:
		return ui.BadgeNeutral
	}
}

// boardStatusMap is the project's work-path status mapping: which object status
// value means each work-item lifecycle phase. It lets the board translate its
// fixed transition set (retry/approve/request-changes/cancel) into whatever
// statuses the project's agents configured, defaulting to the built-in names so
// an unconfigured project keeps the canonical behaviour. Zero value is not
// meaningful — always start from defaultBoardStatusMap.
type boardStatusMap struct {
	Ready      string `json:"ready"`
	InProgress string `json:"inProgress"`
	Review     string `json:"review"`
	Revision   string `json:"revision"`
	Blocked    string `json:"blocked"`
	Cancelled  string `json:"cancelled"`
	Done       string `json:"done"`
}

// defaultBoardStatusMap is the canonical mapping. Its phase values match
// boardStatusOrder, so a default board renders and behaves exactly as before.
func defaultBoardStatusMap() boardStatusMap {
	return boardStatusMap{
		Ready:      "ready",
		InProgress: "in_progress",
		Review:     "review",
		Revision:   "revision",
		Blocked:    "blocked",
		Cancelled:  "cancelled",
		Done:       "done",
	}
}

// statusMapJSON serialises the map for the #work-board[data-board-status-map]
// attribute app.js reads to derive drag transitions. Falls back to "" on the
// (practically impossible) marshal error.
func (m boardStatusMap) statusMapJSON() string {
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(b)
}

// boardStatusMapFromDefinitions derives the project's work-path status mapping
// from its agent definitions' workConfig.status blocks. Each phase is overridden
// only when every declaring agent agrees on one non-empty value (exactly one
// distinct value), so a stray agent cannot silently hijack the board's
// transitions; a phase no agent declares keeps its built-in default.
func boardStatusMapFromDefinitions(defs []AgentDefinitionSummary) boardStatusMap {
	ready := map[string]struct{}{}
	inProgress := map[string]struct{}{}
	review := map[string]struct{}{}
	revision := map[string]struct{}{}
	blocked := map[string]struct{}{}
	cancelled := map[string]struct{}{}
	done := map[string]struct{}{}
	add := func(set map[string]struct{}, v string) {
		if v != "" {
			set[v] = struct{}{}
		}
	}
	for _, d := range defs {
		if d.WorkConfig == nil {
			continue
		}
		s := d.WorkConfig.Status
		add(ready, s.Ready)
		add(inProgress, s.InProgress)
		add(review, s.Review)
		add(revision, s.Revision)
		add(blocked, s.Blocked)
		add(cancelled, s.Cancelled)
		add(done, s.Done)
	}
	m := defaultBoardStatusMap()
	if v, ok := soleValue(ready); ok {
		m.Ready = v
	}
	if v, ok := soleValue(inProgress); ok {
		m.InProgress = v
	}
	if v, ok := soleValue(review); ok {
		m.Review = v
	}
	if v, ok := soleValue(revision); ok {
		m.Revision = v
	}
	if v, ok := soleValue(blocked); ok {
		m.Blocked = v
	}
	if v, ok := soleValue(cancelled); ok {
		m.Cancelled = v
	}
	if v, ok := soleValue(done); ok {
		m.Done = v
	}
	return m
}

// soleValue returns the one value in set, or ("", false) when the set is empty
// or carries more than one distinct value (an ambiguous declaration).
func soleValue(set map[string]struct{}) (string, bool) {
	if len(set) != 1 {
		return "", false
	}
	for v := range set {
		return v, true
	}
	return "", false
}

// boardStatusMap derives the project's work-path status mapping. A failed
// definitions fetch is captured and yields the canonical default so the board
// never breaks on a definitions outage.
func (s *Server) boardStatusMap(ctx context.Context) boardStatusMap {
	defs, err := s.memory.ListAgentDefinitions(ctx)
	if err != nil {
		captureError(err)
		return defaultBoardStatusMap()
	}
	return boardStatusMapFromDefinitions(defs)
}

// boardTypesFromCompiled returns the visible board-enabled object types in
// deterministic (alphabetical) order.
func boardTypesFromCompiled(compiled *CompiledSchemaTypes) []CompiledType {
	if compiled == nil {
		return nil
	}
	var out []CompiledType
	for _, t := range visibleCompiledTypes(compiled.ObjectTypes) {
		if t.BoardEnabled {
			out = append(out, t)
		}
	}
	sortCompiledTypesByName(out)
	return out
}

// boardTabsSignature identifies the rendered tab strip: the selected type and the
// set of board types. A selected-type change, an added type or a removed type
// re-sends the tabs. The per-type counts are deliberately absent (#2000): the
// strip prints no counter, so a count change cannot alter it. The execution
// checklist is absent for the same reason: each tab's href carries the current
// filter, but the strip's own rendered content does not depend on it, and st.query
// is fixed for the connection's life — a filter change is a new page load that
// re-renders the strip from scratch.
func boardTabsSignature(data workData) string {
	var b strings.Builder
	b.WriteString(data.SelectedType)
	b.WriteByte('\x00')
	for _, t := range data.BoardTypes {
		b.WriteString(t.Name)
		b.WriteByte('\x00')
	}
	return b.String()
}

// boardLanesForType returns one type's lane order: its declared allowedStatuses
// (declaration order, de-duplicated), falling back to the canonical order.
func boardLanesForType(t CompiledType) []string {
	var out []string
	seen := make(map[string]bool)
	for _, s := range t.AllowedStatuses {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return append([]string(nil), boardStatusOrder...)
	}
	return out
}

// RuleFor returns the definition's rule for an object type, or nil.
func (w *AgentWorkConfig) RuleFor(objectType string) *AgentObjectRule {
	if w == nil {
		return nil
	}
	for i := range w.ObjectRules {
		if w.ObjectRules[i].ObjectType == objectType {
			return &w.ObjectRules[i]
		}
	}
	return nil
}

// boardUnhealthyAgents returns the agents that are unhealthy — the
// circuit-breaker readout.
//
// A failure count belongs here whatever the trigger type. The readout used to
// list reaction agents only, on the reasoning that a broken reaction agent is
// invisible while a schedule is checked by a human — the opposite is true: a
// scheduled agent fires with nobody asking and, until #1279, its failures never
// even incremented the counter, so four of them failed every tick for a month
// and this banner said nothing. Being *disabled* is only a health signal for a
// reaction agent, where it means the breaker fired rather than an operator
// thinking better of a manual or scheduled one; a disabled agent that is also
// carrying failures is reported either way, because the count is the diagnosis.
func boardUnhealthyAgents(agents []ScheduledAgent) []ScheduledAgent {
	var out []ScheduledAgent
	for _, a := range agents {
		if a.ConsecutiveFailures > 0 || (a.TriggerType == "reaction" && !a.Enabled) {
			out = append(out, a)
		}
	}
	return out
}

// boardStalledQueues returns the queues in the starvation shape — the ones the
// readout turns into a warning. The verdict is the server's (`stalled` on the
// queue read), not a second opinion computed here: the depth query is the one
// place that knows a retry in backoff is not waiting for a worker and that a
// disabled queue's backlog is operator intent. Two definitions would let the
// board warn where the reaper's log stays silent.
func boardStalledQueues(queues []AgentQueueStat) []AgentQueueStat {
	var out []AgentQueueStat
	for _, q := range queues {
		if q.Stalled {
			out = append(out, q)
		}
	}
	return out
}

// boardQueueSignature identified the rendered queue readout, so an unchanged one
// is not re-sent on every board frame. It hashes the rendered label rather than
// the raw counters: `oldestPendingSeconds` advances every second, so hashing it
// would change the signature on every heartbeat and defeat the guard for exactly
// the busy queues that hold the stream open. The label only moves at the
// precision it prints — seconds under a minute, then whole minutes — so the
// signature is stable between the frames a reader would see as identical.
func boardQueueSignature(queues []AgentQueueStat) string {
	var b strings.Builder
	for _, q := range queues {
		b.WriteString(boardQueueLabel(q))
		fmt.Fprintf(&b, "\x00%d\x00%t\n", q.Processing, q.Stalled)
	}
	return b.String()
}

// boardQueueLabel is the depth chip for one queue: how much is waiting and how
// long the oldest has waited. The age is the point — depth alone cannot say
// whether a queue is draining.
func boardQueueLabel(q AgentQueueStat) string {
	if q.Pending == 0 && q.Processing == 0 {
		return q.Queue + " · idle"
	}
	label := q.Queue + " · " + strconv.Itoa(q.Pending) + " waiting"
	if q.Pending > 0 && q.OldestPendingSeconds > 0 {
		label += " " + workWaitLabel(q.OldestPendingSeconds)
	}
	return label
}

// boardQueueIntent tones a queue chip by its shape rather than its depth: waiting
// work with nothing processing is the failure, and any other non-empty queue is
// ordinary traffic.
func boardQueueIntent(q AgentQueueStat) ui.BadgeIntent {
	switch {
	case q.Stalled:
		return ui.BadgeWarning
	case q.Pending > 0:
		return ui.BadgeInfo
	default:
		return ui.BadgeNeutral
	}
}

// boardAllowances maps an object type to the work statuses its type config
// allows a move to. Cards carry their own type's set (data-board-allowed), so the
// drag affordance can leave out a lane the type would refuse instead of offering
// a target that always fails: the lanes are the union of every board-enabled
// type's statuses, while a write is validated against the item's own type.
// Types with no declared set are absent, and their cards stay unconstrained.
type boardAllowances map[string][]string

// boardAllowancesFromCompiled derives the per-type allowed status sets from the
// compiled schema, under the same visibility rule as the lane order (a shadowed
// declaration cannot leak a stale set). It mirrors the write side: only a
// board-enabled type with at least one declared status constrains anything,
// because an unconstrained type accepts any status.
func boardAllowancesFromCompiled(compiled *CompiledSchemaTypes) boardAllowances {
	if compiled == nil {
		return nil
	}
	out := make(boardAllowances, len(compiled.ObjectTypes))
	for _, t := range visibleCompiledTypes(compiled.ObjectTypes) {
		if !t.BoardEnabled || len(t.AllowedStatuses) == 0 {
			continue
		}
		allowed := make([]string, 0, len(t.AllowedStatuses))
		seen := make(map[string]struct{}, len(t.AllowedStatuses))
		for _, s := range t.AllowedStatuses {
			if s == "" {
				continue
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			allowed = append(allowed, s)
		}
		if len(allowed) > 0 {
			out[t.Name] = allowed
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// allowed returns the statuses an object of typeName may be moved to, or nil when
// its type is unconstrained — every lane then offers a move, as before.
func (a boardAllowances) allowed(typeName string) []string {
	if len(a) == 0 {
		return nil
	}
	return a[typeName]
}

// allowedJSON renders the statuses an object of typeName may be moved to as a
// JSON array for the card's data-board-allowed attribute, or "" when its type is
// unconstrained (the attribute is then omitted). JSON rather than a comma list so
// a custom status containing a comma or a space survives the trip.
func (a boardAllowances) allowedJSON(typeName string) string {
	allowed := a.allowed(typeName)
	if len(allowed) == 0 {
		return ""
	}
	raw, err := json.Marshal(allowed)
	if err != nil {
		return ""
	}
	return string(raw)
}

// uiBoardRedirect sends the legacy /board route to the global Work board.
func (s *Server) uiBoardRedirect(c echo.Context) error {
	return c.Redirect(308, "/work/board")
}

// uiWorkBoardPartial renders just the board's swap region. The live stream
// defers a columns frame while a card is being dragged (app.js); when the drag
// ends without a drop, the deferred refresh is replayed through this route so the
// board cannot stay stale after a cancelled drag.
func (s *Server) uiWorkBoardPartial(c echo.Context) error {
	data := workData{Section: workBoardSection}
	errMsg := ""
	if err := s.loadWorkBoard(c.Request().Context(), c, &data); err != nil {
		errMsg = userFacingError(err).Error()
	}
	renderPartial(c.Response().Writer, c.Request(), WorkBoardFrame(data, errMsg))
	return nil
}

// uiWorkBoardMore renders the next fetch window after the reader scrolls a lane
// to its end. It is the board frame plus an out-of-band replacement of the live
// stream element: the stream connected with the previous window and would morph
// the newly loaded items away on its next event, so it is re-pointed at the same
// window the frame now shows (#2004).
func (s *Server) uiWorkBoardMore(c echo.Context) error {
	data := workData{Section: workBoardSection}
	errMsg := ""
	if err := s.loadWorkBoard(c.Request().Context(), c, &data); err != nil {
		errMsg = userFacingError(err).Error()
	}
	renderPartial(c.Response().Writer, c.Request(), WorkBoardMoreFrame(data, errMsg))
	return nil
}

// boardComment is one entry in the merged "Activity" thread: a durable comment
// (Kind == "comment") or a review feedback round (Kind == "feedback").
type boardComment struct {
	Kind      string
	Author    string
	Body      string
	Round     int    // feedback rounds only
	ActorType string // comments only
	CreatedAt string
}

// boardComments merges a work item's durable comments and review feedback
// rounds into one thread sorted by createdAt ascending. Both createdAt values
// are RFC3339 strings, whose lexicographic order equals chronological order.
//
// createdAt is second-precision, so a comment and a feedback round recorded in
// the same second tie. The sort is fully ordered — not merely stable — by falling
// back to (kind, round, author, body), so a tie resolves by the entry's own
// content rather than by which slice it came from; two entries with identical
// content are indistinguishable anyway. "comment" < "feedback" lexicographically,
// so a same-second comment precedes a feedback round.
func boardComments(comments []WorkItemComment, feedback []WorkItemFeedback) []boardComment {
	out := make([]boardComment, 0, len(comments)+len(feedback))
	for _, c := range comments {
		out = append(out, boardComment{Kind: "comment", Author: c.Author, Body: c.Body, ActorType: c.ActorType, CreatedAt: c.CreatedAt})
	}
	for _, f := range feedback {
		out = append(out, boardComment{Kind: "feedback", Author: f.Author, Body: f.Text, Round: f.Round, CreatedAt: f.CreatedAt})
	}
	sort.Slice(out, func(i, j int) bool { return boardCommentLess(out[i], out[j]) })
	return out
}

// boardCommentLess is the merged thread's total order: createdAt first, then
// (kind, round, author, body) so equal-second entries still have one
// deterministic position.
func boardCommentLess(a, b boardComment) bool {
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt < b.CreatedAt
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.Round != b.Round {
		return a.Round < b.Round
	}
	if a.Author != b.Author {
		return a.Author < b.Author
	}
	return a.Body < b.Body
}

// The work board's action routes. They are the preview drawer's status-gated
// actions: the drawer renders them into the preview's actions slot, so their
// response is the refreshed board — the drawer itself closes on a successful
// POST (object-preview.js), leaving the board behind it up to date.

func (s *Server) uiWorkApprove(c echo.Context) error {
	_, err := s.memory.ApproveWorkItem(c.Request().Context(), c.Param("canonicalId"))
	return s.renderWorkBoard(c, err)
}

func (s *Server) uiWorkRequestChanges(c echo.Context) error {
	_, err := s.memory.RequestChangesWorkItem(c.Request().Context(), c.Param("canonicalId"), c.FormValue("feedback"))
	return s.renderWorkBoard(c, err)
}

func (s *Server) uiWorkComment(c echo.Context) error {
	_, err := s.memory.AddWorkComment(c.Request().Context(), c.Param("canonicalId"), c.FormValue("body"))
	return s.renderWorkBoard(c, err)
}

func (s *Server) uiWorkRetry(c echo.Context) error {
	_, err := s.memory.RetryWorkItem(c.Request().Context(), c.Param("canonicalId"))
	if surface := objectWorkSurfaceFromForm(c); surface.Preview {
		return s.renderWorkBlockPreview(c, surface, err)
	}
	if returnTo := safeLocalPath(c.FormValue("return_to")); returnTo != "" {
		if err != nil {
			return redirectWithError(c, returnTo, err)
		}
		return c.Redirect(http.StatusSeeOther, returnTo)
	}
	return s.renderWorkBoard(c, err)
}

// uiWorkContinue resumes a recoverably blocked item (step_limit / budget).
// It is type-asserted like unblock so a backend that does not implement the
// action reports it instead of panicking.
func (s *Server) uiWorkContinue(c echo.Context) error {
	type continuer interface {
		ContinueWorkItem(ctx context.Context, canonicalID string) (*WorkItemAction, error)
	}
	returnTo := safeLocalPath(c.FormValue("return_to"))
	if returnTo == "" {
		returnTo = workBoardReturnPath(c.Request().Form["type"])
	}
	surface := objectWorkSurfaceFromForm(c)
	cont, ok := s.memory.(continuer)
	if !ok {
		err := fmt.Errorf("continue is not supported by this backend")
		if surface.Preview {
			return s.renderWorkBlockPreview(c, surface, err)
		}
		return redirectWithError(c, returnTo, err)
	}
	if _, err := cont.ContinueWorkItem(c.Request().Context(), c.Param("canonicalId")); err != nil {
		if surface.Preview {
			return s.renderWorkBlockPreview(c, surface, err)
		}
		return redirectWithError(c, returnTo, err)
	}
	if surface.Preview {
		return s.renderWorkBlockPreview(c, surface, nil)
	}
	return c.Redirect(http.StatusSeeOther, returnTo)
}

func (s *Server) uiWorkCancel(c echo.Context) error {
	_, err := s.memory.CancelWorkItem(c.Request().Context(), c.Param("canonicalId"))
	return s.renderWorkBoard(c, err)
}

// workActionPath builds an action route for a work item. view is the board's
// view state: the action's response re-renders the board (renderWorkBoard reads
// the request's own query), so the filter has to ride on the action URL or the
// response would widen a filtered board to every type.
func workActionPath(canonicalID, action string, view url.Values) string {
	path := "/work/items/" + url.PathEscape(canonicalID) + "/" + action
	if q := view.Encode(); q != "" {
		return path + "?" + q
	}
	return path
}

// boardAssigneeCandidate is one option in the ticket-style assignee picker.
type boardAssigneeCandidate struct {
	Value     string // the exact assignee value posted to the reassign endpoint
	Label     string // display name
	AvatarURL string // member avatar URL; empty for agents (initials fallback)
	IsAgent   bool   // agents tint secondary; members use their avatar
}

// buildBoardAssigneeCandidates builds the assignee picker options: runtime
// agents by exact Name, then project members by DisplayName (falling back to
// Email). The "Unassigned" (empty) entry is rendered by the picker itself, not
// here.
func buildBoardAssigneeCandidates(agents []ScheduledAgent, members []ProjectMemberDto) []boardAssigneeCandidate {
	out := make([]boardAssigneeCandidate, 0, len(agents)+len(members))
	for _, a := range agents {
		if a.Name == "" {
			continue
		}
		out = append(out, boardAssigneeCandidate{Value: a.Name, Label: a.Name, IsAgent: true})
	}
	for _, m := range members {
		label := m.DisplayName
		if label == "" {
			label = m.Email
		}
		if label == "" {
			continue
		}
		out = append(out, boardAssigneeCandidate{Value: label, Label: label, AvatarURL: m.AvatarURL})
	}
	return out
}

// boardAssigneeCandidates fetches the assignee picker candidates: runtime agents
// and project members. Failures degrade to empty lists so the picker never
// breaks the board.
func (s *Server) boardAssigneeCandidates(ctx context.Context) []boardAssigneeCandidate {
	agents, aerr := s.memory.ListScheduledAgents(ctx)
	if aerr != nil {
		captureError(aerr)
		agents = nil
	}
	members, merr := s.memory.ListMembers(ctx)
	if merr != nil {
		captureError(merr)
		members = nil
	}
	return buildBoardAssigneeCandidates(agents, members)
}

// boardDeliverable is one declared deliverable on a completed run, resolved to
// its graph object when a lookup succeeds. Type/Key come straight from the run
// summary; ObjectID/Resolved are filled by the resolution pass.
type boardDeliverable struct {
	Type     string
	Key      string
	ObjectID string
	Resolved bool
}

// boardDeliverables flattens a work item's runs (newest first, as the server
// returns them) into de-duplicated deliverables, newest declaration first. Each
// run's Summary["deliverables"] is decoded defensively from raw JSON ([]any of
// map[string]any with string type/key); malformed entries are dropped and a
// missing/renamed key is tolerated, so the helper never panics.
func boardDeliverables(runs []WorkItemRun) []boardDeliverable {
	seen := make(map[string]bool)
	var out []boardDeliverable
	for _, run := range runs {
		for _, d := range decodeBoardDeliverables(run.Summary) {
			key := d.Type + "\x00" + d.Key
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, d)
		}
	}
	return out
}

// resolveBoardDeliverables resolves each declared deliverable to its graph
// object. Resolution is best-effort presentation: a lookup failure is captured
// and the deliverable keeps Resolved == false, which renders it as "not found"
// rather than dropping the row.
func (s *Server) resolveBoardDeliverables(ctx context.Context, runs []WorkItemRun) []boardDeliverable {
	deliverables := boardDeliverables(runs)
	for i := range deliverables {
		obj, err := s.memory.LookupGraphObjectByKey(ctx, deliverables[i].Type, deliverables[i].Key)
		if err != nil {
			captureError(err)
			continue
		}
		if obj == nil {
			continue
		}
		deliverables[i].Resolved = true
		deliverables[i].ObjectID = firstNonEmpty(obj.CanonicalID, obj.ID)
	}
	return deliverables
}

// decodeBoardDeliverables decodes one run summary's deliverables array into
// boardDeliverable values, dropping entries that are not {type, key} string
// pairs.
func decodeBoardDeliverables(summary map[string]any) []boardDeliverable {
	raw, ok := summary["deliverables"]
	if !ok {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]boardDeliverable, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		k, _ := m["key"].(string)
		if t == "" || k == "" {
			continue
		}
		out = append(out, boardDeliverable{Type: t, Key: k})
	}
	return out
}

// workRunNeedsAttention reports whether a work item's latest run ended with a
// failure class while nothing is live. It is the board's "this item stopped and
// nobody is on it" predicate; a blocked item keeps its own block panel, and a
// live (including paused/input-required) run is never called attention.
func workRunNeedsAttention(it WorkItem) bool {
	if it.Blocked || it.IsWorking || it.LatestRunFailureClass == "" {
		return false
	}
	switch it.LatestRunStatus {
	case "completed", "failed", "cancelled", "skipped":
		return true
	default:
		return false
	}
}

// workFailureClassLabel humanises a run failure class for the board. Unknown
// values fall through unchanged rather than being hidden.
func workFailureClassLabel(class string) string {
	switch class {
	case "no_artifact":
		return "no artifact"
	case "non_converging":
		return "not converging"
	case "provider_error":
		return "provider error"
	case "step_watchdog":
		return "step watchdog"
	case "server_restarted":
		return "restarted"
	case "step_limit":
		return "step limit"
	case "budget":
		return "budget"
	case "timeout":
		return "timeout"
	case "cancelled":
		return "cancelled"
	case "worker_lost":
		return "worker lost"
	case "superseded":
		return "superseded"
	case "failed":
		return "failed"
	default:
		return class
	}
}

// workAttentionText is the one-line explanation under the class badge.
func workAttentionText(class string) string {
	switch class {
	case "no_artifact":
		return "finished without producing a change"
	case "non_converging":
		return "stopped making progress before finishing"
	case "step_limit":
		return "stopped at its step budget"
	case "budget":
		return "parked by the project spending cap"
	case "timeout":
		return "timed out"
	case "provider_error":
		return "stopped by a provider error"
	case "step_watchdog":
		return "killed by the no-progress watchdog"
	case "server_restarted":
		return "interrupted by a server restart"
	case "cancelled":
		return "cancelled by a person"
	case "worker_lost":
		return "the worker running it disappeared"
	case "superseded":
		return "replaced by a newer run"
	default:
		return "the run ended without finishing"
	}
}

// workAttentionAction is the verb the attention strip offers: a recoverable
// park continues, everything else retries.
func workAttentionAction(it WorkItem) string {
	switch it.LatestRunFailureClass {
	case "step_limit", "budget":
		return "continue"
	default:
		return "retry"
	}
}

// workActionLabel is the display label for an attention action verb.
func workActionLabel(action string) string {
	if action == "continue" {
		return "Continue"
	}
	return "Retry"
}

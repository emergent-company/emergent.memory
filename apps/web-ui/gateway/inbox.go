package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/labstack/echo/v4"
)

// --- Inbox page (web-inbox capability, task 9.x) ---

// activeProjectIDFromContext resolves the request's active project: the
// session's project when a session is attached, else the server's static
// MemoryProjectID (dev/API-key mode).
func activeProjectIDFromContext(ctx context.Context, fallback string) string {
	if sc, ok := sessionContextFrom(ctx); ok && sc.ProjectID != "" {
		return sc.ProjectID
	}
	return fallback
}

// Inbox tab keys. The server's lifecycle buckets (all/important/other/snoozed/
// cleared) are re-framed as the inbox's triage tabs: Primary is the important
// bucket, Other the remainder, Later the snoozed notifications, Cleared the
// cleared ones, and All the server's unfiltered bucket (neither cleared nor
// currently snoozed) — kept so a notification with an unrecognised importance
// can never become unreachable. Unread and Needs action are no longer tabs;
// they are composable chips (see inboxView.Unread / .Action).
const (
	inboxTabAll     = "all"
	inboxTabPrimary = "primary"
	inboxTabOther   = "other"
	inboxTabLater   = "later"
	inboxTabCleared = "cleared"
)

// Retired tab values: "unread" and "action" used to be tabs. A request for one
// redirects to the All tab with the equivalent chip selected, so a bookmark
// keeps its meaning.
const (
	inboxTabUnreadRetired = "unread"
	inboxTabActionRetired = "action"
)

// inboxTabDef is one tab in the inbox tab strip, in display order.
type inboxTabDef struct {
	Key   string
	Label string
	Icon  string
}

// inboxTabDefs is the ordered tab strip (spec: All / Primary / Other / Later /
// Cleared).
var inboxTabDefs = []inboxTabDef{
	{Key: inboxTabAll, Label: "All", Icon: "lucide--inbox"},
	{Key: inboxTabPrimary, Label: "Primary", Icon: "lucide--star"},
	{Key: inboxTabOther, Label: "Other", Icon: "lucide--layers"},
	{Key: inboxTabLater, Label: "Later", Icon: "lucide--alarm-clock"},
	{Key: inboxTabCleared, Label: "Cleared", Icon: "lucide--archive"},
}

// inboxTabFor normalizes a raw tab query value to a current tab key, defaulting
// to all. The retired unread/action values also fall back to all here; the
// handler redirects them to the equivalent chip before this is consulted (see
// inboxRetiredTabRedirect), so this fallback is only a safety net for a value
// that slipped through.
func inboxTabFor(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case inboxTabPrimary:
		return inboxTabPrimary
	case inboxTabOther:
		return inboxTabOther
	case inboxTabLater:
		return inboxTabLater
	case inboxTabCleared:
		return inboxTabCleared
	default:
		return inboxTabAll
	}
}

// inboxRetiredTabFor reports whether a raw tab value is a retired tab and, when
// it is, the equivalent chip state (always on the All tab). ok is false for a
// current or unknown value.
func inboxRetiredTabFor(raw string) (unread, action, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case inboxTabUnreadRetired:
		return true, false, true
	case inboxTabActionRetired:
		return false, true, true
	default:
		return false, false, false
	}
}

// inboxView is the render state for InboxPage.
type inboxView struct {
	// Scope is the resolved view scope in the inbox vocabulary (all|account|
	// project): all is the default "all projects" view, account is the
	// Account-only filter, project is a single selected project (via ?project=
	// or ?scope=project). It is emitted as data-scope so the client streams and
	// counts the view it shows.
	Scope string
	Tab   string
	// Unread and Action are the composable filter chips, each narrowing the
	// active tab's list. Both are URL state so a filtered view can be linked.
	Unread bool
	Action bool
	// Grouping is the bundle grouping mode: inboxGroupingBySubject (default) or
	// inboxGroupingNone.
	Grouping string
	// Notifications is the filtered list for the active scope+tab+chips.
	Notifications []Notification
	// Counts is the per-tab summary for the active scope+project (nil when
	// unavailable).
	Counts *NotificationCounts
	// Project is the active project (nil when none is selected), used to resolve
	// ?scope=project and to include the active project in the filter options.
	Project *Project
	// ProjectNames maps a project id to its display name, for row attribution
	// when the view spans projects (best-effort: an unresolved id renders no
	// chip).
	ProjectNames map[string]string
	// ProjectFilter is the selected project (?project=, or the active project
	// under ?scope=project), validated against the fetched project list; "" means
	// "all projects".
	ProjectFilter string
	// ProjectOptions is the ordered project list the filter offers ("All
	// projects" + the caller's projects).
	ProjectOptions []ProjectRef
	// LoadErr is a real list-load failure (Memory unreachable); empty states are
	// not errors.
	LoadErr  error
	FlashMsg string
	// WarnMsg is the optional warning toast (e.g. a partial merge that left
	// objects on the branch for review).
	WarnMsg  string
	FlashErr error
}

// inboxViewFilter resolves the inbox's effective scope and project from the raw
// request inputs, in the inbox vocabulary (all|account|project) plus a project
// id ("": all projects). It is the single source of truth both the page/list
// builder and the bell use, so the bell can never disagree with the list it
// links to (#1342, #document-lifecycle).
//
// Resolution order (design.md):
//
//   - account scope → Account-only view, never narrowed by a project;
//   - an explicit, validated ?project= → that project;
//   - project scope with no project parameter → the request's active project;
//   - anything else → all projects.
func inboxViewFilter(scope, projectParam string, active *Project) (string, string) {
	switch {
	case scope == inboxScopeAccount:
		return inboxScopeAccount, ""
	case projectParam != "":
		return inboxScopeProject, projectParam
	case scope == inboxScopeProject && active != nil:
		return inboxScopeProject, active.ID
	default:
		return inboxScopeAll, ""
	}
}

// inboxListParams maps the inbox tab and filter chips onto memory's list
// filters. The scope is the upstream scope ("" means "all scopes").
func inboxListParams(scope, projectID, tab string, unread, action bool) NotificationListParams {
	p := NotificationListParams{
		Scope:          scope,
		ProjectID:      projectID,
		UnreadOnly:     unread,
		RequiresAction: action,
	}
	switch tab {
	case inboxTabPrimary:
		p.Tab = "important"
	case inboxTabOther:
		p.Tab = "other"
	case inboxTabLater:
		p.Tab = "snoozed"
	case inboxTabCleared:
		p.Tab = "cleared"
	default:
		p.Tab = "all"
	}
	return p
}

// uiInbox renders the inbox page: filter bar, tab strip, list, and empty states.
//
// A request from the project filter form refreshes only the list region (plus
// the out-of-band tab strip, so counts stay current); the form pushes the URL,
// so the page around the list — and a reload — keep the filter. This reuses the
// same fragment the live inbox uses, so the two can never disagree.
func (s *Server) uiInbox(c echo.Context) error {
	if err := inboxRetiredTabRedirect(c); err != nil {
		return err
	}
	view := s.inboxViewFor(c)
	if targetsResultsRegion(c.Request(), inboxResultsRegion) {
		renderPartial(c.Response().Writer, c.Request(), inboxListPartial(view))
		return nil
	}
	return s.page(c, pageTitle("Inbox"), InboxPage(view))
}

// inboxRetiredTabRedirect redirects a retired ?tab=unread|action value to the
// All tab with the equivalent chip selected, preserving the rest of the query
// string (scope, project, grouping). nil when the tab is current.
func inboxRetiredTabRedirect(c echo.Context) error {
	unread, action, ok := inboxRetiredTabFor(c.QueryParam("tab"))
	if !ok {
		return nil
	}
	q := c.Request().URL.Query()
	q.Del("tab")
	if unread {
		q.Set("unread", "1")
	}
	if action {
		q.Set("action", "1")
	}
	return c.Redirect(http.StatusSeeOther, "/inbox?"+q.Encode())
}

// uiInboxList renders /partial/inbox-list: the fragment the inbox JS swaps into
// #inbox-list on a live event or after an inline action, plus an out-of-band tab
// strip so per-tab counts stay current without replacing the page around them.
//
// It renders from inboxViewFor — the same builder the page uses — so the
// fragment can never disagree with the page it patches.
func (s *Server) uiInboxList(c echo.Context) error {
	renderPartial(c.Response().Writer, c.Request(), inboxListPartial(s.inboxViewFor(c)))
	return nil
}

// inboxViewFor builds the render state for one inbox request (page or list
// fragment): the filter resolution, the active project, the project
// attribution/filter, the filtered list, and per-tab counts. Both render paths
// share it.
func (s *Server) inboxViewFor(c echo.Context) inboxView {
	ctx := c.Request().Context()
	rawScope := notificationScope(c.QueryParam("scope"))
	flashMsg, warnMsg, _ := mergeFlashFromQuery(c)
	view := inboxView{
		Tab:      inboxTabFor(c.QueryParam("tab")),
		Unread:   inboxChipFromQuery(c.QueryParam("unread")),
		Action:   inboxChipFromQuery(c.QueryParam("action")),
		Grouping: inboxGroupingFor(c.QueryParam("grouping")),
		FlashMsg: flashMsg,
		WarnMsg:  warnMsg,
		FlashErr: flashError(c),
	}

	// Resolve the active project (needed by ?scope=project and to include the
	// active project in the filter option list).
	if p, err := s.memory.GetCurrentProject(ctx); err == nil && p != nil {
		view.Project = p
	}

	// Projects for row attribution and the project filter. Every scope renders
	// the filter, so every scope fetches the name map and the option list.
	// Best-effort: a failure leaves an empty name map and option list, so rows
	// render without a chip and the filter offers only "All projects". The list
	// itself must still render.
	projectParam := ""
	if projects, err := s.memory.ListProjects(ctx); err == nil {
		view.ProjectOptions = projects
		view.ProjectNames = make(map[string]string, len(projects))
		for _, p := range projects {
			view.ProjectNames[p.ID] = p.Name
		}
		// Validate ?project= against the fetched list (fail closed: an unknown
		// id is ignored, leaving the view unfiltered).
		if raw := strings.TrimSpace(c.QueryParam("project")); raw != "" {
			for _, p := range projects {
				if p.ID == raw {
					projectParam = raw
					break
				}
			}
		}
	}

	// Resolve the effective scope + project, then ensure the selected project is
	// among the options the filter can render as selected (?scope=project's
	// active project may not be in ListProjects).
	scope, projectID := inboxViewFilter(rawScope, projectParam, view.Project)
	view.Scope = scope
	view.ProjectFilter = projectID
	if projectID != "" {
		view.ProjectOptions = inboxProjectOptionsWith(view.ProjectOptions, projectID, view.Project)
	}

	items, err := s.memory.ListNotifications(ctx, inboxListParams(notificationUpstreamScope(scope), projectID, view.Tab, view.Unread, view.Action))
	if err != nil {
		view.LoadErr = userFacingError(err)
		return view
	}
	if items == nil {
		items = []Notification{}
	}
	view.Notifications = items

	// Counts are best-effort: a counts failure must not fail the list render.
	if counts, cerr := s.memory.NotificationCounts(ctx, notificationUpstreamScope(scope), projectID); cerr != nil {
		captureError(cerr)
	} else {
		view.Counts = counts
	}
	return view
}

// inboxChipFromQuery reads a chip query value: "1" or "true" is on, anything
// else off.
func inboxChipFromQuery(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v == "1" || v == "true"
}

// inboxProjectOptionsWith returns the project option list with projectID
// guaranteed present (using active for its name when the id is not already in
// the list), so the filter can render ?scope=project's active project as the
// selected option.
func inboxProjectOptionsWith(options []ProjectRef, projectID string, active *Project) []ProjectRef {
	for _, p := range options {
		if p.ID == projectID {
			return options
		}
	}
	name := ""
	if active != nil && active.ID == projectID {
		name = active.Name
	}
	return append([]ProjectRef{{ID: projectID, Name: name}}, options...)
}

// uiOrgInbox lands an org-scoped inbox entry point on the org's project inbox.
//
// The inbox is a project-scoped page: its rows deep-link into project routes
// (/chat, /settings/approvals, /documents/…), which the render-time scope
// rewriter prefixes with the page base. An org-only scope carries no project
// ref and the org route tree has no inbox, so /o/{org}/inbox — the topbar
// bell's target while an org page is showing — used to resolve to
// /orgs/{org}/inbox and 404. Resolve the org's default project and redirect
// into its inbox instead, so the bell works from every page; an org with no
// projects returns to the org landing, where one can be created.
func (s *Server) uiOrgInbox(c echo.Context) error {
	orgID, projectID, ok := s.orgInboxTarget(c)
	if !ok {
		return s.scopeNotFound(c)
	}
	if projectID == "" {
		return c.Redirect(http.StatusSeeOther, orgScopeURL(orgID))
	}
	target := projectScopeURL(orgID, projectID) + "/inbox"
	if q := c.Request().URL.RawQuery; q != "" {
		target += "?" + q
	}
	return c.Redirect(http.StatusSeeOther, target)
}

// orgInboxTarget resolves the org an org-scoped inbox request names and the
// project it should land on. The org ref is validated against the caller's
// access tree (a legacy, unscoped /orgs/{id}/inbox request never passed
// through applyScope); ok=false is the same fail-closed 404 an unknown scope
// gets. A project id of "" means the org exposes no projects to the caller.
func (s *Server) orgInboxTarget(c echo.Context) (orgID, projectID string, ok bool) {
	tree, err := s.orgAccessTree(c)
	if err != nil {
		captureError(err)
		return "", "", false
	}
	orgID, _, ok = resolveScopeRefs(tree, c.Param("id"), "")
	if !ok {
		return "", "", false
	}
	var recent []string
	if claims, has := s.readRecentProjects(c); has {
		if sc, hasSession := sessionContextFrom(c.Request().Context()); hasSession {
			recent = claims.Recent[sc.Sub]
		}
	}
	return orgID, orgInboxProject(tree, recent, orgID), true
}

// orgInboxProject picks the project an org-scoped inbox lands on: the caller's
// most recently used project that belongs to orgID (skipping recents from other
// orgs and stale ids), else the org's first project in access-tree order. ""
// when the org exposes no projects. Kept pure so the ordering rule is testable
// without an HTTP round trip.
func orgInboxProject(tree []OrgWithProjectsDto, recent []string, orgID string) string {
	var projects []ProjectAccessDto
	for _, o := range tree {
		if o.ID == orgID {
			projects = o.Projects
			break
		}
	}
	if len(projects) == 0 {
		return ""
	}
	for _, id := range recent {
		for _, p := range projects {
			if p.ID == id {
				return p.ID
			}
		}
	}
	return projects[0].ID
}

// inboxBellScope resolves the inbox scope a request is displaying, so the bell
// can count exactly the inbox it links to. Only the inbox route carries a
// filter; every other page defaults to the all-projects inbox — the one the bell
// lands on. The resolution reuses inboxViewFilter so the bell and the list can
// never disagree: a project filter (?project= or ?scope=project) narrows the
// bell to that project, and Account-only narrows it to account.
//
// Two regressions live in this function's history. #1342: the bell summed the
// account and project scopes while the inbox listed only one, so a user with 9
// project unread and 2 account unread saw a bell of 11 over an inbox of 2.
// #document-lifecycle: the default scope was account, so project activity (a
// document uploaded by a teammate) never ticked the bell on any other page.
// Both are fixed by the same invariant — the bell counts the scope the inbox
// lists, and the default inbox now lists everything.
func (s *Server) inboxBellScope(c echo.Context) (scope, projectID string) {
	rawScope := inboxScopeAll
	projectParam := ""
	if c.Path() == "/inbox" {
		rawScope = notificationScope(c.QueryParam("scope"))
		projectParam = c.QueryParam("project")
	}
	// The bell counts the view it links to, so it must resolve the project the
	// same way the page does — including validating ?project= against the
	// caller's projects. A failure to validate degrades to "all projects", the
	// same fail-closed the page applies.
	if projectParam != "" {
		if projects, err := s.memory.ListProjects(c.Request().Context()); err == nil {
			valid := false
			for _, p := range projects {
				if p.ID == projectParam {
					valid = true
					break
				}
			}
			if !valid {
				projectParam = ""
			}
		}
	}
	var active *Project
	if rawScope == inboxScopeProject {
		// The bell resolves the project cheaply from context (session project or
		// the static deployment project) rather than a GetCurrentProject round
		// trip: it renders on every page, and it only needs the id to count. The
		// page resolves the same id through GetCurrentProject for its name, so
		// the two agree whenever a project is actually selected.
		if id := activeProjectIDFromContext(c.Request().Context(), s.cfg.MemoryProjectID); id != "" {
			active = &Project{ID: id}
		}
	}
	scope, projectID = inboxViewFilter(rawScope, projectParam, active)
	return scope, projectID
}

// notificationUnread returns the bell's unread count for one inbox scope: the
// number of unread rows the inbox list for that scope will show. It is the ONLY
// number the bell renders, so the badge can never disagree with the list it
// links to. Best-effort — any failure degrades to 0 so a counts hiccup never
// blocks a page render. Project scope with no resolvable project has no inbox
// to list, so it counts as zero rather than falling back to every project.
func (s *Server) notificationUnread(ctx context.Context, scope, projectID string) int {
	if scope == inboxScopeProject && projectID == "" {
		return 0
	}
	c, err := s.memory.NotificationCounts(ctx, notificationUpstreamScope(scope), projectID)
	if err != nil || c == nil {
		return 0
	}
	return c.Unread
}

// inboxHref builds an inbox URL carrying the full filter state: tab, the
// unread/action chips, the grouping mode, the account-only scope and the project
// filter. A value that equals its default (all tab, chip off, by-subject
// grouping, no project) drops its parameter so a clean URL stays clean.
func inboxHref(tab string, unread, action bool, grouping, scope, project string) string {
	q := url.Values{}
	if tab != "" && tab != inboxTabAll {
		q.Set("tab", tab)
	}
	if unread {
		q.Set("unread", "1")
	}
	if action {
		q.Set("action", "1")
	}
	if grouping != "" && grouping != inboxGroupingBySubject {
		q.Set("grouping", grouping)
	}
	if scope == inboxScopeAccount {
		q.Set("scope", "account")
	}
	if project != "" {
		q.Set("project", project)
	}
	if len(q) == 0 {
		return "/inbox"
	}
	return "/inbox?" + q.Encode()
}

// inboxTabHref builds a tab-strip link: it changes only the tab, preserving the
// chips, grouping and project filter.
func inboxTabHref(d inboxView, tab string) string {
	return inboxHref(tab, d.Unread, d.Action, d.Grouping, d.Scope, d.ProjectFilter)
}

// inboxUnreadHref toggles the Unread chip, preserving everything else.
func inboxUnreadHref(d inboxView) string {
	return inboxHref(d.Tab, !d.Unread, d.Action, d.Grouping, d.Scope, d.ProjectFilter)
}

// inboxActionHref toggles the Needs action chip, preserving everything else.
func inboxActionHref(d inboxView) string {
	return inboxHref(d.Tab, d.Unread, !d.Action, d.Grouping, d.Scope, d.ProjectFilter)
}

// inboxAccountOnlyHref toggles the Account-only filter, preserving everything
// else.
func inboxAccountOnlyHref(d inboxView) string {
	scope := d.Scope
	if scope == inboxScopeAccount {
		scope = inboxScopeAll
	} else {
		scope = inboxScopeAccount
	}
	return inboxHref(d.Tab, d.Unread, d.Action, d.Grouping, scope, d.ProjectFilter)
}

// inboxGroupingHref changes the grouping mode, preserving everything else.
func inboxGroupingHref(d inboxView, grouping string) string {
	return inboxHref(d.Tab, d.Unread, d.Action, grouping, d.Scope, d.ProjectFilter)
}

// inboxUnreadCount returns the view-wide unread count for the Unread chip (0
// when counts are unavailable).
func (v inboxView) inboxUnreadCount() int {
	if v.Counts == nil {
		return 0
	}
	return v.Counts.Unread
}

// inboxActionCount returns the view-wide action-required count for the Needs
// action chip (0 when counts are unavailable).
func (v inboxView) inboxActionCount() int {
	if v.Counts == nil {
		return 0
	}
	return v.Counts.RequiresAction
}

// --- Notification preferences page (project-inbox opt-in, task 9.3) ---

// notificationPrefsView is the render state for NotificationPreferencesPage.
type notificationPrefsView struct {
	// Project is the active project whose preferences are being managed (nil
	// when no project is selected).
	Project     *Project
	Preferences []NotificationPreference
	LoadErr     error
	FlashMsg    string
	FlashErr    error
}

// uiNotificationPreferences renders the project-event opt-in page reachable
// from the Project inbox. Preferences are project-scoped: the page resolves the
// active project and reads that project's effective preferences.
func (s *Server) uiNotificationPreferences(c echo.Context) error {
	ctx := c.Request().Context()
	view := notificationPrefsView{
		FlashMsg: flashFromQuery(c, []flashParam{{key: "saved", msg: "Notification preferences saved."}}),
		FlashErr: flashError(c),
	}
	if p, err := s.memory.GetCurrentProject(ctx); err == nil && p != nil {
		view.Project = p
	}
	if view.Project == nil {
		// No active project: nothing to scope preferences to. Render the
		// select-a-project empty state instead of an inert global toggle list.
		return s.page(c, pageTitle("Notification settings"), NotificationPreferencesPage(view))
	}
	prefs, err := s.memory.ListNotificationPreferences(ctx, view.Project.ID)
	if err != nil {
		view.LoadErr = userFacingError(err)
		return s.page(c, pageTitle("Notification settings"), NotificationPreferencesPage(view))
	}
	sort.SliceStable(prefs, func(i, j int) bool { return prefs[i].Label < prefs[j].Label })
	view.Preferences = prefs
	return s.page(c, pageTitle("Notification settings"), NotificationPreferencesPage(view))
}

// uiNotificationPreferencesSave persists every submitted toggle and redirects
// back to the page (PRG). Each project-event key is submitted as
// "pref_<eventKey>" → "on"|"off"; required keys are never toggled off.
func (s *Server) uiNotificationPreferencesSave(c echo.Context) error {
	ctx := c.Request().Context()
	form, err := c.FormParams()
	if err != nil {
		return redirectWithError(c, "/inbox/preferences", err)
	}
	// Preferences are project-scoped. Prefer the project carried by the form;
	// fall back to the active project so a direct POST still resolves.
	projectID := strings.TrimSpace(form.Get("project_id"))
	if projectID == "" {
		if p, perr := s.memory.GetCurrentProject(ctx); perr == nil && p != nil {
			projectID = p.ID
		}
	}
	if projectID == "" {
		return redirectWithError(c, "/inbox/preferences", errors.New("no active project selected"))
	}
	keys := make([]string, 0, len(form))
	for k := range form {
		if key, ok := strings.CutPrefix(k, "pref_"); ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		enabled := form.Get("pref_"+key) != ""
		if err := s.memory.SetNotificationPreference(ctx, projectID, key, "in_app", enabled); err != nil {
			return redirectWithError(c, "/inbox/preferences", err)
		}
	}
	return c.Redirect(http.StatusSeeOther, "/inbox/preferences?saved=1")
}

// --- extraction review merge (inbox CTA, task: extraction review UI) ---

// uiInboxMergePreview renders the merge preview modal for a review-ready inbox
// notification: the server's predicted split before the user confirms. The
// document and job ids come from the notification's details payload and travel
// on the lazy preview URL. It shares mergePreviewModal with the document flow.
func (s *Server) uiInboxMergePreview(c echo.Context) error {
	ctx := c.Request().Context()
	documentID := strings.TrimSpace(c.QueryParam("document"))
	jobID := strings.TrimSpace(c.QueryParam("job"))
	actionURL := inboxMergeActionURL(documentID, jobID)

	job, err := s.findExtractionJob(ctx, documentID, jobID)
	if err != nil {
		renderPartial(c.Response().Writer, c.Request(), mergePreviewModal(actionURL, nil, nil, userFacingError(err)))
		return nil
	}
	branchID, _, ok := s.extractionJobBranch(ctx, job)
	if !ok {
		renderPartial(c.Response().Writer, c.Request(), mergePreviewModal(actionURL, nil, nil, fmt.Errorf("this extraction has no staging branch to merge")))
		return nil
	}
	res, err := s.memory.PreviewMergeBranch(ctx, branchID, "partial")
	if err != nil {
		renderPartial(c.Response().Writer, c.Request(), mergePreviewModal(actionURL, nil, nil, userFacingError(err)))
		return nil
	}
	renderPartial(c.Response().Writer, c.Request(), mergePreviewModal(actionURL, res, s.resolveMergePreviewItems(ctx, branchID, res), nil))
	return nil
}

// uiInboxMerge merges the staging branch of a review-ready notification's
// extraction job, resolves the branch's review-ready notifications, and
// PRG-redirects to the inbox with the truthful result query (?merged=N, plus
// ?review=M when the merge was partial).
func (s *Server) uiInboxMerge(c echo.Context) error {
	ctx := c.Request().Context()
	documentID := strings.TrimSpace(c.QueryParam("document"))
	jobID := strings.TrimSpace(c.QueryParam("job"))

	res, branchID, err := s.mergeExtractionBranch(ctx, documentID, jobID)
	if err != nil {
		return redirectWithError(c, "/inbox", err)
	}
	// Resolve the branch's review-ready notifications only when the merge closed
	// the branch (nothing left for review, no conflicts) — the same predicate the
	// server uses to stamp merged_at. On a partial merge the branch stays open
	// with objects still to review, so the reminder must stay actionable and the
	// user retries after handling the conflicts. Best-effort: a resolve failure
	// must not hide the merge result.
	if res != nil && res.LeftForReviewCount == 0 && res.ConflictCount == 0 {
		if err := s.memory.ResolveNotificationsForResource(ctx, "graph_branch", branchID); err != nil {
			captureError(err)
		}
	}
	redirectAfterMutation(c, "/inbox"+mergeResultQuery(res, ""))
	return nil
}

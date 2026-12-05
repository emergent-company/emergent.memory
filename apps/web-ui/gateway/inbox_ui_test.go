package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/emergent-company/go-daisy/components/layout"
	"github.com/labstack/echo/v4"
)

// --- Inbox page render tests (task 9.x) ---

// TestInboxRendersTitledDateSections pins the date grouping end to end: rows on
// two different days render as two data-inbox-section sections, each one opening
// with an <h2> that carries that period's header before the rows under it, so a
// regression that drops the header cannot pass on structure alone.
func TestInboxRendersTitledDateSections(t *testing.T) {
	now := time.Now()
	today := now.UTC().Format(time.RFC3339)
	older := now.AddDate(0, 0, -2).UTC().Format(time.RFC3339)
	html := renderHTML(t, InboxPage(inboxView{
		Scope: inboxScopeAll, Tab: inboxTabAll,
		Notifications: []Notification{
			{ID: "n-today", Title: "Today row", CreatedAt: today, Read: true},
			{ID: "n-older", Title: "Older row", CreatedAt: older, Read: true},
		},
	}))

	if got := strings.Count(html, "data-inbox-section"); got != 2 {
		t.Fatalf("got %d date sections, want 2", got)
	}
	todayHeader := ">" + inboxPeriod(today, time.Now()) + "<"
	olderHeader := ">" + inboxPeriod(older, time.Now()) + "<"
	if !strings.Contains(html, todayHeader) {
		t.Errorf("section header %q missing from the rendered inbox", todayHeader)
	}
	if !strings.Contains(html, olderHeader) {
		t.Errorf("section header %q missing from the rendered inbox", olderHeader)
	}
	if at, row := strings.Index(html, todayHeader), strings.Index(html, `id="notification-n-today"`); at < 0 || row < 0 || at > row {
		t.Errorf("the Today header must render before its rows (header at %d, row at %d)", at, row)
	}
}

func TestInboxPageAccountEmpty(t *testing.T) {
	html := renderHTML(t, InboxPage(inboxView{Scope: "account", Tab: "all", Notifications: []Notification{}}))
	for _, want := range []string{
		"data-inbox-page",
		`data-scope="account"`,
		`data-tab="all"`,
		// The triage tab strip (Unread/Action are chips now, not tabs).
		`data-inbox-tab="all"`,
		`data-inbox-tab="primary"`,
		`data-inbox-tab="other"`,
		`data-inbox-tab="later"`,
		`data-inbox-tab="cleared"`,
		// The composable filter chips.
		`data-inbox-unread`,
		`data-inbox-action-chip`,
		`data-inbox-account`,
		"All caught up",
		"Mark all read",
		"data-inbox-action=\"mark-all-read\"",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("account empty inbox missing %q", want)
		}
	}
}

// TestInboxPageEverything is the document-lifecycle scope regression: the
// default view lists account and project rows together, offers the scope switch
// with Everything first, keeps the project filter (it spans projects), and
// attributes each row to its project.
func TestInboxPageEverything(t *testing.T) {
	d := inboxView{
		Scope:          "all",
		Tab:            "all",
		ProjectNames:   map[string]string{"p1": "Acme"},
		ProjectOptions: []ProjectRef{{ID: "p1", Name: "Acme"}},
		Counts:         &NotificationCounts{All: 1, Unread: 1},
		Notifications:  []Notification{{ID: "n1", ProjectID: "p1", Title: "New document uploaded", Category: "documents", Scope: "project"}},
	}
	html := renderHTML(t, InboxPage(d))
	for _, want := range []string{
		`data-scope="all"`,
		// The filter spans projects in this scope.
		`data-inbox-project-filter`,
		// The row is attributed to its project and uses the documents icon.
		"Acme",
		"lucide--file-text",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("everything inbox missing %q", want)
		}
	}
	if strings.Contains(html, "No project selected") {
		t.Error("the Everything scope must list rows even when no project is active")
	}
}

// TestInboxPageProjectNoProject was the "No project selected" state, which is
// removed: a project scope with no resolvable project now degrades to the
// all-projects view (see TestInboxViewFilter) rather than rendering a
// select-a-project empty state, so there is no such state left to render.

func TestInboxPageProjectOptInEmpty(t *testing.T) {
	d := inboxView{
		Scope:         "project",
		Tab:           "all",
		Project:       &Project{ID: "p1", Name: "Acme"},
		ProjectFilter: "p1",
		Counts:        &NotificationCounts{All: 0},
		Notifications: []Notification{},
	}
	html := renderHTML(t, InboxPage(d))
	if !strings.Contains(html, "No project activity yet") {
		t.Error("empty project inbox with no delivered items must point at the opt-in preferences")
	}
	if !strings.Contains(html, `href="/inbox/preferences"`) {
		t.Error("opt-in empty state must link to the preferences page")
	}
	if !strings.Contains(html, `data-project-id="p1"`) {
		t.Error("project inbox must expose the active project id for the stream")
	}
}

func TestNotificationPreferencesPageProjectScoped(t *testing.T) {
	d := notificationPrefsView{
		Project:     &Project{ID: "p1", Name: "Acme"},
		Preferences: []NotificationPreference{{EventKey: "comment.reply", Enabled: true}},
	}
	html := renderHTML(t, NotificationPreferencesPage(d))
	if !strings.Contains(html, `name="project_id"`) || !strings.Contains(html, `value="p1"`) {
		t.Error("preferences form must carry the scoped project id")
	}
	if !strings.Contains(html, `name="pref_comment.reply"`) {
		t.Error("preferences form must render the event toggle")
	}
}

func TestNotificationPreferencesPageNoProject(t *testing.T) {
	html := renderHTML(t, NotificationPreferencesPage(notificationPrefsView{}))
	if !strings.Contains(html, "No project selected") {
		t.Error("preferences page with no active project must render the select-a-project empty state")
	}
	if strings.Contains(html, `name="project_id"`) {
		t.Error("preferences page with no active project must not render a form")
	}
}

func TestInboxPageProjectGenericEmpty(t *testing.T) {
	d := inboxView{
		Scope: "project", Tab: "cleared", Project: &Project{ID: "p1", Name: "Acme"},
		Counts: &NotificationCounts{All: 4, Cleared: 0}, Notifications: []Notification{},
	}
	html := renderHTML(t, InboxPage(d))
	if strings.Contains(html, "No project activity yet") {
		t.Error("a non-empty project inbox with an empty tab must not show the opt-in empty state")
	}
	if !strings.Contains(html, "Nothing has been cleared yet") {
		t.Errorf("cleared tab empty copy missing")
	}
}

func TestInboxPageActionableRow(t *testing.T) {
	n := Notification{
		ID: "n1", Scope: "project", Title: "Invitation to Acme", Message: "You're invited",
		RequiresAction: true, Read: false,
		Actions:   []NotificationAction{{Label: "Accept", Value: "accept"}, {Label: "Decline", Value: "decline"}},
		CreatedAt: "2026-09-20T10:00:00Z",
	}
	html := renderHTML(t, InboxPage(inboxView{
		Scope: "project", Tab: "all", Project: &Project{ID: "p1"},
		Notifications: []Notification{n},
	}))
	for _, want := range []string{
		`data-notification-id="n1"`,
		`data-notification-unread="true"`,
		`data-notif-action="resolve"`,
		`data-notif-verb="accept"`,
		`data-notif-verb="decline"`,
		"Accept",
		"Decline",
		"Action",
		"New",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("actionable row missing %q", want)
		}
	}
}

// TestInboxPageActionableRowDeepLink is the #1362 regression: an agent question
// that needs input must be clickable through to where it can be answered and
// must carry the notification id so the client marks it read on click.
func TestInboxPageActionableRowDeepLink(t *testing.T) {
	n := Notification{
		ID: "n-input", Scope: "project", Title: "Agent needs your input", Message: "Which fruit?",
		RequiresAction: true, Read: false,
		ActionURL: "/chat?c=conv-1", ActionLabel: "Review",
		CreatedAt: "2026-09-30T21:19:00Z",
	}
	html := renderHTML(t, InboxPage(inboxView{
		Scope: "project", Tab: "all", Project: &Project{ID: "p1"},
		Notifications: []Notification{n},
	}))
	for _, want := range []string{
		`data-notification-open`,
		`href="/chat?c=conv-1"`,
		`data-notif-id="n-input"`,
		"Agent needs your input",
		"Which fruit?",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("actionable deep-linked row missing %q", want)
		}
	}
	if strings.Count(html, "data-notification-open") != 1 {
		t.Errorf("row must expose exactly one open target, got %d", strings.Count(html, "data-notification-open"))
	}
	if !strings.Contains(html, `data-notif-action="read"`) {
		t.Error("row must keep the explicit mark-read control")
	}
}

// TestRenderInboxRowsUseLinkRow pins #756: inbox rows are components.LinkRow —
// one anchor over the leading tile, title and metadata line — rather than a
// hand-rolled row whose body anchor wrapped the badges, the message and the
// action cluster. Everything interactive stays outside that anchor (the trailing
// control cluster) and everything supplementary rides in the Details band, so
// no button or second link nests in the link. The row root keeps the hooks
// inbox.js reconciles on (id, data-notification-id, data-notification-unread)
// and data-href, so a tap anywhere on the row still opens the notification.
//
// The second fixture carries no ActionURL: it renders the same row with no
// anchor and no chevron, because there is nothing to open.
func TestRenderInboxRowsUseLinkRow(t *testing.T) {
	opened := Notification{
		ID: "n-open", Scope: "project", ProjectID: "p1", Category: "question",
		Title: "Agent needs your input", Message: "Which fruit?",
		RequiresAction: true, Read: false,
		ActionURL: "/chat?c=conv-1", ActionLabel: "Review",
		Actions:   []NotificationAction{{Label: "Accept", Value: "accept"}},
		CreatedAt: "2026-09-20T10:00:00Z",
	}
	untargeted := Notification{
		ID: "n-plain", Scope: "project", ProjectID: "p1", Category: "permission",
		Title: "Role changed", Message: "You are now an admin", Read: true,
		CreatedAt: "2026-09-21T10:00:00Z",
	}
	markup := renderHTML(t, InboxPage(inboxView{
		Scope: "all", Tab: "all",
		ProjectNames:  map[string]string{"p1": "Acme"},
		Notifications: []Notification{opened, untargeted},
	}))

	// The conversion must not reintroduce an anchor inside an anchor or a form
	// or button inside a link.
	assertNoNestedAnchors(t, markup)

	listAt := strings.Index(markup, `data-inbox-list`)
	if listAt < 0 {
		t.Fatal("inbox list not rendered")
	}
	region := markup[listAt:]

	// --- the row that opens something -------------------------------------
	row := inboxRowSlice(t, region, opened.ID, untargeted.ID)
	for _, want := range []string{
		`id="notification-n-open"`,
		`data-notification-id="n-open"`,
		`data-notification-unread="true"`,
		`data-href="/chat?c=conv-1"`,
		`data-notif-action="read"`,
		`data-notif-action="resolve"`,
		`data-notif-verb="accept"`,
		">New<",
		"Action",
		"Acme",
		"Which fruit?",
	} {
		if !strings.Contains(row, want) {
			t.Errorf("openable row missing %q:\n%s", want, row)
		}
	}
	if got := strings.Count(row, "<a "); got != 1 {
		t.Errorf("openable row renders %d anchors, want 1 (LinkRow's)", got)
	}
	if got := strings.Count(row, "lucide--chevron-right"); got != 1 {
		t.Errorf("openable row renders %d chevrons, want 1", got)
	}

	anchor := anchorSegment(t, row)
	for _, want := range []string{
		`href="/chat?c=conv-1"`,
		`data-notification-open`,
		`data-notif-id="n-open"`,
		opened.Title,
		notificationActivity(opened),
	} {
		if !strings.Contains(anchor, want) {
			t.Errorf("row anchor missing %q:\n%s", want, anchor)
		}
	}
	// The anchor covers the title block and its state markers (project chip,
	// New/Action badges) — all inert, so no nesting is introduced. The action
	// cluster, the forms and the message render outside it.
	for _, unwanted := range []string{
		`data-notif-action=`,
		`data-notif-verb=`,
		"<button",
		"<form",
		"Which fruit?",
	} {
		if strings.Contains(anchor, unwanted) {
			t.Errorf("anchor contains %q; only the leading/title/meta block may be inside the row link:\n%s", unwanted, anchor)
		}
	}

	// --- the row with nothing to open -------------------------------------
	plain := inboxRowSlice(t, region, untargeted.ID, "")
	for _, want := range []string{
		`id="notification-n-plain"`,
		`data-notification-id="n-plain"`,
		`data-notification-unread="false"`,
		`data-notif-action="unread"`,
		untargeted.Title,
		notificationActivity(untargeted),
		untargeted.Message,
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("untargeted row missing %q:\n%s", want, plain)
		}
	}
	for _, unwanted := range []string{`<a `, "data-href=", "data-notification-open", "lucide--chevron-right"} {
		if strings.Contains(plain, unwanted) {
			t.Errorf("untargeted row renders %q; a row with no navigation target must not advertise one:\n%s", unwanted, plain)
		}
	}
}

// TestInboxRowWithoutDetailsOmitsBand pins that a read notification with nothing
// to add — no message — is not given the message band, which would otherwise
// leave an empty strip under the row.
func TestInboxRowWithoutDetailsOmitsBand(t *testing.T) {
	bare := Notification{
		ID: "n-bare", Scope: "account", Category: "system", Title: "Signed in",
		Read: true, CreatedAt: "2026-09-22T10:00:00Z",
	}
	withBody := Notification{
		ID: "n-body", Scope: "account", Category: "system", Title: "Signed in",
		Message: "From a new device", Read: true, CreatedAt: "2026-09-23T10:00:00Z",
	}
	markup := renderHTML(t, InboxPage(inboxView{
		Scope: "account", Tab: "all", Notifications: []Notification{bare, withBody},
	}))

	listed := markup[strings.Index(markup, "data-inbox-list"):]
	if row := inboxRowSlice(t, listed, bare.ID, withBody.ID); strings.Contains(row, "pl-[3.25rem]") {
		t.Errorf("row with no details content still rendered the message band:\n%s", row)
	}
	row := inboxRowSlice(t, listed, withBody.ID, "")
	if !strings.Contains(row, "pl-[3.25rem]") || !strings.Contains(row, withBody.Message) {
		t.Errorf("row with a message lost its message band:\n%s", row)
	}
}

// inboxRowSlice returns the markup of one row, from its root start tag through
// the start of the next row (or the end of the region). Rows are siblings, so
// the next row's id marker is the boundary. The slice starts at the row root's
// `<`: templ spreads an attribute map in map order, so the id is not reliably
// the first attribute on the tag.
func inboxRowSlice(t *testing.T, region, id, nextID string) string {
	t.Helper()
	marker := `id="notification-` + id + `"`
	at := strings.Index(region, marker)
	if at < 0 {
		t.Fatalf("row %q not rendered", id)
	}
	rest := region[strings.LastIndex(region[:at], "<"):]
	if nextID != "" {
		if next := strings.Index(rest, `id="notification-`+nextID+`"`); next >= 0 {
			rest = rest[:strings.LastIndex(rest[:next], "<")]
		}
	}
	return rest
}

// anchorSegment returns the markup of the region's first anchor, opening tag
// through closing tag, so an assertion about what a row link contains cannot be
// satisfied by a sibling element that happens to carry the same attribute.
func anchorSegment(t *testing.T, markup string) string {
	t.Helper()
	open := strings.Index(markup, "<a ")
	if open < 0 {
		t.Fatalf("no anchor in %s", markup)
	}
	end := strings.Index(markup[open:], "</a>")
	if end < 0 {
		t.Fatalf("anchor never closes in %s", markup)
	}
	return markup[open : open+end+len("</a>")]
}

func TestInboxPageNonActionableOpenLink(t *testing.T) {
	n := Notification{
		ID: "n2", Scope: "account", Title: "Role changed", Read: true,
		ActionURL: "/settings/members", ActionLabel: "View members",
	}
	html := renderHTML(t, InboxPage(inboxView{Scope: "account", Tab: "all", Notifications: []Notification{n}}))
	if !strings.Contains(html, "data-notification-open") {
		t.Error("non-actionable notification with a target must render an open link")
	}
	if !strings.Contains(html, `href="/settings/members"`) {
		t.Error("open link must use the notification's action URL")
	}
	if strings.Contains(html, `data-notif-action="resolve"`) {
		t.Error("non-actionable notification must not render resolve buttons")
	}
	if strings.Contains(html, ">New<") {
		t.Error("read notification must not render the New badge")
	}
}

func TestInboxPageTabsAndCounts(t *testing.T) {
	d := inboxView{
		Scope: "account", Tab: "all",
		Counts:        &NotificationCounts{All: 5, Unread: 2, Snoozed: 1, Cleared: 3, RequiresAction: 1},
		Notifications: []Notification{{ID: "n1", Title: "x", Read: true}},
	}
	html := renderHTML(t, InboxPage(d))
	for _, want := range []string{">5<", ">2<", ">1<", ">3<"} {
		if !strings.Contains(html, want) {
			t.Errorf("tab counts missing badge %q", want)
		}
	}
}

// TestInboxPageProjectChip asserts account-scope rows attribute their
// originating project when the id resolves, and omit the chip otherwise; the
// project scope never renders the chip (its scope switch already names the
// project).
func TestInboxPageProjectChip(t *testing.T) {
	account := inboxView{
		Scope:        "account",
		Tab:          "all",
		ProjectNames: map[string]string{"p1": "Acme"},
		Notifications: []Notification{
			{ID: "n1", Scope: "account", ProjectID: "p1", Title: "Added to project"},
			{ID: "n2", Scope: "account", ProjectID: "ghost", Title: "Unknown project"},
		},
	}
	html := renderHTML(t, InboxPage(account))
	if !strings.Contains(html, "Acme") {
		t.Error("account row with a resolvable project id must render a project chip")
	}
	if strings.Count(html, "Acme") != 1 {
		t.Errorf("project chip must render exactly once, got %d", strings.Count(html, "Acme"))
	}

	projectScope := inboxView{
		Scope: "project", Tab: "all",
		Project:       &Project{ID: "p1", Name: "Acme"},
		ProjectFilter: "p1",
		ProjectNames:  map[string]string{"p1": "Acme"},
		Notifications: []Notification{{ID: "n1", Scope: "project", ProjectID: "p1", Title: "Added to project"}},
	}
	if got := renderHTML(t, InboxPage(projectScope)); strings.Contains(got, "Acme") {
		t.Error("project scope must not repeat the project label as a chip")
	}
}

// TestInboxPageProjectFilter asserts every scope renders the project filter (it
// spans projects), and that the account-only scope disables it — the filter is
// inert there — while the single-project scope leaves it enabled.
func TestInboxPageProjectFilter(t *testing.T) {
	account := inboxView{
		Scope:          "account",
		Tab:            "all",
		ProjectFilter:  "p1",
		ProjectOptions: []ProjectRef{{ID: "p1", Name: "Acme"}, {ID: "p2", Name: "Globex"}},
		Notifications:  []Notification{},
	}
	html := renderHTML(t, InboxPage(account))
	for _, want := range []string{
		"data-inbox-project-filter",
		`name="project"`,
		">All projects<",
		">Acme<",
		">Globex<",
		`value="p1"`,
		`Filter by project" disabled`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("account inbox filter missing %q", want)
		}
	}

	projectScope := inboxView{
		Scope: "project", Tab: "all",
		Project:        &Project{ID: "p1", Name: "Acme"},
		ProjectFilter:  "p1",
		ProjectOptions: []ProjectRef{{ID: "p1", Name: "Acme"}},
		Notifications:  []Notification{},
	}
	got := renderHTML(t, InboxPage(projectScope))
	if !strings.Contains(got, "data-inbox-project-filter") {
		t.Error("project scope must render the project filter")
	}
	if strings.Contains(got, `Filter by project" disabled`) {
		t.Error("project scope must leave the project filter enabled")
	}
}

// --- Bell render tests (task 8.1) ---

func TestNotificationsBellCount(t *testing.T) {
	html := renderHTML(t, notificationsBell(3))
	for _, want := range []string{
		`data-testid="notifications-bell"`,
		`data-notifications-bell`,
		`data-unread="3"`,
		`data-notifications-badge`,
		`href="/inbox"`,
		">3<",
		"Inbox, 3 unread",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("bell with count missing %q", want)
		}
	}
}

func TestNotificationsBellNoCount(t *testing.T) {
	html := renderHTML(t, notificationsBell(0))
	if strings.Contains(html, "data-notifications-badge") {
		t.Error("zero unread must not render an indicator badge")
	}
	if !strings.Contains(html, `data-testid="notifications-bell"`) || !strings.Contains(html, `href="/inbox"`) {
		t.Error("bell must still render (and link to /inbox) with zero unread")
	}
}

func TestNotificationsBellCapsAtNinePlus(t *testing.T) {
	html := renderHTML(t, notificationsBell(42))
	if !strings.Contains(html, ">9+<") {
		t.Errorf("large unread counts must cap at 9+, got %s", html)
	}
}

// TestAppShellRendersBell asserts the unread count threads into the shell's
// navbar bell.
func TestAppShellRendersBell(t *testing.T) {
	html := renderHTML(t, appShell(
		"Inbox", nil, nil, false, nil, "", nil, "", nil, nil, nil, nil, false,
		7,
		nil,
		&currentUser{Name: "Ada", Sub: "sub-a"}, nil, templ.NopComponent, nil,
		"", "", 0, 0, 0, "", "", feedbackOrderConfig{},
	))
	if !strings.Contains(html, `data-notifications-bell`) {
		t.Fatal("shell is missing the notifications bell")
	}
	if !strings.Contains(html, `data-unread="7"`) || !strings.Contains(html, "data-notifications-badge") {
		t.Error("shell bell must show the unread count")
	}
}

// TestInboxProjectFilterResolution was the inboxProjectFilter pure test; the
// scope+project resolution moved to inboxViewFilter, pinned by TestInboxViewFilter.

// TestUIInboxScopeProjectFilter drives the real inbox handler and asserts the
// account scope forwards NO project filter to the list or counts, while the
// project scope forwards the active project. This is the end-to-end guard for
// the #1342 defect (the account inbox must show account notifications from
// every project, not just the active one) and for the bell agreeing with the
// account list.
func TestUIInboxScopeProjectFilter(t *testing.T) {
	f := &fakeMemory{
		project:            &Project{ID: "active-project", Name: "Active"},
		notificationCounts: &NotificationCounts{Unread: 11},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ctx := withSessionContext(c.Request().Context(), &sessionContext{Token: "tok", Sub: "sub-a", ProjectID: "active-project"})
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	})
	e.GET("/inbox", s.uiInbox)

	serve := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, body=%s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	// Account scope: global — no project filter, on the list, the counts, or the
	// bell (which must not be narrowed to the active project).
	body := serve("/inbox?scope=account")
	if f.lastListParams.Scope != "account" || f.lastListParams.ProjectID != "" {
		t.Errorf("account list forwarded scope/project = %q/%q, want account/''", f.lastListParams.Scope, f.lastListParams.ProjectID)
	}
	if f.lastCountsScope != "account" || f.lastCountsProject != "" {
		t.Errorf("account counts forwarded scope/project = %q/%q, want account/''", f.lastCountsScope, f.lastCountsProject)
	}
	if !strings.Contains(body, `data-unread="11"`) {
		t.Error("account bell must count all account unread (11), not the active project's slice")
	}

	// Project scope: narrowed to the active project.
	serve("/inbox?scope=project")
	if f.lastListParams.Scope != "project" || f.lastListParams.ProjectID != "active-project" {
		t.Errorf("project list forwarded scope/project = %q/%q, want project/active-project", f.lastListParams.Scope, f.lastListParams.ProjectID)
	}
	if f.lastCountsScope != "project" || f.lastCountsProject != "active-project" {
		t.Errorf("project counts forwarded scope/project = %q/%q, want project/active-project", f.lastCountsScope, f.lastCountsProject)
	}
}

// TestUIInboxAccountProjectFilter drives the real inbox handler and asserts the
// account scope's project filter is inert: an explicit ?project= does not
// narrow an account-only view (account notifications carry no project, so
// naming one cannot narrow the list). A bare ?project= without the account
// scope narrows the all-projects view to that project, and an unknown id is
// ignored (fail closed).
func TestUIInboxAccountProjectFilter(t *testing.T) {
	f := &fakeMemory{
		project:            &Project{ID: "active-project", Name: "Active"},
		projects:           []ProjectRef{{ID: "p1", Name: "Acme"}, {ID: "p2", Name: "Globex"}},
		notificationCounts: &NotificationCounts{Unread: 3},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// No Sub: page() skips the bell's own counts call, so the recorded
			// counts are exactly the ones uiInbox forwarded for the list.
			ctx := withSessionContext(c.Request().Context(), &sessionContext{Token: "tok"})
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	})
	e.GET("/inbox", s.uiInbox)

	serve := func(path string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, body=%s", path, rec.Code, rec.Body.String())
		}
	}

	// Account scope is always global: an explicit project is inert, so neither
	// the list nor the counts forward a project id.
	serve("/inbox?scope=account&project=p1")
	if f.lastListParams.Scope != "account" || f.lastListParams.ProjectID != "" {
		t.Errorf("account list forwarded scope/project = %q/%q, want account/''", f.lastListParams.Scope, f.lastListParams.ProjectID)
	}
	if f.lastCountsScope != "account" || f.lastCountsProject != "" {
		t.Errorf("account counts forwarded scope/project = %q/%q, want account/''", f.lastCountsScope, f.lastCountsProject)
	}

	// A bare project narrows the all-projects view to that project.
	serve("/inbox?project=p1")
	if f.lastListParams.Scope != "project" || f.lastListParams.ProjectID != "p1" {
		t.Errorf("project list forwarded scope/project = %q/%q, want project/p1", f.lastListParams.Scope, f.lastListParams.ProjectID)
	}
	if f.lastCountsScope != "project" || f.lastCountsProject != "p1" {
		t.Errorf("project counts forwarded scope/project = %q/%q, want project/p1", f.lastCountsScope, f.lastCountsProject)
	}

	// An unknown project id is ignored (fail closed): the inbox stays
	// unfiltered.
	serve("/inbox?project=does-not-exist")
	if f.lastListParams.ProjectID != "" || f.lastCountsProject != "" {
		t.Errorf("unknown project must be ignored; list/counts project = %q/%q, want ''/''", f.lastListParams.ProjectID, f.lastCountsProject)
	}
}

// TestBellUnreadMatchesInboxScope is the #1342 regression: the bell badge must
// equal the unread count of the inbox list for the active scope, never the sum
// of the account and project scopes. With 2 account unread and 9 project unread
// the account inbox shows 2, so its bell must read 2 (the pre-fix code summed
// both and read 11); the project inbox shows 9, so its bell must read 9.
func TestBellUnreadMatchesInboxScope(t *testing.T) {
	f := &fakeMemory{notificationCountsByScope: map[string]*NotificationCounts{
		"account|":   {Unread: 2},
		"project|p1": {Unread: 9},
		// Everything is the server's "no scope" query: account + project rows.
		"|": {Unread: 11},
	}}
	s := &Server{memory: f}

	if got := s.notificationUnread(t.Context(), "account", ""); got != 2 {
		t.Errorf("account-scope bell = %d, want 2 (its inbox unread, not the 11-across-scopes sum)", got)
	}
	if got := s.notificationUnread(t.Context(), "project", "p1"); got != 9 {
		t.Errorf("project-scope bell = %d, want 9 (its inbox unread)", got)
	}
	// The Everything bell asks the server for both scopes in one count, so it
	// equals the Everything list rather than a client-side sum of two calls.
	if got := s.notificationUnread(t.Context(), "all", ""); got != 11 {
		t.Errorf("everything-scope bell = %d, want 11 (the Everything inbox unread)", got)
	}
	if f.lastCountsScope != "" {
		t.Errorf("everything counts must omit the upstream scope, forwarded %q", f.lastCountsScope)
	}
}

// TestNotificationScopeMapping pins the gateway scope vocabulary: the UI names
// the combined view "all", and memory accepts only account|project with an
// absent scope meaning "both".
func TestNotificationScopeMapping(t *testing.T) {
	for _, tc := range []struct {
		raw, want, wantUpstream string
	}{
		{"", "all", ""},
		{"all", "all", ""},
		{"ALL", "all", ""},
		{"account", "account", "account"},
		{" Account ", "account", "account"},
		{"project", "project", "project"},
		{"nonsense", "all", ""},
	} {
		got := notificationScope(tc.raw)
		if got != tc.want {
			t.Errorf("notificationScope(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if up := notificationUpstreamScope(got); up != tc.wantUpstream {
			t.Errorf("notificationUpstreamScope(%q) = %q, want %q", got, up, tc.wantUpstream)
		}
	}
}

// TestNotificationUnreadProjectWithoutProject asserts a project-scoped inbox
// with no resolvable project counts as zero (there is no list to agree with)
// and does not fall back to querying every project's unread.
func TestNotificationUnreadProjectWithoutProject(t *testing.T) {
	f := &fakeMemory{notificationCountsByScope: map[string]*NotificationCounts{
		"project|": {Unread: 9},
	}}
	s := &Server{memory: f}

	if got := s.notificationUnread(t.Context(), "project", ""); got != 0 {
		t.Errorf("project bell without a project = %d, want 0", got)
	}
	if f.lastCountsScope != "" {
		t.Errorf("must not query counts for a projectless project scope; queried %q/%q", f.lastCountsScope, f.lastCountsProject)
	}
}

// TestInboxBellScope asserts the bell follows the inbox's scope on /inbox and
// defaults to the account inbox everywhere else, so the badge always describes
// the inbox the bell links to.
func TestInboxBellScope(t *testing.T) {
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: &fakeMemory{}}
	e := echo.New()
	var scope, project string
	capture := func(c echo.Context) error {
		scope, project = s.inboxBellScope(c)
		return c.NoContent(http.StatusOK)
	}
	e.GET("/inbox", capture)
	e.GET("/agents", capture)

	for _, tc := range []struct {
		path, wantScope, wantProject string
	}{
		// Everything is the default on the inbox and off it: the bell counts the
		// view it links to, and that view now lists both scopes.
		{"/inbox", "all", ""},
		{"/inbox?scope=all", "all", ""},
		{"/inbox?scope=account", "account", ""},
		{"/inbox?scope=project", "project", "p1"},
		{"/agents", "all", ""},
		{"/agents?scope=project", "all", ""},
	} {
		scope, project = "", ""
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		e.ServeHTTP(httptest.NewRecorder(), req)
		if scope != tc.wantScope || project != tc.wantProject {
			t.Errorf("inboxBellScope(%s) = %q/%q, want %q/%q", tc.path, scope, project, tc.wantScope, tc.wantProject)
		}
	}
}

// --- Nav render test (task 8.3) ---

// TestSidebarGroupsOmitsInbox asserts the Inbox entry was removed from the
// project sidebar: the account inbox is cross-project and is reached from the
// topbar inbox entry, not a project-scoped nav item.
func TestSidebarGroupsOmitsInbox(t *testing.T) {
	for _, admin := range []bool{true, false} {
		for _, g := range sidebarGroups("", admin) {
			for _, item := range g.Items {
				if item.Href == "/inbox" {
					t.Errorf("sidebarGroups(admin=%v) still contains the Inbox entry", admin)
				}
			}
		}
	}
}

// TestLayoutSidebarActiveApprovals asserts the active-state mechanism still
// marks a remaining top-level entry now that the Inbox entry is gone.
func TestLayoutSidebarActiveApprovals(t *testing.T) {
	groups := layout.ActiveSidebarGroups(sidebarGroups("", false), "/settings/approvals")
	found := false
	for _, g := range groups {
		for _, item := range g.Items {
			if item.Href == "/settings/approvals" && item.Active {
				found = true
			}
		}
	}
	if !found {
		t.Error("Approvals entry not marked active on /settings/approvals")
	}
}

// --- pure presentation helpers ---

func TestHumanizeEventKey(t *testing.T) {
	for in, want := range map[string]string{
		"project.member.added": "Project member added",
		"task_assigned":        "Task assigned",
		"invite-received":      "Invite received",
		"":                     "",
	} {
		if got := humanizeEventKey(in); got != want {
			t.Errorf("humanizeEventKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInboxTabCount(t *testing.T) {
	c := &NotificationCounts{All: 5, Important: 2, Other: 1, Snoozed: 3, Cleared: 4, Unread: 2, RequiresAction: 1}
	for key, want := range map[string]int{
		inboxTabAll:     5,
		inboxTabPrimary: 2,
		inboxTabOther:   1,
		inboxTabLater:   3,
		inboxTabCleared: 4,
	} {
		if n, show := inboxTabCount(c, key); n != want || !show {
			t.Errorf("inboxTabCount(%s) = (%d,%v), want (%d,true)", key, n, show, want)
		}
	}
	if _, show := inboxTabCount(nil, inboxTabAll); show {
		t.Error("nil counts should not render badges")
	}
}

// TestUIInboxMergeResolvesNotificationsOnClose guards the inbox merge CTA's
// notification lifecycle: the branch's review-ready notifications resolve only
// when the merge actually closed the branch (nothing left for review and no
// conflicts) — the same predicate the server uses to stamp merged_at. A partial
// merge leaves the branch open, so the reminder must stay actionable and the
// redirect carries the ?review=N flash for a retry.
func TestUIInboxMergeResolvesNotificationsOnClose(t *testing.T) {
	newServer := func(res *BranchMergeResult) (*Server, *fakeMemory) {
		f := &fakeMemory{
			extractionJobs: []ExtractionJob{{ID: "job1", Status: "completed", StagingBranchID: "br1"}},
			branches:       []Branch{{ID: "br1", Name: "extract-1"}},
			mergeResult:    res,
		}
		return &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}, f
	}
	serve := func(s *Server, path string) *httptest.ResponseRecorder {
		e := echo.New()
		e.POST("/inbox/merge", s.uiInboxMerge)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		return rec
	}

	t.Run("full merge resolves the reminder", func(t *testing.T) {
		s, f := newServer(&BranchMergeResult{AddedCount: 5})
		rec := serve(s, "/inbox/merge?document=d1&job=job1")
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("full merge status = %d, want 303", rec.Code)
		}
		if f.resolvedResourceType != "graph_branch" || f.resolvedResourceID != "br1" {
			t.Errorf("resolve called with (%q,%q), want (graph_branch, br1)", f.resolvedResourceType, f.resolvedResourceID)
		}
		if loc := rec.Header().Get("Location"); loc != "/inbox?merged=5" {
			t.Errorf("full merge location = %q, want /inbox?merged=5", loc)
		}
	})

	t.Run("partial merge leaves the reminder actionable", func(t *testing.T) {
		s, f := newServer(&BranchMergeResult{AddedCount: 3, LeftForReviewCount: 2})
		rec := serve(s, "/inbox/merge?document=d1&job=job1")
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("partial merge status = %d, want 303", rec.Code)
		}
		if f.resolvedResourceType != "" || f.resolvedResourceID != "" {
			t.Errorf("partial merge must not resolve the reminder, got (%q,%q)", f.resolvedResourceType, f.resolvedResourceID)
		}
		if loc := rec.Header().Get("Location"); loc != "/inbox?merged=3&review=2" {
			t.Errorf("partial merge location = %q, want /inbox?merged=3&review=2", loc)
		}
	})

	t.Run("conflict-only merge leaves the reminder actionable", func(t *testing.T) {
		s, f := newServer(&BranchMergeResult{AddedCount: 1, ConflictCount: 1})
		rec := serve(s, "/inbox/merge?document=d1&job=job1")
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("conflict merge status = %d, want 303", rec.Code)
		}
		if f.resolvedResourceType != "" || f.resolvedResourceID != "" {
			t.Errorf("conflict merge must not resolve the reminder, got (%q,%q)", f.resolvedResourceType, f.resolvedResourceID)
		}
		if loc := rec.Header().Get("Location"); loc != "/inbox?merged=1&review=1" {
			t.Errorf("conflict merge location = %q, want /inbox?merged=1&review=1", loc)
		}
	})
}

func TestBellUnreadLabel(t *testing.T) {
	if bellUnreadLabel(0) != "0" || bellUnreadLabel(9) != "9" || bellUnreadLabel(10) != "9+" {
		t.Errorf("bellUnreadLabel: got %q/%q/%q", bellUnreadLabel(0), bellUnreadLabel(9), bellUnreadLabel(10))
	}
}

func TestNotificationWhen(t *testing.T) {
	if got := notificationWhen("2026-09-20T10:00:00Z"); !strings.Contains(got, "2026") {
		t.Errorf("notificationWhen formatted = %q", got)
	}
	if got := notificationWhen("not-a-date"); got != "not-a-date" {
		t.Errorf("unparseable timestamp must pass through, got %q", got)
	}
	if got := notificationWhen(""); got != "" {
		t.Errorf("empty timestamp = %q", got)
	}
}

// TestInboxListPartialRendersRegionAndTabs pins the fragment's contract: it
// carries the #inbox-list swap target, the rows, and an out-of-band refresh of
// #inbox-tabs — and none of the page chrome around them.
func TestInboxListPartialRendersRegionAndTabs(t *testing.T) {
	d := inboxView{
		Scope:         inboxScopeAll,
		Tab:           inboxTabAll,
		Counts:        &NotificationCounts{All: 2, Unread: 1, RequiresAction: 1},
		Notifications: []Notification{{ID: "n1", Title: "Review the extraction", RequiresAction: true}},
	}
	html := renderHTML(t, inboxListPartial(d))

	for _, want := range []string{
		`id="inbox-list"`,
		`id="inbox-tabs"`,
		`id="inbox-chips"`,
		`hx-swap-oob="innerHTML"`,
		`data-inbox-tab="primary"`,
		`id="notification-n1"`,
		`data-notification-id="n1"`,
		"Review the extraction",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("inbox list partial missing %q", want)
		}
	}
	for _, unwanted := range []string{
		"data-inbox-page",
		"data-inbox-scope-switch",
		"Mark all read",
		"<html",
	} {
		if strings.Contains(html, unwanted) {
			t.Errorf("inbox list partial must not render page chrome %q", unwanted)
		}
	}
}

// TestInboxListPartialFlipsEmptyState asserts the fragment can replace rows with
// the empty state — the swap target must wrap both, not only the rows.
func TestInboxListPartialFlipsEmptyState(t *testing.T) {
	html := renderHTML(t, inboxListPartial(inboxView{Scope: inboxScopeAll, Tab: inboxTabAll, Counts: &NotificationCounts{}}))
	if !strings.Contains(html, `id="inbox-list"`) {
		t.Error("empty fragment must still carry the swap target")
	}
	if !strings.Contains(html, "All caught up") {
		t.Error("empty fragment must render the empty state inside the swap target")
	}
	if strings.Contains(html, "data-inbox-list") {
		t.Error("empty fragment must not render a list container")
	}
}

// TestInboxListPartialRefreshesChips pins the second out-of-band fragment: the
// filter chips are live state (their view-wide Unread / Needs action counts move
// with the list), so the list fragment re-renders them (innerHTML) alongside
// the tab strip. The old scope-switch OOB fragment is gone (the scope switch
// was replaced by the composable chips).
func TestInboxListPartialRefreshesChips(t *testing.T) {
	d := inboxView{
		Scope:         inboxScopeProject,
		Tab:           inboxTabAll,
		Project:       &Project{ID: "p1", Name: "Acme"},
		ProjectFilter: "p1",
		Counts:        &NotificationCounts{All: 1, Unread: 7, RequiresAction: 2},
		Notifications: []Notification{},
	}
	html := renderHTML(t, inboxListPartial(d))
	for _, want := range []string{
		`id="inbox-chips"`,
		`id="inbox-tabs"`,
		`hx-swap-oob="innerHTML"`,
		`data-inbox-unread`,
		`data-inbox-action-chip`,
		`data-inbox-account`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("project fragment missing OOB chips marker %q", want)
		}
	}

	// The refreshed Unread chip carries the fresh view-wide count.
	_, afterChips, ok := strings.Cut(html, `id="inbox-chips"`)
	if !ok {
		t.Fatal("fragment has no chips")
	}
	chipsBlock, _, _ := strings.Cut(afterChips, `id="inbox-tabs"`)
	if !strings.Contains(chipsBlock, ">7<") || !strings.Contains(chipsBlock, ">2<") {
		t.Errorf("chips did not refresh the Unread/Action counts to 7/2:\n%s", chipsBlock)
	}
}

// TestInboxListPartialLoadErrorOmitsOutOfBand asserts a failed list load renders
// no chips/tabs out-of-band swaps: the page renders no strip on a load error, so
// an out-of-band swap would target a missing element.
func TestInboxListPartialLoadErrorOmitsOutOfBand(t *testing.T) {
	errBoom := errors.New("boom")
	html := renderHTML(t, inboxListPartial(inboxView{Scope: inboxScopeAll, Tab: inboxTabAll, LoadErr: errBoom}))
	if !strings.Contains(html, `id="inbox-list"`) {
		t.Error("load-error fragment must still carry the swap target")
	}
	if strings.Contains(html, "hx-swap-oob") {
		t.Error("load-error fragment must not emit an out-of-band swap (no strip to target)")
	}
}

// TestUIInboxListPartial drives the real fragment handler: it must serve only
// the region, never the shell, and forward exactly the filters the page would.
func TestUIInboxListPartial(t *testing.T) {
	f := &fakeMemory{
		project:            &Project{ID: "active-project", Name: "Active"},
		projects:           []ProjectRef{{ID: "p1", Name: "Acme"}},
		notificationCounts: &NotificationCounts{All: 1, Unread: 1, RequiresAction: 1},
		notifications:      []Notification{{ID: "n1", ProjectID: "p1", Title: "New document uploaded", Category: "documents"}},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// No Sub: page() would skip its own bell counts call; the fragment
			// path records exactly the counts inboxViewFor forwarded.
			ctx := withSessionContext(c.Request().Context(), &sessionContext{Token: "tok"})
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	})
	e.GET("/partial/inbox-list", s.uiInboxList)

	req := httptest.NewRequest(http.MethodGet, "/partial/inbox-list?tab=all&project=p1", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET partial: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	if f.lastListParams.Scope != "project" || f.lastListParams.ProjectID != "p1" {
		t.Errorf("partial list forwarded scope/project = %q/%q, want project/p1", f.lastListParams.Scope, f.lastListParams.ProjectID)
	}
	if f.lastCountsScope != "project" || f.lastCountsProject != "p1" {
		t.Errorf("partial counts forwarded scope/project = %q/%q, want project/p1", f.lastCountsScope, f.lastCountsProject)
	}
	for _, want := range []string{`id="inbox-list"`, `id="notification-n1"`, "New document uploaded", "hx-swap-oob"} {
		if !strings.Contains(body, want) {
			t.Errorf("partial response missing %q", want)
		}
	}
	for _, unwanted := range []string{"data-inbox-page", "data-inbox-scope-switch", "Mark all read"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("partial response must not render page chrome %q", unwanted)
		}
	}
}

// TestInboxPageBundleRow renders the bundling path end-to-end: two or more
// notifications sharing a related resource render one <details data-inbox-bundle>
// listing every member (each keeping its own id="notification-<id>"), a
// single-member group renders a plain row with no bundle wrapper, and grouping
// none renders no bundle for any input. This is the render-level half of the
// exactly-once invariant the pure helpers pin.
func TestInboxPageBundleRow(t *testing.T) {
	grouped := inboxView{
		Scope: inboxScopeAll, Tab: inboxTabAll,
		Notifications: []Notification{
			{ID: "n1", Title: "Newer", RelatedResourceType: "graph_branch", RelatedResourceID: "br1", Read: true},
			{ID: "n2", Title: "Older", RelatedResourceType: "graph_branch", RelatedResourceID: "br1", Read: false},
		},
	}
	html := renderHTML(t, InboxPage(grouped))
	if strings.Count(html, "data-inbox-bundle") != 1 {
		t.Errorf("grouped notifications must render exactly one bundle, got %d", strings.Count(html, "data-inbox-bundle"))
	}
	if !strings.Contains(html, "data-bundle-key=") {
		t.Error("bundle must carry a data-bundle-key")
	}
	for _, id := range []string{`id="notification-n1"`, `id="notification-n2"`} {
		if !strings.Contains(html, id) {
			t.Errorf("bundle must list every member, missing %s", id)
		}
	}

	single := inboxView{
		Scope:         inboxScopeAll,
		Tab:           inboxTabAll,
		Notifications: []Notification{{ID: "n1", Title: "Alone"}},
	}
	html = renderHTML(t, InboxPage(single))
	if strings.Contains(html, "data-inbox-bundle") {
		t.Error("a single-member group must render a plain row, not a bundle")
	}
	if !strings.Contains(html, `id="notification-n1"`) {
		t.Error("single row must keep id=notification-<id>")
	}

	none := inboxView{
		Scope:    inboxScopeAll,
		Tab:      inboxTabAll,
		Grouping: inboxGroupingNone,
		Notifications: []Notification{
			{ID: "n1", Title: "A", RelatedResourceType: "graph_branch", RelatedResourceID: "br1"},
			{ID: "n2", Title: "B", RelatedResourceType: "graph_branch", RelatedResourceID: "br1"},
		},
	}
	html = renderHTML(t, InboxPage(none))
	if strings.Contains(html, "data-inbox-bundle") {
		t.Error("grouping none must not render a bundle")
	}
	if strings.Count(html, `id="notification-`) != 2 {
		t.Errorf("grouping none must render one row per notification, got %d", strings.Count(html, `id="notification-`))
	}
}

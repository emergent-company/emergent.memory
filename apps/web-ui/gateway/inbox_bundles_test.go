package main

import (
	"testing"
	"time"
)

// --- Inbox bundling / grouping / date-header helpers (inbox_bundles.go) ---

func n(id, title string, createdAt string) Notification {
	return Notification{ID: id, Title: title, CreatedAt: createdAt}
}

func withResource(x Notification, typ, id string) Notification {
	x.RelatedResourceType, x.RelatedResourceID = typ, id
	return x
}

// TestInboxBundleKey pins the key namespaces: related-resource pairs, group
// keys, and bare ids cannot collide across kinds, and an unrelated notification
// always keys on itself (never grouped).
func TestInboxBundleKey(t *testing.T) {
	if a, b := inboxBundleKey(withResource(n("1", "", ""), "graph_branch", "br1")), inboxBundleKey(n("2", "", "")); a == b {
		t.Fatalf("resource and bare-id keys collide: %q", a)
	}
	if a := inboxBundleKey(withResource(n("1", "", ""), "graph_branch", "br1")); a != "r\x00graph_branch\x00br1" {
		t.Errorf("resource key = %q", a)
	}
	if a := inboxBundleKey(Notification{ID: "1", GroupKey: "subject-x"}); a != "g\x00subject-x" {
		t.Errorf("group key = %q", a)
	}
	if a := inboxBundleKey(n("9", "", "")); a != "n\x009" {
		t.Errorf("bare-id key = %q", a)
	}
	// A resource pair must not collide with a group key of the same bytes.
	if a, b := inboxBundleKey(withResource(n("1", "", ""), "g\x00x", "y")), inboxBundleKey(Notification{ID: "2", GroupKey: "x"}); a == b {
		t.Errorf("resource and group keys collide: %q", a)
	}
}

// TestInboxBundles pins grouping: related-resource pairs bundle together, order
// follows the newest member, members are kept in creation order, and every item
// lands in exactly one bundle (the invariant that no notification is reachable
// or listed twice). The input mirrors the server's order (created_at DESC,
// newest first), which is the precondition for "ordered by newest member".
func TestInboxBundles(t *testing.T) {
	items := []Notification{
		n("e", "z", "2026-01-04T00:00:00Z"), // newest overall, bare id
		n("a", "x", "2026-01-03T00:00:00Z"), // newest for resource r1
		n("b", "y", "2026-01-02T00:00:00Z"), // newest for group g
		n("c", "x", "2026-01-01T00:00:00Z"), // older member of r1
		n("d", "y", "2026-01-01T00:00:00Z"), // older member of g
	}
	items[1] = withResource(items[1], "t", "r1")
	items[3] = withResource(items[3], "t", "r1")
	items[2].GroupKey = "g"
	items[4].GroupKey = "g"

	bundles := inboxBundles(items)
	if len(bundles) != 3 {
		t.Fatalf("got %d bundles, want 3 (r1, g, bare e)", len(bundles))
	}
	// Ordered by newest member: e (01-04), r1 (01-03), g (01-02).
	if got := bundles[0].Key; got != "n\x00e" {
		t.Errorf("bundle[0] key = %q, want bare e", got)
	}
	if got := bundles[1].Key; got != "r\x00t\x00r1" {
		t.Errorf("bundle[1] key = %q, want r1", got)
	}
	if got := bundles[2].Key; got != "g\x00g" {
		t.Errorf("bundle[2] key = %q, want g", got)
	}
	// r1 members in creation order: c then a.
	if got := bundles[1].Members[0].ID; got != "c" {
		t.Errorf("r1 members[0] = %q, want c (creation order)", got)
	}
	if got := bundles[1].Members[1].ID; got != "a" {
		t.Errorf("r1 members[1] = %q, want a", got)
	}
	// Every item exactly once.
	total := 0
	for _, b := range bundles {
		total += len(b.Members)
	}
	if total != len(items) {
		t.Errorf("bundle members total %d != input %d; a notification was lost or duplicated", total, len(items))
	}
}

// TestInboxDisplayRowsNone pins grouping none: one row per notification in input
// order, no bundles, no reordering.
func TestInboxDisplayRowsNone(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	items := []Notification{
		n("a", "x", "2026-01-05T00:00:00Z"),
		n("b", "y", "2026-01-05T00:00:00Z"),
	}
	rows := inboxDisplayRows(items, inboxGroupingNone, now)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0].Key != "a" || rows[1].Key != "b" {
		t.Errorf("grouping none reordered rows: %q, %q", rows[0].Key, rows[1].Key)
	}
	if len(rows[0].Members) != 1 || len(rows[1].Members) != 1 {
		t.Error("grouping none must render every notification as its own row")
	}
}

// TestInboxPeriod pins the section-header boundaries: Today, Yesterday, and the
// specific day for anything older, across a month and a year boundary, with the
// year omitted inside the current year (matching the row date).
func TestInboxPeriod(t *testing.T) {
	now := time.Date(2026, 1, 1, 15, 0, 0, 0, time.UTC)
	cases := []struct{ ts, want string }{
		{"2026-01-01T09:00:00Z", "Today"},
		{"2025-12-31T23:00:00Z", "Yesterday"},
		{"2025-12-30T09:00:00Z", "30 Dec 2025"},
		{"2025-11-15T09:00:00Z", "15 Nov 2025"},
		{"", ""},
		{"not-a-date", ""},
	}
	for _, tc := range cases {
		if got := inboxPeriod(tc.ts, now); got != tc.want {
			t.Errorf("inboxPeriod(%q) = %q, want %q", tc.ts, got, tc.want)
		}
	}

	// The same day inside the year of `now` omits the year.
	later := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if got := inboxPeriod("2026-01-20T09:00:00Z", later); got != "20 Jan" {
		t.Errorf("inboxPeriod(current-year day) = %q, want \"20 Jan\"", got)
	}
}

// TestStampPeriods pins that a date header appears on the first row of each
// period and is shared ("" not re-emitted) by later rows of the same period.
func TestStampPeriods(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	rows := []inboxDisplayRow{
		{Key: "a", Members: []Notification{n("a", "", "2026-01-05T00:00:00Z")}},
		{Key: "b", Members: []Notification{n("b", "", "2026-01-05T00:00:00Z")}},
		{Key: "c", Members: []Notification{n("c", "", "2026-01-03T00:00:00Z")}},
	}
	got := stampPeriods(rows, now)
	if got[0].Header != "Today" || got[1].Header != "" || got[2].Header != "3 Jan" {
		t.Errorf("headers = %q/%q/%q, want Today//3 Jan", got[0].Header, got[1].Header, got[2].Header)
	}
}

// TestInboxSections pins the fold from stamped rows into date sections: a header
// opens a section, rows without one join the current section, and every row lands
// in exactly one section (so the rendered list loses nothing). A leading row
// without a header still gets a section, untitled.
func TestInboxSections(t *testing.T) {
	rows := []inboxDisplayRow{
		{Key: "a", Header: "Today"},
		{Key: "b"},
		{Key: "c", Header: "3 Jan 2026"},
		{Key: "d"},
		{Key: "e"},
	}
	got := inboxSections(rows)
	if len(got) != 2 {
		t.Fatalf("got %d sections, want 2", len(got))
	}
	if got[0].Header != "Today" || len(got[0].Rows) != 2 || got[0].Rows[0].Key != "a" || got[0].Rows[1].Key != "b" {
		t.Errorf("first section = %+v, want Today:[a b]", got[0])
	}
	if got[1].Header != "3 Jan 2026" || len(got[1].Rows) != 3 || got[1].Rows[2].Key != "e" {
		t.Errorf("second section = %+v, want 3 Jan 2026:[c d e]", got[1])
	}

	leading := inboxSections([]inboxDisplayRow{{Key: "x"}, {Key: "y", Header: "Today"}})
	if len(leading) != 2 || leading[0].Header != "" || len(leading[0].Rows) != 1 {
		t.Errorf("leading untitled row = %+v, want one untitled section then Today", leading)
	}
}

// TestInboxRowDate pins the two-line row date: current year omits the year,
// an earlier year includes it, and unparseable/empty values render nothing.
func TestInboxRowDate(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	if got := inboxRowDate("2026-01-02T09:00:00Z", now); got != "2 Jan" {
		t.Errorf("current-year date = %q, want \"2 Jan\"", got)
	}
	if got := inboxRowDate("2006-01-02T09:00:00Z", now); got != "2 Jan 2006" {
		t.Errorf("earlier-year date = %q, want \"2 Jan 2006\"", got)
	}
	if got := inboxRowDate("", now); got != "" {
		t.Errorf("empty date = %q, want \"\"", got)
	}
	if got := inboxRowDate("not-a-date", now); got != "" {
		t.Errorf("unparseable date = %q, want \"\"", got)
	}
}

// TestInboxBundleFlags pins the bundle summary markers: unread and action are
// true when any member carries them, so a hidden member is never invisible.
func TestInboxBundleFlags(t *testing.T) {
	members := []Notification{
		{ID: "a", Read: true},
		{ID: "b", Read: false, RequiresAction: true},
	}
	if !inboxBundleUnread(members) {
		t.Error("bundle with an unread member must read unread")
	}
	if !inboxBundleRequiresAction(members) {
		t.Error("bundle with an actionable member must read requires-action")
	}
	if inboxBundleUnread([]Notification{{Read: true}}) {
		t.Error("all-read bundle must not read unread")
	}
	if inboxBundleRequiresAction([]Notification{{Read: false}}) {
		t.Error("bundle with no actionable member must not read requires-action")
	}
}

// --- inbox.go pure helpers ---

// TestInboxViewFilter pins the scope+project resolution: account is always
// global (project inert), an explicit project narrows to that project, project
// scope falls back to the active project, and anything else is all projects.
func TestInboxViewFilter(t *testing.T) {
	active := &Project{ID: "active-project"}
	for _, tc := range []struct {
		name         string
		scope        string
		projectParam string
		active       *Project
		wantScope    string
		wantProject  string
	}{
		{"account is always global", "account", "", active, "account", ""},
		{"account ignores an explicit project", "account", "proj-x", active, "account", ""},
		{"explicit project narrows", "all", "proj-x", active, "project", "proj-x"},
		{"explicit project on project scope wins", "project", "proj-x", active, "project", "proj-x"},
		{"project scope falls back to active", "project", "", active, "project", "active-project"},
		{"project scope without active degrades to all", "project", "", nil, "all", ""},
		{"nothing is all projects", "all", "", active, "all", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope, project := inboxViewFilter(tc.scope, tc.projectParam, tc.active)
			if scope != tc.wantScope || project != tc.wantProject {
				t.Errorf("inboxViewFilter(%q, %q, %v) = %q/%q, want %q/%q",
					tc.scope, tc.projectParam, tc.active, scope, project, tc.wantScope, tc.wantProject)
			}
		})
	}
}

// TestInboxRetiredTabFor pins the retired-tab redirect: unread and action map to
// their chips, anything else is not retired.
func TestInboxRetiredTabFor(t *testing.T) {
	if u, a, ok := inboxRetiredTabFor("unread"); !ok || !u || a {
		t.Errorf("inboxRetiredTabFor(unread) = %v/%v/%v, want true/false/true", u, a, ok)
	}
	if u, a, ok := inboxRetiredTabFor("action"); !ok || u || !a {
		t.Errorf("inboxRetiredTabFor(action) = %v/%v/%v, want false/true/true", u, a, ok)
	}
	if _, _, ok := inboxRetiredTabFor("all"); ok {
		t.Error("inboxRetiredTabFor(all) must not be retired")
	}
	if _, _, ok := inboxRetiredTabFor(""); ok {
		t.Error("inboxRetiredTabFor(\"\") must not be retired")
	}
}

// TestInboxTabFor pins the tab normalization: current values pass through and
// anything else (including the retired values, whose redirect already ran)
// falls back to all.
func TestInboxTabFor(t *testing.T) {
	for raw, want := range map[string]string{
		"":         inboxTabAll,
		"all":      inboxTabAll,
		"primary":  inboxTabPrimary,
		"other":    inboxTabOther,
		"later":    inboxTabLater,
		"cleared":  inboxTabCleared,
		"unread":   inboxTabAll, // retired → all (redirect handles the chip)
		"nonsense": inboxTabAll,
	} {
		if got := inboxTabFor(raw); got != want {
			t.Errorf("inboxTabFor(%q) = %q, want %q", raw, got, want)
		}
	}
}

// TestInboxListParams pins the tab→bucket mapping and the chip flags.
func TestInboxListParams(t *testing.T) {
	if p := inboxListParams("", "p1", inboxTabPrimary, false, false); p.Tab != "important" {
		t.Errorf("primary tab = %q, want important", p.Tab)
	}
	if p := inboxListParams("", "p1", inboxTabOther, false, false); p.Tab != "other" {
		t.Errorf("other tab = %q, want other", p.Tab)
	}
	if p := inboxListParams("", "p1", inboxTabLater, false, false); p.Tab != "snoozed" {
		t.Errorf("later tab = %q, want snoozed", p.Tab)
	}
	if p := inboxListParams("", "p1", inboxTabCleared, false, false); p.Tab != "cleared" {
		t.Errorf("cleared tab = %q, want cleared", p.Tab)
	}
	p := inboxListParams("account", "p1", inboxTabAll, true, true)
	if p.Scope != "account" || p.ProjectID != "p1" || p.Tab != "all" || !p.UnreadOnly || !p.RequiresAction {
		t.Errorf("all tab params = %+v", p)
	}
}

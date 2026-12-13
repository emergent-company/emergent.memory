package main

import (
	"strings"
	"time"
)

// --- Inbox bundling, grouping and date-header helpers (pure, unit-testable) ---
//
// Bundles are derived, not stored: the gateway already holds the whole fetched
// list (the server's List has no pagination), so grouping happens here over the
// slice the page fetched. The bundle key, member ordering, grouping mode and
// date headers are all pure functions so the exactly-once invariant and the
// midnight/month/year boundaries are testable without an HTTP round trip.

// inboxGroupingBySubject / inboxGroupingNone are the grouping modes. By subject
// is the default; none renders every notification as its own row.
const (
	inboxGroupingBySubject = "by-subject"
	inboxGroupingNone      = "none"
)

// inboxGroupingFor normalizes a raw grouping query value, defaulting to
// by-subject.
func inboxGroupingFor(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case inboxGroupingNone:
		return inboxGroupingNone
	default:
		return inboxGroupingBySubject
	}
}

// inboxBundleKey returns the key that identifies one subject. It is the
// related-resource type + id (joined with a NUL so a type/id pair cannot collide
// with a bare group key), else the group key, else the notification id itself —
// so an unrelated notification is never grouped. Each namespace is prefixed so
// keys of different kinds cannot collide.
func inboxBundleKey(n Notification) string {
	if n.RelatedResourceType != "" && n.RelatedResourceID != "" {
		return "r\x00" + n.RelatedResourceType + "\x00" + n.RelatedResourceID
	}
	if n.GroupKey != "" {
		return "g\x00" + n.GroupKey
	}
	return "n\x00" + n.ID
}

// inboxBundle is one subject bundle. Members are kept in creation order (oldest
// first), so the newest member is the last.
type inboxBundle struct {
	Key     string
	Members []Notification
}

// inboxBundles groups items into subject bundles. The input is the server's
// order (created_at DESC, newest first); members are reversed to creation
// order, and bundles are ordered by their newest member — the first item seen
// for each key, which is the newest because the input is newest-first. Every
// item lands in exactly one bundle, so the member counts sum to len(items).
func inboxBundles(items []Notification) []inboxBundle {
	var order []string
	groups := map[string]*inboxBundle{}
	for _, n := range items {
		key := inboxBundleKey(n)
		b, ok := groups[key]
		if !ok {
			b = &inboxBundle{Key: key}
			groups[key] = b
			order = append(order, key)
		}
		b.Members = append(b.Members, n)
	}
	bundles := make([]inboxBundle, 0, len(order))
	for _, key := range order {
		m := groups[key].Members
		// Reverse to creation (ascending) order.
		for i, j := 0, len(m)-1; i < j; i, j = i+1, j-1 {
			m[i], m[j] = m[j], m[i]
		}
		bundles = append(bundles, inboxBundle{Key: key, Members: m})
	}
	return bundles
}

// inboxRowNewest returns a display row's newest member (the last, in creation
// order). A row always has at least one member.
func inboxRowNewest(row inboxDisplayRow) Notification {
	return row.Members[len(row.Members)-1]
}

// inboxNow returns the current time for date-header computation. It is a single
// function so the render path reads the same clock the unit tests pin via the
// injected-now argument on inboxPeriod/inboxDisplayRows.
func inboxNow() time.Time {
	return time.Now()
}

// inboxRowDate formats a timestamp for the row's right-aligned date: "2 Jan" in
// the current year (the year is redundant beside a date header that already
// names the month) and "2 Jan 2006" for an earlier year. An empty or unparseable
// value returns "".
func inboxRowDate(ts string, now time.Time) string {
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ""
	}
	t = t.In(now.Location())
	if t.Year() == now.Year() {
		return t.Format("2 Jan")
	}
	return t.Format("2 Jan 2006")
}

// inboxBundleUnread reports whether any member is unread, so a bundle summary
// shows the New marker when there is an unread member hidden inside.
func inboxBundleUnread(members []Notification) bool {
	for _, n := range members {
		if !n.Read {
			return true
		}
	}
	return false
}

// inboxBundleRequiresAction reports whether any member requires action, so a
// bundle summary shows the Action marker when a hidden member needs attention.
func inboxBundleRequiresAction(members []Notification) bool {
	for _, n := range members {
		if n.RequiresAction {
			return true
		}
	}
	return false
}

// inboxPeriod maps a timestamp to its section header: Today, Yesterday, or the
// specific day for anything older. One day is one section, so a list reads as a
// dated timeline (ClickUp-style) rather than one long month. The older-day
// header follows the row date's convention (inboxRowDate): no year inside the
// current year, the year once it is not. now is injected so the boundary is
// deterministic in tests. An empty or unparseable timestamp returns "" (no
// header).
func inboxPeriod(ts string, now time.Time) string {
	if ts == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return ""
	}
	loc := now.Location()
	t = t.In(loc)
	day := func(v time.Time) time.Time {
		return time.Date(v.Year(), v.Month(), v.Day(), 0, 0, 0, 0, loc)
	}
	nowDay := day(now)
	tDay := day(t)
	switch {
	case tDay.Equal(nowDay):
		return "Today"
	case tDay.Equal(nowDay.AddDate(0, 0, -1)):
		return "Yesterday"
	case t.Year() == now.Year():
		return t.Format("2 Jan")
	default:
		return t.Format("2 Jan 2006")
	}
}

// inboxDisplayRow is one rendered row: a single notification (len(Members)==1)
// or a bundle (len>1). Header is the date header to emit above this row, "" when
// it shares the previous row's header. Key is the bundle key (or the
// notification id for a single row), used by the client to restore expansion.
type inboxDisplayRow struct {
	Header  string
	Key     string
	Members []Notification
}

// inboxDisplayRows turns the fetched list into display rows: bundles (or plain
// notifications under grouping none) with a date header on the first row of each
// period. Grouping none renders one row per notification, preserving order.
func inboxDisplayRows(items []Notification, grouping string, now time.Time) []inboxDisplayRow {
	if grouping == inboxGroupingNone {
		rows := make([]inboxDisplayRow, 0, len(items))
		for _, n := range items {
			rows = append(rows, inboxDisplayRow{Key: n.ID, Members: []Notification{n}})
		}
		return stampPeriods(rows, now)
	}
	bundles := inboxBundles(items)
	rows := make([]inboxDisplayRow, 0, len(bundles))
	for _, b := range bundles {
		rows = append(rows, inboxDisplayRow{Key: b.Key, Members: b.Members})
	}
	return stampPeriods(rows, now)
}

// stampPeriods writes each row's date header in place: a header appears on the
// first row of a period, and consecutive rows in the same period share it. The
// period is read from the row's newest member (the last element).
func stampPeriods(rows []inboxDisplayRow, now time.Time) []inboxDisplayRow {
	prev := ""
	for i := range rows {
		p := inboxPeriod(rows[i].Members[len(rows[i].Members)-1].CreatedAt, now)
		if p == "" {
			prev = ""
			continue
		}
		if p != prev {
			rows[i].Header = p
			prev = p
		}
	}
	return rows
}

// inboxSection is one date group: the header to render above it and the display
// rows that belong under it. Sections are what the page renders as separate
// blocks, so a period reads as a titled list rather than a stripe inside one
// long list. A section with an empty Header (only possible for rows whose
// timestamp is missing or unparseable) still renders its rows, untitled.
type inboxSection struct {
	Header string
	Rows   []inboxDisplayRow
}

// inboxSections folds stamped rows into date sections: a row that carries a
// Header opens the next section, and every row after it joins that section until
// the next header. Rows are not reordered, so "every row lands in exactly one
// section" matches the bundle invariant above.
func inboxSections(rows []inboxDisplayRow) []inboxSection {
	sections := make([]inboxSection, 0, len(rows))
	for _, r := range rows {
		if len(sections) == 0 || r.Header != "" {
			sections = append(sections, inboxSection{Header: r.Header})
		}
		last := &sections[len(sections)-1]
		last.Rows = append(last.Rows, r)
	}
	return sections
}

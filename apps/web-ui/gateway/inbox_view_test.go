package main

import (
	"errors"
	"testing"
)

// --- Inbox presentation helper tests (inbox_view.go) ---

func TestNotificationProjectLabel(t *testing.T) {
	d := inboxView{
		Scope:        "account",
		ProjectNames: map[string]string{"p1": "Acme"},
	}
	for _, tc := range []struct {
		name   string
		scope  string
		projID string
		want   string
	}{
		{"account resolves the project name", "account", "p1", "Acme"},
		{"account unknown id omits the chip", "account", "ghost", ""},
		{"account no project id omits the chip", "account", "", ""},
		{"everything resolves the project name", "all", "p1", "Acme"},
		{"everything unknown id omits the chip", "all", "ghost", ""},
		{"project scope never attributes", "project", "p1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := d
			d.Scope = tc.scope
			if got := notificationProjectLabel(d, Notification{ProjectID: tc.projID}); got != tc.want {
				t.Errorf("notificationProjectLabel(scope=%q, projectId=%q) = %q, want %q", tc.scope, tc.projID, got, tc.want)
			}
		})
	}
}

// TestInboxShowsTabs pins the shared page/partial branch: the strip and filter
// bar render only when the list load succeeded, so a fragment swap cannot add
// or drop them. The Project-without-a-project state no longer exists — a
// project scope with no resolvable project degrades to the all-projects view —
// so a project scope with a nil LoadErr always shows the strip.
func TestInboxShowsTabs(t *testing.T) {
	errBoom := errors.New("boom")
	cases := []struct {
		name string
		view inboxView
		want bool
	}{
		{"everything", inboxView{Scope: inboxScopeAll}, true},
		{"account", inboxView{Scope: inboxScopeAccount}, true},
		{"project selected", inboxView{Scope: inboxScopeProject, ProjectFilter: "p1"}, true},
		{"load error", inboxView{Scope: inboxScopeAll, LoadErr: errBoom}, false},
	}
	for _, tc := range cases {
		if got := inboxShowsTabs(tc.view); got != tc.want {
			t.Errorf("%s: inboxShowsTabs = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestInboxChipCounts pins the view-wide chip counts: Unread reads Counts.Unread
// and Needs action reads Counts.RequiresAction, each 0 (not absent) when the
// counts are unavailable or the bucket is empty — a chip count is a view-wide
// total, so zero does not mean the tab is empty.
func TestInboxChipCounts(t *testing.T) {
	if n := (inboxView{}).inboxUnreadCount(); n != 0 {
		t.Errorf("nil counts unread chip = %d, want 0", n)
	}
	if n := (inboxView{}).inboxActionCount(); n != 0 {
		t.Errorf("nil counts action chip = %d, want 0", n)
	}
	counts := &NotificationCounts{Unread: 4, RequiresAction: 3}
	if n := (inboxView{Counts: counts}).inboxUnreadCount(); n != 4 {
		t.Errorf("unread chip = %d, want 4", n)
	}
	if n := (inboxView{Counts: counts}).inboxActionCount(); n != 3 {
		t.Errorf("action chip = %d, want 3", n)
	}
	if n := (inboxView{Counts: &NotificationCounts{All: 4}}).inboxActionCount(); n != 0 {
		t.Errorf("zero action chip = %d, want 0", n)
	}
}

// TestNotificationIconSkill pins the skill category icon. A skill event is not
// routine activity: before this case it fell through to the generic project
// "activity" glyph, which is the same icon as every unclassified row.
func TestNotificationIconSkill(t *testing.T) {
	for _, category := range []string{"skill", "skills"} {
		if got := notificationIcon(Notification{Category: category, Scope: "project"}); got != "lucide--sparkles" {
			t.Errorf("notificationIcon(%q) = %q, want lucide--sparkles", category, got)
		}
	}
	// The fallback still applies to an unclassified project event.
	if got := notificationIcon(Notification{Category: "", Scope: "project"}); got != "lucide--activity" {
		t.Errorf("unclassified project event = %q, want lucide--activity", got)
	}
}

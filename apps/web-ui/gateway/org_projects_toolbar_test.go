package main

import (
	"strings"
	"testing"
)

// orgToolbarBulkMarker is the bulk submit's onclick, which only the toolbar
// button carries: `data-project-delete-busy` is also on the shared delete
// dialog's confirm button and inside the page's inline script, so it cannot
// identify the toolbar control on its own.
const orgToolbarBulkMarker = `onclick="openBulkProjectDeleteDialog(this); return false;"`

// renderOrgLandingAdmin renders the org landing page for an org admin with one
// deletable project, which is the only shape that renders the bulk toolbar.
func renderOrgLandingAdmin(t *testing.T) string {
	t.Helper()
	return renderHTML(t, OrgLandingPage(orgPageData{
		Org:        &Org{ID: "org_1", Name: "Acme"},
		Projects:   []ProjectRef{{ID: "p1", Name: "Acme's Project"}},
		IsOrgAdmin: true,
	}))
}

// TestOrgProjectsToolbarDeleteHiddenOnLoad guards the server-rendered closed
// state of the bulk-delete submit: it must carry an inline `display: none`, not
// only `x-show`. Alpine applies `x-show` when it boots, so without the inline
// state the destructive button paints on first render and disappears a moment
// later — a red "Delete N selected" control on a page where nothing is selected.
// The objects browser's bulk bar (objects_browser.templ) renders the same inline
// state for the same reason.
func TestOrgProjectsToolbarDeleteHiddenOnLoad(t *testing.T) {
	html := renderOrgLandingAdmin(t)

	btn := strings.Index(html, orgToolbarBulkMarker)
	if btn < 0 {
		t.Fatalf("bulk delete button not rendered for an org admin")
	}
	// The wrapper that owns the button, not any other x-show on the page.
	open := strings.LastIndex(html[:btn], `x-show="count > 0"`)
	if open < 0 {
		t.Fatalf("delete button is not inside an x-show=\"count > 0\" wrapper")
	}
	if wrapper := html[open:btn]; !strings.Contains(wrapper, `style="display: none"`) {
		t.Error("delete-selected wrapper must render with inline display:none so the destructive button cannot paint before Alpine boots")
	}
}

// TestOrgProjectsToolbarSelectHintVisibleOnLoad covers the complement: with no
// selection the hint is the only thing in the toolbar, so it must be rendered
// visible rather than waiting for Alpine to un-hide it.
func TestOrgProjectsToolbarSelectHintVisibleOnLoad(t *testing.T) {
	html := renderOrgLandingAdmin(t)

	i := strings.Index(html, `x-show="count == 0"`)
	if i < 0 {
		t.Fatalf("select hint not rendered for an org admin")
	}
	start := strings.LastIndex(html[:i], "<")
	end := strings.Index(html[i:], ">")
	if start < 0 || end < 0 {
		t.Fatalf("could not isolate the hint's opening tag")
	}
	if tag := html[start : i+end]; strings.Contains(tag, "display: none") {
		t.Errorf("select hint must be visible on first render, got %s", tag)
	}
}

// TestOrgProjectsToolbarAbsentForMember keeps the admin-only gate honest: a
// plain member's landing page has no bulk-delete control at all.
func TestOrgProjectsToolbarAbsentForMember(t *testing.T) {
	html := renderHTML(t, OrgLandingPage(orgPageData{
		Org:      &Org{ID: "org_1", Name: "Acme"},
		Projects: []ProjectRef{{ID: "p1", Name: "Acme's Project"}},
	}))
	if strings.Contains(html, orgToolbarBulkMarker) {
		t.Error("a non-admin must not get the bulk-delete control")
	}
}

// orgToolbarBulkButtonTag isolates the bulk-delete submit's opening tag. The
// delete dialog's confirm button carries data-project-delete-busy too, so only
// the toolbar control's own onclick can identify it.
func orgToolbarBulkButtonTag(t *testing.T, html string) string {
	t.Helper()
	i := strings.Index(html, orgToolbarBulkMarker)
	if i < 0 {
		t.Fatalf("bulk delete button not rendered for an org admin")
	}
	start := strings.LastIndex(html[:i], "<button")
	if start < 0 {
		t.Fatalf("no <button> opening tag before the bulk marker")
	}
	end := strings.Index(html[i:], ">")
	if end < 0 {
		t.Fatalf("unterminated bulk delete button tag")
	}
	return html[start : i+end+1]
}

// TestOrgProjectsToolbarDeleteIsAGhostTextButton keeps the bulk action from
// being a filled, bordered block. It is a secondary row affordance, and the
// reviewer's feedback on the live page was that a solid `btn-error` block with
// a background and border looks squeezed inside the compact toolbar. Ghost
// renders icon + label with no resting background or border; `text-error` keeps
// the destructive colour cue.
func TestOrgProjectsToolbarDeleteIsAGhostTextButton(t *testing.T) {
	tag := orgToolbarBulkButtonTag(t, renderOrgLandingAdmin(t))
	if !strings.Contains(tag, "btn-ghost") {
		t.Errorf("bulk delete submit must be a ghost text button, got %s", tag)
	}
	if strings.Contains(tag, "btn-error") {
		t.Errorf("bulk delete submit must not paint a filled btn-error block, got %s", tag)
	}
	if !strings.Contains(tag, "text-error") {
		t.Errorf("bulk delete submit must keep the danger text colour, got %s", tag)
	}
}

// TestOrgProjectsToolbarDeleteAlignedRight guards the placement half of the
// feedback: the bulk action sits at the trailing edge of the toolbar row rather
// than hard against the left edge. The hint that replaces it at zero selection
// is already right-aligned with ml-auto, so the two states line up.
func TestOrgProjectsToolbarDeleteAlignedRight(t *testing.T) {
	html := renderOrgLandingAdmin(t)
	btn := strings.Index(html, orgToolbarBulkMarker)
	if btn < 0 {
		t.Fatalf("bulk delete button not rendered for an org admin")
	}
	open := strings.LastIndex(html[:btn], `x-show="count > 0"`)
	if open < 0 {
		t.Fatalf("delete button is not inside an x-show=\"count > 0\" wrapper")
	}
	tagStart := strings.LastIndex(html[:open], "<")
	if tagStart < 0 {
		t.Fatalf("could not isolate the delete wrapper's opening tag")
	}
	tag := html[tagStart:btn]
	if !strings.Contains(tag, "ml-auto") {
		t.Errorf("delete wrapper must be right-aligned with ml-auto, got %s", tag)
	}
}

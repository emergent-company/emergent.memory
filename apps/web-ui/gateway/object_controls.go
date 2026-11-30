package main

import (
	"net/url"

	ui "github.com/emergent-company/go-daisy/components/ui"
)

// objectWorkControlTarget describes where the object page's workflow controls
// post and which context they must carry back. Preview controls swap the drawer
// body in place, so they carry the surface selector and the drawer's own query
// context (?actions=board, ?rel=) through the POST. Page controls redirect and
// preserve the optional ?from= origin trail.
type objectWorkControlTarget struct {
	ObjectID string
	Preview  bool
	Actions  string
	Rel      string
	From     string
}

// objectStatusPostsPath is the POST destination for the status control.
func (t objectWorkControlTarget) objectStatusPostsPath() string {
	return "/objects/" + url.PathEscape(t.ObjectID) + "/status"
}

// objectAssigneePostsPath is the POST destination for the assignee control.
func (t objectWorkControlTarget) objectAssigneePostsPath() string {
	return "/objects/" + url.PathEscape(t.ObjectID) + "/assignee"
}

// objectWorkControlDropdownAlign picks the menu alignment for the status and
// assignee pickers. The preview drawer's body is a scroll container
// (#object-preview-body is overflow-y-auto), so a dropdown-end menu opened from
// the drawer's leading strip sits most of a menu width past the drawer's left
// edge and is clipped by that scroll container — the menu reads as "going under
// the main content". Unfolding to the start edge keeps the whole menu inside
// the drawer. The full object page's metadata rail has room to the left, so it
// keeps the end alignment.
func objectWorkControlDropdownAlign(target objectWorkControlTarget) ui.DropdownAlign {
	if target.Preview {
		// go-daisy has no DropdownStart constant; the string is daisyUI 5's
		// start-edge alignment class (its default, spelled out so the intent
		// survives a future default change).
		return ui.DropdownAlign("dropdown-start")
	}
	return ui.DropdownEnd
}

// objectWorkControlDisabled reports whether a status control should render on
// the object surfaces. Only a type that declares a workflow gets the controls;
// the degraded free-text control (schema unavailable) has no dropdown options,
// so it is rendered as the plain header status badge instead.
func objectWorkControlDisabled(ctrl *objectStatusControl) bool {
	return ctrl == nil || !ctrl.Show || ctrl.Free
}

package components

import (
	"strings"
	"testing"

	"github.com/a-h/templ"
	ui "github.com/emergent-company/go-daisy/components/ui"
)

// --- dialog ---

func TestDialogAutoOpenAttribute(t *testing.T) {
	attrs := DialogAutoOpen()
	if got, ok := attrs["data-dialog-autoopen"]; !ok || got != "true" {
		t.Fatalf("DialogAutoOpen() = %v, want data-dialog-autoopen=true", attrs)
	}
}

// --- meta ---

func TestMetaRowRendersLabelAndValue(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		html := renderHTML(t, MetaRow("Project", "memory"))
		assertContains(t, html,
			`<dt class="text-muted-faint text-[11px] font-medium tracking-wide uppercase">Project</dt>`,
			`<dd class="text-base-content mt-1 text-sm break-words">`,
			"memory",
		)
	})

	t.Run("mono", func(t *testing.T) {
		html := renderHTML(t, MetaRow("ID", "abc-123", MetaRowOpts{Mono: true}))
		assertContains(t, html, `<span class="font-mono text-xs">abc-123</span>`)
	})

	t.Run("empty falls back to em dash", func(t *testing.T) {
		html := renderHTML(t, MetaRow("ID", ""))
		assertContains(t, html, `<span class="text-muted-subtle text-sm">—</span>`)
	})

	t.Run("NoEmptyDash renders status copy", func(t *testing.T) {
		html := renderHTML(t, MetaRow("Voice key", "", MetaRowOpts{NoEmptyDash: true}))
		assertNotContains(t, html, `<span class="text-muted-subtle text-sm">—</span>`)
	})

	t.Run("mono does not apply to the empty fallback", func(t *testing.T) {
		html := renderHTML(t, MetaRow("ID", "", MetaRowOpts{Mono: true}))
		assertNotContains(t, html, "font-mono")
	})
}

// --- meta grid ---

func TestMetaGridRendersDefaultGrid(t *testing.T) {
	html := renderHTML(t, MetaGrid())
	assertContains(t, html, `<dl class="grid grid-cols-1 gap-x-6 gap-y-3 sm:grid-cols-2">`)
}

func TestMetaGridRendersGapAndCols(t *testing.T) {
	html := renderHTML(t, MetaGrid(MetaGridOpts{GapY: "gap-y-4", ColsClass: "lg:grid-cols-3"}))
	assertContains(t, html, `<dl class="grid grid-cols-1 gap-x-6 gap-y-4 sm:grid-cols-2 lg:grid-cols-3">`)
}

// --- confirm / status circle ---

// The circle's class list is contractual: it is the component's whole API for
// this surface (the conventions spec exempts the confirm-dialog icon circle
// from the no-class-string-assertions policy).
func TestIconCircleRendersEveryTone(t *testing.T) {
	cases := []struct {
		tone  IconCircleTone
		class string
	}{
		{IconCircleToneError, "bg-error/10 text-error"},
		{IconCircleToneWarning, "bg-warning/10 text-warning"},
		{IconCircleTonePrimary, "bg-primary/10 text-primary"},
		{IconCircleToneInfo, "bg-info/10 text-info"},
		{IconCircleToneSuccess, "bg-success/10 text-success"},
	}
	for _, c := range cases {
		html := renderHTML(t, IconCircle("lucide--trash-2", c.tone))
		assertContains(t, html,
			`class="`+c.class+` grid size-10 shrink-0 place-items-center rounded-full"`,
			"lucide--trash-2",
			"size-5",
			`aria-hidden="true"`,
		)
	}
}

func TestIconCircleZeroToneIsDestructive(t *testing.T) {
	html := renderHTML(t, IconCircle("lucide--alert-triangle", ""))
	assertContains(t, html, "bg-error/10 text-error")
	assertNotContains(t, html, "bg-warning/10")
}

func TestDeleteWarningRendersSentence(t *testing.T) {
	withID := renderHTML(t, DeleteWarning("", "and its definition. Irreversible.", DeleteWarningProps{SubjectID: "delete-agent-name"}))
	assertContains(t, withID,
		"This permanently removes",
		`id="delete-agent-name"`,
		"and its definition. Irreversible.",
	)

	plain := renderHTML(t, DeleteWarning("my skill", "and its content. Irreversible."))
	assertContains(t, plain, "This permanently removes", "my skill", "and its content. Irreversible.")
	assertNotContains(t, plain, `id="`)
}

// --- table ---

func TestTableCardWrapsChildren(t *testing.T) {
	html := renderHTML(t, TableCard(nil))
	assertContains(t, html, "edge-line overflow-hidden shadow-sm", "card-body memory-density-flush")

	withChild := renderHTML(t, tableCardFixture())
	assertContains(t, withChild, "<table", "child-table")
}

// --- snippet ---

func TestSnippetCardRendersLabelValueAndCopy(t *testing.T) {
	html := renderHTML(t, SnippetCard("Claude Desktop", "mcp-config-value"))
	assertContains(t, html,
		"Claude Desktop",
		"mcp-config-value",
		`clipboardCopyText`,
		"Copy",
	)
}

// --- secret reveal ---

func TestSecretRevealModalRendersRevealAnatomy(t *testing.T) {
	var p SecretRevealProps
	p.Heading = "MCP share created"
	p.Name = "share-a"
	p.SecretID = "mcp-share-key"
	p.Secret = "secret-value"
	p.EndpointID = "mcp-share-endpoint"
	p.Endpoint = "https://example.test/mcp"
	p.Warning = "This key will not be shown again."
	p.BundleURL = "https://example.test/api/mcp/bundle?token=secret-value"
	p.BundleTestID = "bundle-download"
	p.BundleCopyTestID = "bundle-copy"
	p.InstallURL = "https://example.test/api/mcp/install?name=memory&token=secret-value&url=https%3A%2F%2Fexample.test%2Fmcp"
	p.InstallTestID = "install-copy"
	p.DialogID = "mcp-share-reveal-modal"
	p.Attrs = templ.Attributes{"data-mcp-share-reveal": "true"}
	p.Snippets = templ.Raw("<div class=\"snippet-slot\">snippet</div>")
	p.AutoOpen = true

	html := renderHTML(t, SecretRevealModal(p))
	assertContains(t, html,
		`<dialog id="mcp-share-reveal-modal"`,
		`data-mcp-share-reveal="true"`,
		`data-dialog-autoopen="true"`,
		"mcp-share-reveal-modal",
		"MCP share created",
		"share-a — this key is shown only once. Store it somewhere safe.",
		`id="mcp-share-key"`,
		`value="secret-value"`,
		"secret-value",
		`clipboardCopyInput`,
		"Copy key",
		"https://example.test/mcp",
		"This key will not be shown again.",
		"Client setup",
		"snippet-slot",
		"Done — I've saved the key",
		// Claude Desktop block: the download anchor plus a copy control for
		// each private link that carries the key.
		`data-testid="bundle-download"`,
		`href="https://example.test/api/mcp/bundle?token=secret-value"`,
		`data-testid="bundle-copy"`,
		`data-testid="install-copy"`,
		`id="mcp-share-reveal-modal-bundle-url"`,
		`id="mcp-share-reveal-modal-install-url"`,
		`value="https://example.test/api/mcp/bundle?token=secret-value"`,
		`value="https://example.test/api/mcp/install?name=memory&amp;token=secret-value&amp;url=https%3A%2F%2Fexample.test%2Fmcp"`,
		"Bundle link (private — contains this key)",
		"Install link (private — contains this key)",
		"Copy link",
	)
	// The key-bearing URLs stay in the read-only inputs; inlining them into a
	// clipboardCopyText onclick would put the key in the markup twice.
	assertNotContains(t, html, `clipboardCopyText(&#39;https://example.test`)
}

func TestSecretRevealModalNounAndTestID(t *testing.T) {
	var p SecretRevealProps
	p.Heading = "Token created"
	p.SecretID = "api-token-secret"
	p.SecretTestID = "token-secret-panel"
	p.Secret = "tok"
	p.DialogID = "d"
	p.Noun = "value"

	html := renderHTML(t, SecretRevealModal(p))
	assertContains(t, html,
		"This value is shown only once. Store it somewhere safe.",
		`data-testid="token-secret-panel"`,
	)
	// AutoOpen is false, so the client must not auto-open this dialog.
	assertNotContains(t, html, "data-dialog-autoopen", "Client setup")
}

func TestSecretRevealModalDismissLink(t *testing.T) {
	var p SecretRevealProps
	p.Heading = "Token created"
	p.SecretID = "api-token-secret"
	p.Secret = "tok"
	p.DialogID = "api-token-reveal-modal"
	p.Noun = "value"
	p.DismissHref = "/settings/tokens"
	p.AutoOpen = true

	html := renderHTML(t, SecretRevealModal(p))
	assertContains(t, html,
		`<a href="/settings/tokens"`,
		"Done — I've saved the key",
		`data-dialog-autoopen="true"`,
	)
}

// --- form ---

func TestToggleFieldRendersToggleRow(t *testing.T) {
	html := renderHTML(t, ToggleField("enabled", "Enable voice", "Master switch for voice.", true, templ.Attributes{"hx-post": "/settings/voice/enabled"}))
	assertContains(t, html,
		`id="enabled"`,
		`name="enabled"`,
		`class="toggle"`,
		"checked",
		"Enable voice",
		`data-tip="Master switch for voice."`,
		`hx-post="/settings/voice/enabled"`,
	)
}

func TestToggleFieldOmitsEmptyTip(t *testing.T) {
	html := renderHTML(t, ToggleField("enabled", "Enable voice", "", false, nil))
	assertNotContains(t, html, "data-tip", "checked", "aria-describedby")
}

// TestToggleFieldTipIsDescribedBySwitch pins #2393: the tip stays a visual
// tooltip, but a real visually-hidden copy is referenced by the switch so
// screen-reader and keyboard users get the explanation. The copy sits outside
// the <label> so it cannot join the switch's accessible name.
func TestToggleFieldTipIsDescribedBySwitch(t *testing.T) {
	const tip = "Master switch for voice."
	html := renderHTML(t, ToggleField("enabled", "Enable voice", tip, true, nil))

	if !strings.Contains(html, `aria-describedby="toggle-tip-enabled"`) {
		t.Errorf("switch must reference its tip with aria-describedby:\n%s", html)
	}
	descAt := strings.Index(html, `id="toggle-tip-enabled"`)
	if descAt == -1 {
		t.Fatalf("tip description element not found:\n%s", html)
	}
	labelEnd := strings.Index(html, "</label>")
	if labelEnd == -1 || descAt < labelEnd {
		t.Errorf("the tip description must follow the label, outside it:\n%s", html)
	}
	if !strings.Contains(html[descAt:], `class="sr-only"`) {
		t.Error("the description must be visually hidden, not a visible paragraph")
	}
	if !strings.Contains(html[descAt:], ">"+tip+"<") {
		t.Error("the description element must contain the tip text")
	}
	if !strings.Contains(html, `data-tip="`+tip+`"`) {
		t.Error("the visual tooltip must remain for pointer users")
	}
}

// TestToggleFieldWiringStaysOnTheSwitch pins the handoff to form.ToggleInput
// (#314). The wrapper now passes one Attrs map to a bare control that forces no
// id, so the wiring the hand-rolled markup used to emit is assembled in the
// wrapper: the name-derived id, the tip reference and the caller's htmx wiring
// must all land on the <input> itself, exactly once.
func TestToggleFieldWiringStaysOnTheSwitch(t *testing.T) {
	html := renderHTML(t, ToggleField("enabled", "Enable voice", "Master switch for voice.", true,
		templ.Attributes{
			"hx-post":    "/settings/voice/enabled",
			"hx-trigger": "change",
			// A caller-supplied id must not win: the component owns the
			// name-derived one, which is what the old markup produced too.
			"id": "caller-supplied",
		}))

	start := strings.Index(html, "<input")
	if start == -1 {
		t.Fatalf("no switch rendered:\n%s", html)
	}
	end := strings.Index(html[start:], ">")
	if end == -1 {
		t.Fatalf("switch tag is not terminated:\n%s", html)
	}
	tag := html[start : start+end]
	for _, want := range []string{
		`type="checkbox"`,
		`name="enabled"`,
		`id="enabled"`,
		`checked`,
		`aria-describedby="toggle-tip-enabled"`,
		`hx-post="/settings/voice/enabled"`,
		`hx-trigger="change"`,
	} {
		if !strings.Contains(tag, want) {
			t.Errorf("switch tag lacks %s:\n%s", want, tag)
		}
	}
	if strings.Contains(html, "caller-supplied") {
		t.Error("a caller-supplied id must not replace the component's name-derived id")
	}
	// The switch id and the tip's description id; nothing else may carry one.
	if got := strings.Count(html, `id="`); got != 2 {
		t.Errorf("want exactly 2 id attributes (switch + tip description), got %d:\n%s", got, html)
	}
}

func TestSelectOptionGroups(t *testing.T) {
	groups := []SelectOptionGroup{
		{Label: "openai", Options: []SelectOption{
			{Value: "openai/gpt-4o", Label: "gpt-4o"},
			{Value: "openai/o3", Label: "o3", Selected: true},
		}},
		{Label: "anthropic", Options: []SelectOption{
			{Value: "anthropic/claude", Label: "claude"},
		}},
	}
	html := renderHTML(t, SelectOptionGroups(groups))
	assertContains(t, html,
		`<optgroup label="openai">`,
		`<optgroup label="anthropic">`,
		`<option value="openai/gpt-4o">gpt-4o</option>`,
		`<option value="openai/o3" selected>o3</option>`,
		`<option value="anthropic/claude">claude</option>`,
	)
}

func TestSaveChangesButtonRendersSubmitContract(t *testing.T) {
	html := renderHTML(t, SaveChangesButton())
	assertContains(t, html,
		`type="submit"`,
		"memory-save-btn",
		"lucide--save",
		"loading loading-spinner",
		"Save changes",
	)
}

// --- nav ---

func TestSubNavRendersItemsWithActiveState(t *testing.T) {
	html := renderHTML(t, subNavFixture())
	assertContains(t, html,
		`aria-label="Agent sections"`,
		`href="/agents/a1"`,
		`aria-current="page"`,
		"Dashboard",
		"Sandbox",
	)
}

func TestSubNavItemActiveAndInactive(t *testing.T) {
	active := renderHTML(t, SubNavItem("/agents/a1", true, "lucide--layout-dashboard", "Dashboard"))
	assertContains(t, active, `bg-base-200 font-medium text-base-content`, `aria-current="page"`, "text-primary")

	inactive := renderHTML(t, SubNavItem("/agents/a1", false, "lucide--layout-dashboard", "Dashboard"))
	assertContains(t, inactive, `text-muted-strong`, "text-muted-faint")
	assertNotContains(t, inactive, `aria-current="page"`)
}

func TestSettingsRailRendersItemsAndActive(t *testing.T) {
	items := []RailItem{
		{Key: "general", Href: "/settings", Icon: "lucide--settings", Label: "General"},
		{Custom: templ.Raw(`<div class="custom-group">group</div>`)},
		{Key: "voice", Href: "/settings/voice", Icon: "lucide--mic", Label: "Voice"},
	}
	html := renderHTML(t, SettingsRail("Settings sections", "voice", items))
	assertContains(t, html,
		`aria-label="Settings sections"`,
		`href="/settings"`,
		`href="/settings/voice" aria-current="page"`,
		"General",
		"Voice",
		"custom-group",
		"group",
	)
	// The inactive plain item is not marked current.
	assertNotContains(t, html, `href="/settings" aria-current="page"`)
}

// --- badge / chip / panel ---

func TestStatusBadgeRendersIntentAndIcon(t *testing.T) {
	html := renderHTML(t, StatusBadge("draft", ui.BadgeWarning, "lucide--triangle-alert"))
	assertContains(t, html, "badge", "badge-warning", "badge-sm", "lucide--triangle-alert", "draft")
}

func TestMetaChipRendersIconAndText(t *testing.T) {
	html := renderHTML(t, MetaChip("lucide--wrench", "3 tools"))
	assertContains(t, html, `class="inline-flex items-center gap-1"`, "lucide--wrench", "size-3.5", "3 tools")
}

func TestPanelCardRendersStandardTreatment(t *testing.T) {
	html := renderHTML(t, PanelCard("", nil))
	assertContains(t, html, `class="card bg-base-100 edge-line"`, "card-body memory-density-comfortable")
}

func TestPanelCardAppendsAccentClass(t *testing.T) {
	html := renderHTML(t, PanelCard("border-primary/20", templ.Attributes{"data-testid": "token-secret-panel"}))
	assertContains(t, html,
		`class="card bg-base-100 edge-line border-primary/20"`,
		`data-testid="token-secret-panel"`,
	)
}

func TestPanelCardOptReplacesSurfaceAndDropsBorder(t *testing.T) {
	html := renderHTML(t, PanelCard("", nil, PanelCardOpt{
		BodyClass: "gap-2",
		Surface:   ui.CardSurfaceBase200,
		Border:    ui.CardBorderNone,
	}))
	assertContains(t, html, "bg-base-200", "card-body gap-2")
	for _, unwanted := range []string{"bg-base-100", "edge-line", "memory-density-comfortable"} {
		if strings.Contains(html, unwanted) {
			t.Errorf("PanelCardOpt must replace the default %q, got: %s", unwanted, html)
		}
	}
}

// --- list ---

func TestLinkRowRendersLinkAndMeta(t *testing.T) {
	html := renderHTML(t, LinkRow(templ.SafeURL("/objects/o1"), templ.Raw(`<span class="leading-slot"></span>`), "Object one", "person", LinkRowOpts{
		Attrs:   templ.Attributes{"data-testid": "object-row"},
		Details: templ.Raw(`<a class="details-slot" href="/sources/s1">Source one</a>`),
	}))
	assertContains(t, html,
		`href="/objects/o1"`,
		"leading-slot",
		"Object one",
		"person",
		"lucide--chevron-right",
		`data-testid="object-row"`,
		"details-slot",
	)
}

// TestLinkRowMarksDataHrefRowClickable pins two things a data-href row needs
// (#744): the row root advertises that it is a tap target beyond its anchor,
// and the class computation is executed rather than rendered. templ treats a
// bare Go statement inside a markup block as markup, so a misplaced
// `rowClass += …` ships as visible text between rows; the pointer assertion
// alone would not catch it, the literal check does.
func TestLinkRowMarksDataHrefRowClickable(t *testing.T) {
	html := renderHTML(t, LinkRow(templ.SafeURL("/documents/d1"), ui.IconSpan("lucide--file-text", "size-4"), "Spec", "12 chunks", LinkRowOpts{
		Attrs: templ.Attributes{"data-href": "/documents/d1"},
	}))

	if !strings.Contains(html, "cursor-pointer") {
		t.Errorf("data-href row is a tap target but does not show a pointer:\n%s", html)
	}
	if strings.Contains(html, "rowClass") {
		t.Errorf("class computation rendered as text:\n%s", html)
	}
}

// TestLinkRowKeepsTrailingAndDetailsOutsideAnchor pins the a11y contract the
// documents list depends on (#744): an anchor may not contain interactive
// content, so a row's trailing control (a delete form) and its details band (a
// source link) render outside the row link.
func TestLinkRowKeepsTrailingAndDetailsOutsideAnchor(t *testing.T) {
	html := renderHTMLWithChildren(t,
		LinkRow(templ.SafeURL("/objects/o1"), ui.IconSpan("lucide--file-text", "size-4"), "Object one", "person", LinkRowOpts{
			Details: templ.Raw(`<a class="details-slot" href="/sources/s1">Source one</a>`),
		}),
		`<form class="trailing-slot"></form>`,
	)

	open := strings.Index(html, "<a ")
	if open < 0 {
		t.Fatalf("the row rendered no anchor:\n%s", html)
	}
	end := strings.Index(html[open:], "</a>")
	if end < 0 {
		t.Fatalf("the row anchor never closes:\n%s", html)
	}
	anchorEnd := open + end + len("</a>")
	for _, outside := range []string{`class="trailing-slot"`, `class="details-slot"`} {
		if i := strings.Index(html, outside); i < anchorEnd {
			t.Errorf("%s renders inside the row anchor; only the title block may be inside it:\n%s", outside, html)
		}
	}
}

// TestLinkRowSpreadsLinkAttrsOnAnchor pins LinkRowOpts.LinkAttrs: the hooks a
// page's JS keys on when the row is opened belong on the anchor, not on the row
// root — a hook on the root would also match clicks that land on the trailing
// controls and hijack them (#756, the inbox's mark-read-on-open).
func TestLinkRowSpreadsLinkAttrsOnAnchor(t *testing.T) {
	html := renderHTMLWithChildren(t,
		LinkRow(templ.SafeURL("/chat?c=conv-1"), ui.IconSpan("lucide--bot", "size-4"), "Agent needs your input", "today", LinkRowOpts{
			Attrs:     templ.Attributes{"data-notification-id": "n1"},
			LinkAttrs: templ.Attributes{"data-notification-open": true, "data-notif-id": "n1"},
		}),
		`<button type="button" data-notif-action="read"></button>`,
	)

	open := strings.Index(html, "<a ")
	if open < 0 {
		t.Fatalf("the row rendered no anchor:\n%s", html)
	}
	end := strings.Index(html[open:], "</a>")
	if end < 0 {
		t.Fatalf("the row anchor never closes:\n%s", html)
	}
	anchor := html[open : open+end+len("</a>")]
	for _, want := range []string{"data-notification-open", `data-notif-id="n1"`} {
		if !strings.Contains(anchor, want) {
			t.Errorf("anchor missing link attr %q:\n%s", want, anchor)
		}
	}
	root := html[:strings.Index(html, ">")+1]
	if strings.Contains(root, "data-notification-open") {
		t.Errorf("link attr leaked onto the row root, where it would also match trailing-control clicks:\n%s", root)
	}
}

// TestLinkRowWithoutHrefRendersNoAnchor pins LinkRow's untargeted mode: an empty
// href is a row that opens nothing (an inbox notification with no deep link), so
// it renders the same slots with no anchor and no chevron — a link that goes
// nowhere must not be in the tab order or advertise navigation.
func TestLinkRowWithoutHrefRendersNoAnchor(t *testing.T) {
	html := renderHTML(t, LinkRow(templ.SafeURL(""), ui.IconSpan("lucide--key-round", "size-4"), "Role changed", "yesterday", LinkRowOpts{
		Attrs:   templ.Attributes{"data-notification-id": "n2"},
		Details: templ.Raw(`<span class="details-slot"></span>`),
	}))

	if strings.Contains(html, "<a ") {
		t.Errorf("a row with no target rendered an anchor:\n%s", html)
	}
	assertNotContains(t, html, "lucide--chevron-right")
	assertContains(t, html,
		"Role changed",
		"yesterday",
		`data-notification-id="n2"`,
		"details-slot",
	)
}

// TestStatusBadgeBusyRendersSpinner pins the liveness prefix: the badge keeps its
// status treatment and gains a spinner while an agent is executing the item.
// Idle badges must stay free of it, so "working" cannot be inferred from every
// badge's markup.
func TestStatusBadgeBusyRendersSpinner(t *testing.T) {
	busy := renderHTML(t, StatusBadge("ready", ui.BadgeNeutral, "", StatusBadgeOpts{Busy: true}))
	assertContains(t, busy,
		"badge-neutral",
		"lucide--loader-circle",
		"animate-spin",
		`title="An agent is working on this"`,
		"ready",
	)

	idle := renderHTML(t, StatusBadge("ready", ui.BadgeNeutral, ""))
	if strings.Contains(idle, "lucide--loader-circle") {
		t.Fatal("an idle status badge must not carry the busy spinner")
	}
}

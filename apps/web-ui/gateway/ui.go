package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-h/templ"
	components "github.com/emergent-company/emergent.memory/apps/web-ui/components"
	"github.com/emergent-company/go-daisy/components/layout"
	ui "github.com/emergent-company/go-daisy/components/ui"
	"github.com/emergent-company/go-daisy/render"
	"github.com/emergent-company/go-daisy/shared"
	"github.com/labstack/echo/v4"
	"golang.org/x/sync/errgroup"
)

// appBrand is the product name rendered in the browser title, the standalone
// web-app title, and the navigation brand label.
const appBrand = "Memory"

// pageTitle builds the browser <title> for a page. It trims and drops blank
// segments, appends the brand last, and joins everything with " — " so every
// page ends with the same pageTitle("<label>") shape.
func pageTitle(segments ...string) string {
	parts := make([]string, 0, len(segments)+1)
	for _, s := range segments {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	parts = append(parts, appBrand)
	return strings.Join(parts, " — ")
}

// pageTestID derives a stable data-testid anchor for the main content root from
// the page title's first segment: "Agents — Memory" → "page-agents". Used by the
// e2e suite to navigate deterministically (see tests/e2e/README.md).
func pageTestID(title string) string {
	seg := title
	if i := strings.Index(title, " — "); i >= 0 {
		seg = title[:i]
	}
	var b strings.Builder
	b.WriteString("page-")
	dash := false
	for _, r := range strings.ToLower(seg) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}

// sidebarGroups returns the app navigation for a project-context page, with
// every href prefixed by the page's scope base (/o/{org}/p/{project}). Active
// state is derived per request via layout.ActiveSidebarGroups. isOrgAdmin gates
// the Backups entry (org-scoped backups require org_admin of the active
// project's owning org — see #997); it is threaded in by page() from the
// caller's access tree.
//
// Groups: ungrouped top-level entries, Work, Agents, Memory (graph/content
// surfaces) and Project (the /settings hub family plus back office entries).
// Project-scoped settings live under the "Project" group headed by a
// "Settings" item, so the group label and its landing page never read as the
// same thing twice.
func sidebarGroups(base string, isOrgAdmin bool) []layout.SidebarGroup {
	return sidebarGroupsWithWarn(base, isOrgAdmin, sidebarWarns{})
}

// marketSidebarItems builds the external Marketplace entries from config. The
// primary market is labelled "Marketplace"; additional trusted issuers are
// labelled by environment (dev/prod) so no two entries share an accessible
// name. Returns nil when no market URL is configured, which hides the entry.
func (s *Server) marketSidebarItems() []layout.SidebarItem {
	if s.cfg.MarketURL == "" {
		return nil
	}
	issuers := make([]string, 0, len(s.cfg.MarketTrustedIssuers)+1)
	issuers = append(issuers, s.cfg.MarketURL)
	seen := map[string]struct{}{s.cfg.MarketURL: {}}
	for _, issuer := range s.cfg.MarketTrustedIssuers {
		if _, dup := seen[issuer]; dup {
			continue
		}
		seen[issuer] = struct{}{}
		issuers = append(issuers, issuer)
	}

	usedLabels := make(map[string]struct{}, len(issuers))
	items := make([]layout.SidebarItem, 0, len(issuers))
	for i, issuer := range issuers {
		label := "Marketplace"
		if i > 0 {
			label = marketIssuerLabel(issuer)
		}
		if _, dup := usedLabels[label]; dup {
			label = label + " — " + marketIssuerHost(issuer)
		}
		usedLabels[label] = struct{}{}
		items = append(items, layout.SidebarItem{
			Label: label,
			Href:  issuer,
			Icon:  "lucide--store",
		})
	}
	return items
}

// sidebarExternalLinks is the sidebar's bottom block: external destinations in
// reading order — the Marketplace entries, then the documentation site. Both are
// off-instance, so the template renders them as plain anchors in a new tab and
// never lets htmx swap them into #main-content.
//
// Empty is the normal self-hosted default: an instance with no market and no
// docs host renders no block at all, rather than a row of links to nowhere.
func (s *Server) sidebarExternalLinks() []layout.SidebarItem {
	items := s.marketSidebarItems()
	if s.cfg.DocsURL != "" {
		// marketSidebarItems returns a slice it built itself, so appending here
		// cannot write into shared state.
		items = append(items, layout.SidebarItem{
			Label: "Docs",
			Href:  s.cfg.DocsURL,
			Icon:  "lucide--book-open",
		})
	}
	return items
}

// marketIssuerLabel derives the secondary-entry label from the issuer host.
// The dev market host carries the environment in a `.dev.` label, so a bare
// "dev." prefix is not enough: any host with a `.dev.` segment (or a leading
// `dev.`) is the dev environment.
func marketIssuerLabel(issuer string) string {
	host := marketIssuerHost(issuer)
	if host == "dev" || strings.HasPrefix(host, "dev.") || strings.Contains(host, ".dev.") {
		return "Marketplace (dev)"
	}
	return "Marketplace (prod)"
}

func marketIssuerHost(issuer string) string {
	if u, err := url.Parse(issuer); err == nil {
		return strings.ToLower(u.Hostname())
	}
	return issuer
}

// sidebarSettingsHref reports whether href points at the sidebar's Settings hub
// for any link base — "/settings" unscoped, "/o/{org}/settings" for an org
// scope, "/o/{org}/p/{project}/settings" for a project scope. It exists so the
// no-provider warning binds to the hub without depending on the base value (a
// base is always prepended by sidebarGroupsWithWarn). A plain suffix test is
// not enough: the same nav also carries "<base>/work/settings" (Work Settings)
// and settings sub-pages such as "<base>/settings/approvals".
func sidebarSettingsHref(href string) bool {
	path := href
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	if path == "/settings" {
		return true
	}
	if m := scopePathRe.FindStringSubmatch(path); m != nil {
		rest := m[3]
		if rest == "" {
			rest = "/"
		}
		return rest == "/settings"
	}
	return false
}

// sidebarWarns carries the per-project attention counts the sidebar renders as
// badges. Each is computed best-effort by page(): a failed lookup hides its
// badge rather than failing the render.
type sidebarWarns struct {
	// Documents counts document-related terminal failures.
	Documents int
	// Budget is the budget attention level: "" (nothing to say), "warning"
	// (a capped window crossed its alert threshold) or "exhausted" (a cap was
	// hit, so agent runs are blocked).
	Budget string
	// Approvals counts human-input items waiting on the Approvals page:
	// pending tool approvals plus unanswered agent questions.
	Approvals int
}

// sidebarGroupsWithWarn is sidebarGroups plus the attention badges: Approvals
// (pending human-input count), Documents (terminal failure count) and Usage
// (budget level). The Documents badge counts document-related terminal failures
// only; other areas surface in the Documents panel and can earn their own badge
// later.
func sidebarGroupsWithWarn(base string, isOrgAdmin bool, warns sidebarWarns) []layout.SidebarGroup {
	return sidebarGroupsWithMarket(base, isOrgAdmin, warns)
}

// sidebarGroupsWithMarket is sidebarGroupsWithWarn plus the external marketplace
// entries, which the page layer derives from config.
func sidebarGroupsWithMarket(base string, isOrgAdmin bool, warns sidebarWarns) []layout.SidebarGroup {
	documentsItem := layout.SidebarItem{Label: "Documents", Href: base + "/documents", Icon: "lucide--file-text"}
	if warns.Documents > 0 {
		documentsItem.Warn = sidebarWarnBadge(warns.Documents)
	}
	usageItem := layout.SidebarItem{Label: "Usage", Href: base + "/usage", Icon: "lucide--chart-column"}
	if warns.Budget != "" {
		usageItem.Warn = sidebarBudgetBadge(warns.Budget)
	}
	approvalsItem := layout.SidebarItem{Label: "Approvals", Href: base + "/settings/approvals", Icon: "lucide--shield-check"}
	if warns.Approvals > 0 {
		approvalsItem.Warn = sidebarApprovalsBadge(warns.Approvals)
	}
	memoryItems := []layout.SidebarItem{
		// Search is the Memory group's landing page: it browses every object
		// memory stores and searches document text in one surface, so it is what
		// "Memory" means as a destination. It stays first for that reason — the
		// group crumb on every Memory page points here (navGroupHref is derived
		// from the first item), and the object trail's own "Objects" root folds
		// into it because they land on the same page.
		{Label: "Search", Href: base + "/search", Icon: "lucide--search"},
		{Label: "Embeddings", Href: base + "/embeddings", Icon: "lucide--scan-line"},
		{Label: "Schema", Href: base + "/schema", Icon: "lucide--git-branch"},
		{Label: "Blueprints", Href: base + "/blueprints", Icon: "lucide--library"},
		documentsItem,
		{Label: "Data Sources", Href: base + "/data-sources", Icon: "lucide--cloud"},
	}
	projectItems := []layout.SidebarItem{
		// The /settings hub is labelled "Settings" so the group label (Project)
		// and its landing page do not read as the same thing twice.
		{Label: "Settings", Href: base + "/settings", Icon: "lucide--settings"},
		{Label: "Members", Href: base + "/settings/members", Icon: "lucide--users"},
		{Label: "API Tokens", Href: base + "/settings/tokens", Icon: "lucide--key-round"},
		{Label: "MCP Servers", Href: base + "/settings/mcp-servers", Icon: "lucide--server"},
		{Label: "MCP Registry", Href: base + "/settings/mcp-registry", Icon: "lucide--globe"},
	}
	projectItems = append(projectItems, usageItem)
	if isOrgAdmin {
		// Backups are org-scoped and org_admin-gated (see #997). Hiding the
		// entry beats landing a non-admin on a page that degrades to an error.
		projectItems = append(projectItems, layout.SidebarItem{Label: "Backups", Href: base + "/backups", Icon: "lucide--archive"})
	}
	topItems := []layout.SidebarItem{
		approvalsItem,
		{Label: "Chat", Href: base + "/chat", Icon: "lucide--messages-square"},
		{Label: "Sessions", Href: base + "/sessions", Icon: "lucide--history"},
	}
	return []layout.SidebarGroup{
		{
			// Ungrouped top-level entries: pulled out of their groups to sit
			// at the very top of the sidebar.
			Items: topItems,
		},
		{
			Label: "Work",
			Items: []layout.SidebarItem{
				{Label: "Board", Href: base + "/work/board", Icon: "lucide--kanban-square"},
				// Insights is the board's peer: same Work group, stats instead of
				// items. lucide--chart-column matches the "numbers over time"
				// reading and is already used elsewhere in the gateway.
				{Label: "Insights", Href: base + "/work/insights", Icon: "lucide--chart-column"},
				// "Work Settings": the Project group's landing entry is also
				// labelled "Settings", and two nav links sharing one accessible
				// name is ambiguous for screen readers and role-name selectors.
				{Label: "Work Settings", Href: base + "/work/settings", Icon: "lucide--list-checks"},
			},
		},
		{
			Label: "Agents",
			Items: []layout.SidebarItem{
				{Label: "Agents", Href: base + "/agents", Icon: "lucide--bot"},
				{Label: "Schedules", Href: base + "/schedules", Icon: "lucide--calendar-clock"},
				{Label: "Skills", Href: base + "/skills", Icon: "lucide--sparkles"},
			},
		},
		{
			Label: "Memory",
			Items: memoryItems,
		},
		{
			Label: "Project",
			Items: projectItems,
		},
	}
}

// orgSidebarGroups returns the organization-scoped navigation shown when an
// organization (not a project) is the active context. Links are path-scoped to
// the org scope base (/o/{org}); the Settings hub holds the tool overrides and
// the delete-org danger zone. isOrgAdmin gates the Members entry (the page
// exposes whole-org member PII, org_admin-only per #1015).
func orgSidebarGroups(base string, isOrgAdmin bool) []layout.SidebarGroup {
	return orgSidebarGroupsWithMarket(base, isOrgAdmin)
}

func orgSidebarGroupsWithMarket(base string, isOrgAdmin bool) []layout.SidebarGroup {
	items := []layout.SidebarItem{
		{Label: "Projects", Href: base, Icon: "lucide--folder"},
	}
	if isOrgAdmin {
		items = append(items, layout.SidebarItem{Label: "Members", Href: base + "/members", Icon: "lucide--users"})
	}
	items = append(items, layout.SidebarItem{Label: "Settings", Href: base + "/settings", Icon: "lucide--settings"})
	return []layout.SidebarGroup{{Label: "Organization", Items: items}}
}

// partialWithTitle prefixes an hx-boost partial fragment with a <title> element
// so htmx keeps document.title in sync during in-page navigation. Partial
// responses have no <head> (the shell's title lives there), and htmx extracts
// the first <title> from a swapped response and applies it to document.title
// before the innerHTML swap — without this, tab titles go stale on every
// boosted navigation. The title is HTML-escaped (labels can carry user text).
func partialWithTitle(title string, content templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		if _, err := io.WriteString(w, "<title>"+template.HTMLEscapeString(title)+"</title>"); err != nil {
			return err
		}
		return content.Render(ctx, w)
	})
}

// toastDurationMs is the auto-dismiss timeout for a toast kind. Error toasts
// are persistent (0 = the queue renders a close button and keeps them until it
// is used); every other kind auto-dismisses. Mirror any change in app.js's
// toastDuration so server- and client-originated toasts agree.
func toastDurationMs(kind string) int {
	if kind == "error" {
		return 0
	}
	return 4200
}

// flashToast renders PRG feedback (create/update/delete flows) as a toast.
// Navigation is hx-boosted (in-place swaps), so the message must reach the
// Alpine toast queue two ways:
//  1. when the shell is already loaded (boosted swap), push straight into the
//     #toast-container Alpine queue;
//  2. on a full page load the Alpine runtime is not up yet when this inline
//     script runs, so fall back to stashing under the "memory-toast" key that
//     app.js's flushStashedToast reads on DOMContentLoaded.
//
// Errors are persistent (duration 0, dismissed via the toast's close button);
// all other kinds auto-dismiss — see toastDurationMs.
//
// Go's encoding/json escapes < as \u003c, so message text cannot break out of
// the <script> block.
func flashToast(kind, message string) templ.Component {
	payload, err := json.Marshal(map[string]any{
		"kind":     kind,
		"message":  message,
		"duration": toastDurationMs(kind),
	})
	if err != nil {
		payload = []byte(`{"kind":"info","message":"","duration":4200}`)
	}
	encoded, err := json.Marshal(string(payload))
	if err != nil {
		encoded = []byte(`""`)
	}
	script := `(function(){try{var p=JSON.parse(` + string(encoded) + `);var c=document.getElementById("toast-container");if(c&&window.Alpine){var q=window.Alpine.$data(c);if(q&&q.add){q.add({type:p.kind,message:p.message,duration:p.duration});return;}}sessionStorage.setItem("memory-toast",JSON.stringify(p));}catch(e){}})();`
	return templ.Raw(`<script type="text/javascript">` + script + `</script>`)
}

// redirectWithError redirects to path, carrying the real error message as ?err=
// so the target page can surface it instead of a generic "operation failed".
//
// It goes through redirectAfterMutation rather than c.Redirect because every
// mutation form in the shell is hx-boosted: a plain 303 is followed inside the
// XHR and htmx pushes the followed URL, which has no fragment — the reader
// lands at the top of the target page even when the flash is about a card
// further down. redirectAfterMutation emits HX-Redirect for an htmx request (a
// real navigation, fragment intact) and a 303 for a plain one; scopeLocation
// scopes whichever header that produces.
//
// The error param is inserted before any #fragment. Appending it after the
// fragment would put it inside the fragment, which is never sent to the server,
// so the flash would be lost.
//
// When path already carries a query (e.g. a form selector like
// ?providerType=google_drive&method=credentials), the error is appended with
// `&` so the existing params are preserved and the URL stays well-formed.
func redirectWithError(c echo.Context, path string, err error) error {
	fragment := ""
	if i := strings.IndexByte(path, '#'); i >= 0 {
		path, fragment = path[:i], path[i:]
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	redirectAfterMutation(c, path+sep+"err="+url.QueryEscape(err.Error())+fragment)
	return nil
}

// flashError decodes the ?err= query param into an error for PRG flash feedback.
// "1" is the legacy sentinel for a generic failure; any other value is the
// actual error message surfaced by redirectWithError.
func flashError(c echo.Context) error {
	msg := c.QueryParam("err")
	if msg == "" {
		return nil
	}
	if msg == "1" {
		return fmt.Errorf("operation failed")
	}
	return fmt.Errorf("%s", msg)
}

// flashParam maps one PRG query param to the flash message shown when it is set.
type flashParam struct {
	key string
	msg string
}

// flashFromQuery returns the flash message for the first non-empty query param
// among params, in slice order (which preserves the precedence of the prior
// switch statements — only one param is set by a given PRG flow, so order only
// matters if a malformed URL sets several). It returns "" when none are set.
// The ?err= path is separate: flashError decodes it into FlashErr.
func flashFromQuery(c echo.Context, params []flashParam) string {
	for _, p := range params {
		if c.QueryParam(p.key) != "" {
			return p.msg
		}
	}
	return ""
}

// page renders content through the go-daisy render package. Full browser
// loads and htmx history restores (browser back/forward) get the sidebar
// shell; inline HTMX partials (sidebar navigation, boosted links) get the bare
// content for swapping into #main-content.
//
// History restores must return the full shell. htmx v4 restores by selecting
// the [hx-history-elt] element out of the response (see hx-history-elt on
// <main>) and outerSync-swapping it into #main-content. A bare fragment has no
// such element, so the swap would fail; without an hx-history-elt at all htmx
// falls back to targeting document.body, whose outerSync swap replaces the
// stylesheet <link> and scripts that live in <body> (ui.templ), leaving a
// partial page with no CSS or JS.
func (s *Server) page(c echo.Context, title string, content templ.Component) error {
	w, r := c.Response().Writer, c.Request()
	// Scope base for link generation and the pre-rewrite path for sidebar
	// active-state matching. Both come from the scope stashed by scopeRewrite;
	// an unscoped request leaves the content base empty (legacy absolute links).
	linkBase := ""
	activePath := r.URL.Path
	if rs, ok := scopeFromContext(r.Context()); ok {
		linkBase = rs.base()
		if rs.OriginalPath != "" {
			activePath = rs.OriginalPath
		}
	}
	r = r.WithContext(withLinkBase(r.Context(), linkBase))
	if render.IsPartial(r) {
		// The shell navigates via hx-boost (in-place swaps), so the <title>
		// lives only in the full page's <head> — partials would otherwise leave
		// document.title stale on every navigation. htmx extracts the first
		// <title> from a swapped response and applies it to document.title, so
		// the partial carries one alongside the content.
		s.renderScoped(w, r, partialWithTitle(title, content), linkBase)
		return nil
	}
	agents, err := s.memory.ListAgentDefinitions(c.Request().Context())
	captureError(err)
	assistant := s.assistantAgentID(c.Request().Context(), agents)
	// Tenancy chrome for the shell's project switcher (best-effort, same
	// style as the agents fetch above): projects/orgs for the dropdown, the
	// active project resolved against the list — from the session when one is
	// attached, else the server's static MemoryProjectID (dev/API-key mode) —
	// and its org name for the "Org / Project" trigger label.
	projects, err := s.memory.ListProjects(c.Request().Context())
	captureError(err)
	orgs, err := s.memory.ListOrgs(c.Request().Context())
	captureError(err)
	// The caller's org→project access tree supplies the org role used to gate
	// the Backups (project nav) and Members (org nav) sidebar entries. It is
	// threaded once per request (see orgAccessTree): the page-data builders
	// compute it first and page() reuses the cached result, so a render never
	// re-fetches it. A failure degrades to "not admin", which hides the gated
	// entries rather than surfacing an error (mirroring the org landing's
	// transfer affordance).
	tree, err := s.orgAccessTree(c)
	captureError(err)
	activeProjectID := ""
	var activeOrgID string
	if sc, ok := sessionContextFrom(c.Request().Context()); ok {
		activeProjectID = sc.ProjectID
		activeOrgID = sc.OrgID
	} else {
		activeProjectID = s.cfg.MemoryProjectID
	}
	var current *ProjectRef
	if activeProjectID != "" {
		for i := range projects {
			if projects[i].ID == activeProjectID {
				current = &projects[i]
				break
			}
		}
	}
	currentOrgName := ""
	if current != nil {
		currentOrgName = orgNameFor(orgs, current.OrgID)
	}
	// Active org for the org-context shell (picker trigger + org sidebar) and
	// the new-project modal's default org. Resolve from the session org whenever
	// it is set — including when a project is active (its org is the session
	// org) — so the modal defaults to the current project's org instead of
	// "Select an organization".
	var activeOrg *Org
	if activeOrgID != "" {
		for i := range orgs {
			if orgs[i].ID == activeOrgID {
				activeOrg = &orgs[i]
				break
			}
		}
	}
	// The project nav also renders on a global page (account, org list) when the
	// session has an active project, but those pages carry no scope prefix, so
	// linkBase is empty there. Emitting the nav with unscoped hrefs would 404
	// every click under the session-mode hard cut — hidden in practice because
	// boosted navigation keeps the previous page's scoped sidebar DOM until a
	// full load re-renders the shell. Carry the session's active project into the
	// *nav* base, i.e. the scope boosted navigation already preserves. The
	// content base stays linkBase: a global page's own forms and links (invite
	// accept/decline, org create) are deliberately global.
	navBase := linkBase
	suppressProjectNav := false
	if navBase == "" && activeProjectID != "" {
		orgID := activeOrgID
		if current != nil && current.OrgID != "" {
			orgID = current.OrgID
		}
		navBase = projectScopeURL(orgID, activeProjectID)
		// Never emit a project nav whose hrefs the session-mode hard cut would
		// 404: if no project base can be resolved for an unscoped page, drop the
		// nav entirely rather than fall back to flat links. (Dev mode has no
		// session and keeps its legacy unscoped links by design.)
		suppressProjectNav = navBase == "" && s.cfg.AuthMode == "session"
	}
	// Sidebar selection by context: project → project nav; org → org nav;
	// none → no sidebar (wizard / account pages). The governing org's admin
	// role (from the access tree) gates the Backups and Members entries.
	var groups []layout.SidebarGroup
	providersMissing := false
	if activeProjectID != "" && !suppressProjectNav {
		// The active project's owning org governs the Backups gate. Fall back
		// to the session org when the project list didn't resolve (best-effort).
		backupsOrgID := activeOrgID
		if current != nil {
			backupsOrgID = current.OrgID
		}
		// Documents badge: document-related terminal failures. Best-effort and
		// cached for 30s, so a page render does not run the aggregate every
		// time; a failure just hides the badge.
		documentsWarn := 0
		if report, err := s.cachedProcessingProblems(c.Request().Context()); err != nil {
			captureError(err)
		} else {
			documentsWarn = processingDocumentsCount(report)
		}
		// Budget badge: the Usage entry lights up when a capped window has
		// crossed its threshold (warning) or its cap (exhausted). Best-effort
		// and cached for 60s; a failure just hides the badge.
		budgetLevel := ""
		if state, err := s.cachedBudgetState(c.Request().Context()); err != nil {
			captureError(err)
		} else {
			budgetLevel = budgetBadgeLevel(state)
		}
		// Approvals badge: human-input items waiting (pending tool approvals
		// plus unanswered questions). Best-effort and cached for 30s; a failure
		// just hides the badge.
		approvalsPending := 0
		if n, err := s.cachedPendingInputCount(c.Request().Context()); err != nil {
			captureError(err)
		} else {
			approvalsPending = n
		}
		groups = layout.ActiveSidebarGroups(sidebarGroupsWithMarket(navBase, isOrgAdmin(tree, backupsOrgID), sidebarWarns{Documents: documentsWarn, Budget: budgetLevel, Approvals: approvalsPending}), activePath)
		// Warn in the settings nav when the active project has zero configured
		// LLM providers. Fail-safe helper: false on lookup errors.
		providersMissing = s.projectHasNoProviders(c.Request().Context())
	} else if activeOrgID != "" {
		// Org pages reached through the legacy /orgs/:id routes carry no scope
		// base; fall back to the canonical /o/{org} so the sidebar links are
		// still scoped. Scoped requests already have linkBase set.
		orgNavBase := linkBase
		if orgNavBase == "" {
			orgNavBase = "/o/" + activeOrgID
		}
		groups = layout.ActiveSidebarGroups(orgSidebarGroupsWithMarket(orgNavBase, isOrgAdmin(tree, activeOrgID)), activePath)
	}
	// Recent projects for the picker's "Recent" section (only when the user
	// has more than ten projects). Recent ids come from the durable cookie,
	// filtered to still-accessible projects.
	var recent []ProjectRef
	showRecent := len(projects) > 10
	if showRecent {
		if rc, ok := s.readRecentProjects(c); ok {
			var sub string
			if sc, ok := sessionContextFrom(c.Request().Context()); ok {
				sub = sc.Sub
			}
			for _, id := range rc.Recent[sub] {
				for i := range projects {
					if projects[i].ID == id {
						recent = append(recent, projects[i])
						break
					}
				}
			}
		}
	}
	// Signed-in identity for the account menu: show the menu for any session
	// with a known account sub, even when the session lacks a name/email
	// (Zitadel may not emit them). Fill the display name and email lazily from
	// the Memory profile when the IdP token omits them. Dev/API-key requests
	// have no session → no menu.
	var user *currentUser
	var accounts []currentUser
	if sc, ok := sessionContextFrom(c.Request().Context()); ok && sc.Sub != "" {
		user = &currentUser{Name: sc.Name, Email: sc.Email, Picture: resolveSelfAvatar(sc.AvatarOverrideURL, sc.Picture), Sub: sc.Sub}
		if user.Name == "" || user.Email == "" {
			if p, err := s.memory.GetProfile(c.Request().Context()); err == nil && p != nil {
				if user.Name == "" {
					user.Name = profileDisplayNameOf(p)
				}
				if user.Email == "" {
					user.Email = p.Email
				}
			}
		}
		if installID, ok := s.readInstallID(c); ok {
			for _, a := range s.reg().list(installID) {
				accounts = append(accounts, currentUser{Name: a.Name, Email: a.Email, Picture: resolveAvatar(a.AvatarOverrideURL, a.Picture), Sub: a.Sub})
			}
		}
	}
	// Compiled type name → human label for the chat client's citation sources.
	// Best-effort, like the fetches above: a failure degrades to an empty map, so
	// the client falls back to humanized type names rather than erroring. The
	// result is cached per project (objectTypeUIMap) so a full page render
	// doesn't pay a serial GetCompiledTypes HTTP GET on the critical path.
	objectTypes := s.objectTypeUIMap(c.Request().Context())
	// Unread notification count for the topbar bell (inbox subsystem).
	// Session-only and best-effort: dev/API-key mode has no bearer, and any
	// counts failure degrades to 0 so the shell still renders. The bell counts
	// the SAME scope the inbox is showing (account everywhere except the
	// project-scoped inbox), so the badge can never disagree with the list it
	// links to — see notificationUnread / inboxBellScope.
	unreadNotifications := 0
	if sc, ok := sessionContextFrom(c.Request().Context()); ok && sc.Sub != "" {
		bellScope, bellProject := s.inboxBellScope(c)
		unreadNotifications = s.notificationUnread(c.Request().Context(), bellScope, bellProject)
	}
	// Invitations addressed to the signed-in account, surfaced in the project
	// switcher (and counted on its trigger) so an invitee who is already signed
	// in discovers the invitation without digging the email out — the failure
	// mode that stranded an invited user on the org list. Session-only and
	// best-effort: no session means no invites to discover, and a fetch failure
	// degrades to an empty section rather than an error page.
	var pendingInvites []PendingInviteDto
	if sc, ok := sessionContextFrom(c.Request().Context()); ok && sc.Sub != "" {
		if invites, err := s.memory.ListPendingInvites(c.Request().Context()); err != nil {
			captureError(err)
		} else {
			pendingInvites = invites
		}
	}
	// Route the full page through renderScoped too: internal content links
	// (literal href/action/hx-* in the page templates) must carry the scope base
	// just like htmx partials, otherwise the first navigation after a full load
	// hits an unscoped app path and 404s under the session-mode hard cut.
	s.renderScoped(w, r, appShell(title, groups, s.sidebarExternalLinks(), providersMissing, agents, assistant, current, currentOrgName, activeOrg, groupProjectsByOrg(projects, orgs), orgs, recent, showRecent, unreadNotifications, pendingInvites, user, accounts, content, objectTypes, s.cfg.SentryDSN, s.cfg.SentryEnvironment, s.cfg.SentryTracesSampleRate, s.cfg.SentryReplaySessionSampleRate, s.cfg.SentryReplayOnErrorSampleRate, s.cfg.FeedbackOverlayURL, s.cfg.feedbackOverlayAPI(), s.cfg.feedbackOrder()), linkBase)
	return nil
}

// renderScoped renders a page or partial and rewrites its URL-bearing
// attributes to the request's scope base, so links and htmx/form actions stay
// in the active org/project context. It mirrors render.RenderPage /
// render.RenderPartial's headers (see those for the partial/history contract).
func (s *Server) renderScoped(w http.ResponseWriter, r *http.Request, content templ.Component, base string) {
	var buf bytes.Buffer
	if err := content.Render(r.Context(), &buf); err != nil {
		captureError(err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if render.IsPartial(r) {
		w.Header().Add("Vary", "HX-Request-Type, HX-Request")
	}
	_, _ = w.Write([]byte(rewriteScopedHTML(buf.String(), base)))
}

// currentProjectID returns the active project id for shell-level data
// attributes (e.g. the inbox client's active-project scope), or "" when no
// project is active.
func currentProjectID(p *ProjectRef) string {
	if p == nil {
		return ""
	}
	return p.ID
}

// currentOrgID returns the active org id for shell-level scope propagation:
// the active project's org when a project is active, else the active org.
func currentOrgID(p *ProjectRef, activeOrg *Org) string {
	if p != nil {
		return p.OrgID
	}
	if activeOrg != nil {
		return activeOrg.ID
	}
	return ""
}

// currentUserID returns the signed-in account's stable id for shell-level
// scope propagation (e.g. the assistant drawer's localStorage key), or "" in
// dev / API-key mode where no user session exists.
func currentUserID(u *currentUser) string {
	if u == nil {
		return ""
	}
	return u.Sub
}

// currentUser is the signed-in identity shown in the account menu.
type currentUser struct {
	Name    string
	Email   string
	Picture string // avatar URL, may be empty
	Sub     string // stable account id (Zitadel subject)
}

// initials returns the first letters of up to two space-separated words of
// name, uppercased ("Ada Lovelace" → "AL", "ada" → "A", "" → ""). Rune-safe:
// a multi-byte first character is kept whole.
func initials(name string) string {
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return ""
	}
	first, _ := utf8.DecodeRuneInString(fields[0])
	out := strings.ToUpper(string(first))
	if len(fields) > 1 {
		second, _ := utf8.DecodeRuneInString(fields[1])
		out += strings.ToUpper(string(second))
	}
	return out
}

// absoluteAvatarSrc reports whether an avatar value is already a usable URL:
// an absolute URL (scheme), a protocol-relative URL, a root-relative path, or a
// data URI. Anything else (e.g. a bare object key like "avatars/<uuid>.jpg") is
// not a URL and would resolve relative to the current page path.
func absoluteAvatarSrc(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "":
		return "", false
	case strings.HasPrefix(raw, "//"), strings.HasPrefix(raw, "/"),
		strings.Contains(raw, "://"), strings.HasPrefix(raw, "data:"):
		return raw, true
	default:
		return raw, false
	}
}

// avatarSrc returns a safe <img src> for an avatar value, or "" when the value
// cannot be served for the current request. Bare object keys and the gateway's
// own session-scoped avatar proxy (/api/user/avatar) are dropped for arbitrary
// accounts: that route always serves the signed-in user's photo, so replaying
// another account's URL would show the wrong image or 404. Absolute and
// root-relative URLs that are not the avatar proxy pass through unchanged.
func avatarSrc(raw string) string {
	v, ok := absoluteAvatarSrc(raw)
	if !ok || isAvatarProxyURL(v) {
		return ""
	}
	return v
}

// isAvatarProxyURL reports whether raw points at the gateway's own avatar proxy
// (/api/user/avatar; its query is a cache-buster, not an object selector). Only
// the signed-in user can be served from it, so it is not a portable avatar URL.
func isAvatarProxyURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return u.Path == "/api/user/avatar"
}

// selfAvatarSrc is avatarSrc for the signed-in user, whose relative key can be
// served by the authenticated avatar proxy (avatarProxy). The v parameter is a
// cache-buster; it does not select the object.
func selfAvatarSrc(raw string) string {
	if v, ok := absoluteAvatarSrc(raw); ok {
		return v
	}
	return "/api/user/avatar?v=" + url.QueryEscape(strings.TrimSpace(raw))
}

// resolveAvatar picks the avatar URL to display for an arbitrary cached
// account: the uploaded Memory photo (override) wins when present, else the IdP
// picture, else "" (initials). The upload's URL points at the session-scoped
// avatar proxy, so it is dropped for a cached account that is not active
// (avatarSrc); falling back to the IdP picture avoids rendering the active
// user's photo — or a 404 when that user has none.
func resolveAvatar(override, picture string) string {
	if v := avatarSrc(override); v != "" {
		return v
	}
	return avatarSrc(picture)
}

// resolveSelfAvatar is resolveAvatar for the signed-in user. Their uploaded
// photo URL points at the authenticated avatar proxy and is kept as-is: the
// proxy serves this session's own avatar, so the URL is valid. Without an
// upload, a relative IdP picture is the user's own memory avatar key and is
// routed through the same proxy.
func resolveSelfAvatar(override, picture string) string {
	if v, ok := absoluteAvatarSrc(override); ok {
		return v
	}
	if picture == "" {
		return ""
	}
	return selfAvatarSrc(picture)
}

// uiAgents renders the agents management page (list + create/edit/delete).
// The model catalog (derived from configured providers), the skill list, and
// the project's pinned default model are best-effort: the create/edit dialog
// falls back to a free-choice model list, an empty skill picker, and the
// generic "Auto — default model" label when any of them is unreachable.
func (s *Server) uiAgents(c echo.Context) error {
	ctx := c.Request().Context()
	var (
		agents          []AgentDefinitionSummary
		agentsErr       error
		providers       []ProjectProviderConfig
		providersErr    error
		defaultModel    string
		defaultModelErr error
	)
	// ?accepted=1 is where accepting an invitation lands (inviteAcceptPath):
	// confirm it on the page the invitee arrives at, not only in the switcher.
	var flashMsg string
	if c.QueryParam("accepted") != "" {
		flashMsg = "Invitation accepted."
	}
	var g errgroup.Group
	g.Go(func() error { agents, agentsErr = s.memory.ListAgentDefinitions(ctx); return nil })
	g.Go(func() error { providers, providersErr = s.memory.ListProjectProviders(ctx); return nil })
	g.Go(func() error {
		mc, err := s.memory.GetProjectModelConfig(ctx)
		if err != nil {
			defaultModelErr = err
			return nil
		}
		if mc != nil {
			defaultModel = mc.GenerativeModel
		}
		return nil
	})
	_ = g.Wait()
	if agentsErr != nil {
		return s.page(c, pageTitle("Agents"), AgentsPage(nil, nil, "", userFacingError(agentsErr), flashMsg))
	}
	captureError(providersErr)
	captureError(defaultModelErr)

	// Offer only configured providers' models — the global catalog includes
	// unconfigured providers, which would break chats.
	var models []Model
	if providersErr == nil {
		models = s.configuredGenerativeModels(ctx, providers)
	}

	// Per-agent model info rides on the list response now (memory reports
	// effectiveModel per summary), so there is no per-agent GET round-trip
	// here — the agents page renders the card grid straight from the list.
	return s.page(c, pageTitle("Agents"), AgentsPage(agents, models, defaultModel, nil, flashMsg))
}

// chatRailData loads the session-rail data (agents, agent appearance map, past
// conversations, and scheduled-run rows) shared by the full chat page and the
// /partial/chat-rail refresh endpoint. Each conversation row also carries its
// derived run bucket and pending-work counts (best-effort: a failed history
// fetch leaves the row at the "done" bucket with zero counts).
// includeArchived is forwarded to the conversation list so the rail's
// "Include archived" filter can reveal hidden sessions on refresh; the default
// (false) matches the list surfaces' exclude-archived contract (design D6).
func (s *Server) chatRailData(ctx context.Context, includeArchived bool) (agents []AgentDefinitionSummary, appearances map[string]agentAppearance, convs *ConversationList, schedRuns []scheduledRunRow, shared []sharedSessionRow, workRuns []workRunRow, err error) {
	agents, err = s.memory.ListAgentDefinitions(ctx)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, err
	}
	appearances = make(map[string]agentAppearance, len(agents))
	for _, a := range agents {
		appearances[a.ID] = agentAppearance{Name: a.Name, Icon: agentIcon(a.UIConfig), Color: agentColor(a.UIConfig)}
	}
	convs, cerr := s.memory.ListConversationsWithAncestors(ctx, includeArchived)
	if cerr != nil {
		convs = &ConversationList{}
	}
	// Project-wide snapshots fetched once for every row (not once per
	// conversation), mirroring the poller's grouping; conversationState reuses
	// them so each row only adds one history fetch.
	approvals, aErr := s.memory.ListToolApprovals(ctx)
	if aErr != nil {
		captureError(aErr)
		approvals = nil
	}
	questions, qErr := s.memory.ListAgentQuestions(ctx)
	if qErr != nil {
		captureError(qErr)
		questions = nil
	}
	// Every conversation — including a nested sub-chat — gets the same state
	// fetch so its failure reason is visible. The fan-out is bounded by
	// runConcurrently, and a failed history fetch falls back to the
	// project-wide pending-decision snapshots rather than dropping the badge.
	states := make([]*conversationRunState, len(convs.Conversations))
	stateErrs := make([]error, len(convs.Conversations))
	runConcurrently(len(convs.Conversations), func(i int) {
		states[i], stateErrs[i] = s.conversationState(ctx, convs.Conversations[i].ID, approvals, questions)
	})
	for i := range convs.Conversations {
		c := &convs.Conversations[i]
		if st := states[i]; st != nil && stateErrs[i] == nil {
			c.Bucket = st.bucket
			c.Failure = st.failure
			c.PendingApprovals = len(st.pendingApprovals)
			c.PendingQuestions = len(st.pendingQuestions)
			continue
		}
		// Fallback: keep the pending badges from the project-wide snapshots.
		for _, a := range approvals {
			if a.ConversationID == c.ID && a.Decision == "pending" {
				c.PendingApprovals++
			}
		}
		for _, q := range questions {
			if q.ConversationID == c.ID && (q.Response == nil || *q.Response == "") {
				c.PendingQuestions++
			}
		}
		if c.PendingApprovals > 0 || c.PendingQuestions > 0 {
			c.Bucket = runBucketNeedsInput
		} else {
			c.Bucket = runBucketDone
		}
	}
	schedRuns = s.chatScheduledRuns(ctx, appearances)
	shared = s.chatSharedSessions(ctx)
	workRuns = s.chatWorkRuns(ctx, appearances)
	return agents, appearances, convs, schedRuns, shared, workRuns, nil
}

// chatModelWarnings returns agentID → message for every agent whose chats
// cannot currently run (the model-availability error state), or an empty map
// when none apply. Best-effort: a failed default-model or provider fetch
// degrades to "no default / no providers" (captured, mirroring uiAgent); an
// agent whose definition can't be fetched is skipped. A failed provider fetch
// degrades to "no providers"; a failed model-config fetch leaves the pinned
// default unknown, so the classifier keeps its legacy resolved-model rule and
// never fabricates an unpinned warning. The message text comes from
// agentModelDashboardIssue so the chat banner matches the agent dashboard/
// settings warnings exactly.
func (s *Server) chatModelWarnings(ctx context.Context, agents []AgentDefinitionSummary) map[string]string {
	warnings := map[string]string{}
	if len(agents) == 0 {
		return warnings
	}
	var defaultModel string
	modelConfigKnown := false
	if mc, err := s.memory.GetProjectModelConfig(ctx); err != nil {
		captureError(err)
	} else {
		if mc != nil {
			defaultModel = mc.GenerativeModel
		}
		modelConfigKnown = true
	}
	providers := []string{}
	if ps, err := s.memory.ListProjectProviders(ctx); err == nil {
		providers = projectProviderNames(ps)
	} else {
		captureError(err)
	}
	defs := make([]*AgentDefinition, len(agents))
	runConcurrently(len(agents), func(i int) {
		def, err := s.memory.GetAgentDefinition(ctx, agents[i].ID)
		if err != nil {
			return // agent vanished between the rail list and here
		}
		defs[i] = def
	})
	for i, def := range defs {
		if def == nil {
			continue
		}
		if sev, msg := agentModelDashboardIssue(def, defaultModel, modelConfigKnown, len(providers) > 0, providers); sev == "error" {
			warnings[agents[i].ID] = msg
		}
	}
	return warnings
}

// chatRunControl carries the active conversation's server-rendered run-control
// surfaces — the pending-work dock and the session todo card — into ChatPage so
// they exist before chat.js runs. It is threaded through ChatPage as an
// optional variadic so existing callers stay source-compatible.
type chatRunControl struct {
	Approvals []ApprovalCard
	Questions []QuestionCard
	Todos     []TodoItem
}

// chatRunControlOrZero returns the supplied run-control data, or the zero
// value when the caller passed none.
func chatRunControlOrZero(opts []chatRunControl) chatRunControl {
	if len(opts) > 0 {
		return opts[0]
	}
	return chatRunControl{}
}

// chatSessionTarget resolves the workspace's requested session id to the
// conversation it pre-renders and that conversation's pending-work dock, or ""
// when the id is a run (or does not resolve). A conversation gets its dock,
// session todos and header agent in the first paint under either the canonical
// ?s= or the legacy ?c=; a run has none of those (they are conversation-backed),
// and the client learns its real kind from GET /api/sessions/<id>/history. One
// GetConversation serves both the probe and the dock, and every fetch here is
// best-effort: a missing ACP session or a failed dock read degrades to zero data
// rather than an error.
func (s *Server) chatSessionTarget(ctx context.Context, id string) (string, chatRunControl) {
	if id == "" {
		return "", chatRunControl{}
	}
	detail, err := s.memory.GetConversation(ctx, id)
	if err != nil {
		return "", chatRunControl{}
	}
	// The transcript resolve that follows the first paint needs this record's
	// start instant and agent; seed them so it does not read the record again.
	s.rememberConversationMeta(ctx, id, detail)
	approvals, questions := s.pendingDockCards(ctx, id)
	var todos []TodoItem
	if detail.SessionID != "" {
		if items, terr := s.memory.ListSessionTodos(ctx, detail.SessionID); terr == nil {
			todos = todoItems(items)
		} else {
			captureError(terr)
		}
	}
	return id, chatRunControl{Approvals: approvals, Questions: questions, Todos: todos}
}

// chatSessionParam is the workspace's session id: the canonical ?s= first, the
// legacy ?c= second. The server must read it (not just the client) because the
// first paint carries the pending-work dock, the header's agent and the rail's
// active row, and none of those is refreshed by a client fetch. ?run= is
// deliberately not read here: a run transcript is rendered client-side, and it
// has no conversation-backed dock or todo card.
func chatSessionParam(c echo.Context) string {
	if id := c.QueryParam("s"); id != "" {
		return id
	}
	return c.QueryParam("c")
}

// uiChat renders the chat workspace (the primary sessions surface):
// agent picker, streaming log, and a resumable session list.
// ?agent=<id> preselects an agent, ?s=<sessionId> opens a session (canonical;
// ?c=<conversationId> is the legacy spelling), ?prompt=<msg> pre-fills (and
// auto-sends) a first message.
func (s *Server) uiChat(c echo.Context) error {
	ctx := c.Request().Context()
	agents, appearances, convs, schedRuns, shared, workRuns, err := s.chatRailData(ctx, false)
	if err != nil {
		return s.page(c, pageTitle("Chat"), ChatPage(nil, nil, nil, nil, nil, nil, "", "", "", userFacingError(err), true, nil))
	}
	modelWarnings := s.chatModelWarnings(ctx, agents)
	convID, control := s.chatSessionTarget(ctx, chatSessionParam(c))
	return s.page(c, pageTitle("Chat"), ChatPage(agents, convs, appearances, schedRuns, shared, workRuns, c.QueryParam("agent"), convID, c.QueryParam("prompt"), nil, s.voiceEnabled(ctx), modelWarnings, control))
}

// uiChatRail returns the session-rail list HTML as a fragment, so chat.js can
// refresh the rail after a new conversation appears without rebuilding the
// row markup client-side. ?includeArchived=true reveals archived sessions for
// the rail's "Include archived" filter; absent/false keeps the default exclude.
func (s *Server) uiChatRail(c echo.Context) error {
	includeArchived := c.QueryParam("includeArchived") == "true"
	_, appearances, convs, schedRuns, shared, workRuns, err := s.chatRailData(c.Request().Context(), includeArchived)
	if err != nil {
		convs = &ConversationList{}
		appearances = map[string]agentAppearance{}
		schedRuns = nil
		shared = nil
		workRuns = nil
	}
	renderPartial(c.Response().Writer, c.Request(), chatRailList(convs, appearances, schedRuns, shared, workRuns, chatSessionParam(c)))
	return nil
}

// agentAppearance is one agent's rail presentation: its display name plus the
// declared uiConfig icon/color (both empty when no appearance is declared).
// Keyed by agent-definition id in chatRailData.
type agentAppearance struct {
	Name  string
	Icon  string
	Color string
}

// scheduledRunRow is one scheduled-agent run rendered in the chat session
// rail (best-effort; a fetch failure yields an empty list).
type scheduledRunRow struct {
	ID        string
	AgentName string
	Status    string
	StartedAt string
	// CompletedAt is the run's finish time (empty while it is still running).
	// It is the rail row's last activity, so it drives both the row's sort
	// position and the time its subtitle shows.
	CompletedAt string
	Summary     string
	// Failure is the run's human-readable failure reason (empty when it has
	// none), shown on the rail row so a failed run is not silent.
	Failure string
	// AgentDefinitionID is the agent-definition id the run's runtime agent binds
	// (empty when it binds none), in the id space the rail's agent filter uses.
	AgentDefinitionID string
	// Icon/Color carry the run agent's definition appearance (empty when
	// undeclared or the definition is unknown), resolved in chatScheduledRuns.
	Icon  string
	Color string
}

// sharedSessionRow is one owner-shared session rendered in the chat session
// rail (data-origin="shared"). It opens a read-only transcript on a separate
// page, so it carries no run/bucket state — just identity, title, and time.
type sharedSessionRow struct {
	ID                string
	AgentDefinitionID string
	AgentName         string
	Title             string
	IsArchived        bool
	// ActivityAt is the session's last activity as RFC3339 — the rail's sort
	// key. ActivityRelative is that same instant as the row's display label.
	ActivityAt       string
	ActivityRelative string
}

// chatSharedSessions collects the project's owner-shared sessions (created by
// anonymous end users via agent-share links) for the chat session rail. Rows
// open a read-only transcript on a separate page (data-action="open-share").
func (s *Server) chatSharedSessions(ctx context.Context) []sharedSessionRow {
	sessions, err := s.memory.ListShareSessionsByProject(ctx)
	if err != nil {
		return nil
	}
	out := make([]sharedSessionRow, 0, len(sessions))
	for _, sess := range sessions {
		title := sess.Title
		if title == "" {
			title = sess.AgentName
		}
		last := sess.CreatedAt
		if sess.LastActivityAt != nil {
			last = *sess.LastActivityAt
		}
		out = append(out, sharedSessionRow{
			ID:                sess.ID,
			AgentDefinitionID: sess.AgentDefinitionID,
			AgentName:         sess.AgentName,
			Title:             title,
			IsArchived:        sess.IsArchived,
			ActivityAt:        last.UTC().Format(time.RFC3339Nano),
			ActivityRelative:  relTime(last.UTC().Format(time.RFC3339)),
		})
	}
	return out
}

// chatScheduledRuns collects recent runs of schedule-triggered agents for the
// chat session rail. Only agents with triggerType "schedule" contribute; runs
// of manual/reaction/webhook agents are not on-demand sessions. Each run row
// inherits the appearance of its agent definition (via agentDefinitionId).
func (s *Server) chatScheduledRuns(ctx context.Context, appearances map[string]agentAppearance) []scheduledRunRow {
	agents, err := s.memory.ListScheduledAgents(ctx)
	if err != nil {
		return nil
	}
	var out []scheduledRunRow
	for _, a := range agents {
		if a.TriggerType != "schedule" {
			continue
		}
		defID := ""
		var ap agentAppearance
		if a.AgentDefinitionID != nil {
			defID = *a.AgentDefinitionID
			ap = appearances[defID]
		}
		runs, err := s.memory.ListScheduledAgentRuns(ctx, a.ID)
		if err != nil {
			continue
		}
		for _, r := range runs {
			completedAt := ""
			if r.CompletedAt != nil {
				completedAt = *r.CompletedAt
			}
			out = append(out, scheduledRunRow{
				ID:                r.ID,
				AgentName:         a.Name,
				Status:            r.Status,
				StartedAt:         r.StartedAt,
				CompletedAt:       completedAt,
				Summary:           scheduledRunPreview(r, a.Name),
				Failure:           runFailureText(r.Status, r.ErrorMessage, r.FailureClass, r.Summary),
				AgentDefinitionID: defID,
				Icon:              ap.Icon,
				Color:             ap.Color,
			})
		}
	}
	return out
}

// chatWorkRuns collects the project's object-driven (board/work) runs and its
// extraction runs for the chat session rail. Each run row is matched (once, in
// Go) against the work-item board projection so its title is the work item's
// label when known (the same name → key → type+id rule the board card uses),
// falling back to the run agent's name. Rows inherit the run agent's definition
// appearance.
func (s *Server) chatWorkRuns(ctx context.Context, appearances map[string]agentAppearance) []workRunRow {
	// A board-listing failure must not hide the extraction rows below.
	runs, _ := s.memory.ListBoardRuns(ctx, 50)
	items, _ := s.memory.ListWorkItems(ctx, "", "", 1000, false)
	bySubject := make(map[string]WorkItem, len(items))
	for _, it := range items {
		if it.CanonicalID != "" {
			bySubject[it.CanonicalID] = it
		}
	}
	out := make([]workRunRow, 0, len(runs))
	for _, r := range runs {
		title := r.AgentName
		if r.SubjectObjectID != nil {
			// Same label rule as the board card: name, else a human key, else
			// type + short id. A machine dedup key is an identity, not a title.
			// Keyless objects still fall back to the run agent's name, as before.
			if it, ok := bySubject[*r.SubjectObjectID]; ok && it.Key != "" {
				title = workItemLabel(it)
			}
		}
		// appearances is keyed by agent-definition id, so the run's definition id
		// is what resolves its declared glyph and colour — NOT r.AgentID, which
		// is the runtime agent (kb.agents.id) and never matches. Falling back to
		// the runtime id here is what painted every board row with the neutral
		// bot glyph.
		ap := appearances[r.AgentDefinitionID]
		completedAt := ""
		if r.CompletedAt != nil {
			completedAt = *r.CompletedAt
		}
		out = append(out, workRunRow{
			// A board row IS the run: both the row id and the transcript target
			// are the run id (the rail keys open-run off RunID).
			ID:                r.ID,
			RunID:             r.ID,
			Origin:            sessionOriginBoard,
			Title:             title,
			AgentName:         r.AgentName,
			AgentDefinitionID: r.AgentDefinitionID,
			Status:            r.Status,
			StartedAt:         r.StartedAt,
			CompletedAt:       completedAt,
			Icon:              ap.Icon,
			Color:             ap.Color,
			Failure:           runFailureText(r.Status, r.ErrorMessage, r.FailureClass, r.Summary),
		})
	}
	rows, _ := s.extractionRunRows(ctx)
	return append(out, rows...)
}

// extractionRunRows collects the project's recent extraction jobs for the chat
// rail (data-origin="extraction") and the sessions API. An extraction is a job,
// not a conversation, but since the worker records each job's pipeline as an
// agent run the row opens that run's transcript in the chat workspace exactly
// like a board or scheduled run. A job whose run could not be recorded (legacy
// or recording failure) falls back to the document's extraction history page, so
// the row is never dropped.
func (s *Server) extractionRunRows(ctx context.Context) ([]workRunRow, error) {
	jobs, err := s.memory.ListProjectExtractionJobs(ctx, 50)
	if err != nil {
		return nil, err
	}
	// One documents page supplies filenames for the rows: the rail shows what was
	// extracted, not a bare job id. Best-effort — an unresolvable document falls
	// back to the job id.
	titles := map[string]string{}
	if docs, derr := s.memory.ListDocuments(ctx, DocumentListParams{Limit: 100}); derr == nil {
		for _, d := range docs.Documents {
			titles[d.ID] = d.Filename
		}
	}
	out := make([]workRunRow, 0, len(jobs))
	for _, job := range jobs {
		title := ""
		if job.SourceID != "" {
			title = titles[job.SourceID]
		}
		if title == "" {
			title = "Extraction " + shortID(job.ID)
		}
		startedAt := job.StartedAt
		if startedAt == "" {
			startedAt = job.CreatedAt
		}
		row := workRunRow{
			ID:          job.ID,
			Origin:      sessionOriginExtraction,
			RunID:       job.RunID,
			Title:       title,
			AgentName:   "Extraction",
			Status:      job.Status,
			StartedAt:   startedAt,
			CompletedAt: job.CompletedAt,
			Failure:     runFailureText(job.Status, job.ErrorMessage, nil, nil),
		}
		if row.RunID == "" && job.SourceID != "" {
			row.Href = "/documents/" + url.PathEscape(job.SourceID) + "/extractions/" + url.PathEscape(job.ID)
		}
		if row.RunID == "" && row.Href == "" {
			// A run-less job with no document (manual input) has no transcript and
			// no history page to link; a dead row would be worse than no row.
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

// modelGroups buckets the model catalog by provider for optgroup rendering.
func modelGroups(models []Model) []modelGroup {
	order := []string{}
	seen := map[string]bool{}
	for _, m := range models {
		if !seen[m.Provider] {
			seen[m.Provider] = true
			order = append(order, m.Provider)
		}
	}
	out := make([]modelGroup, 0, len(order))
	for _, p := range order {
		g := modelGroup{Provider: p}
		for _, m := range models {
			if m.Provider == p {
				g.Models = append(g.Models, m)
			}
		}
		out = append(out, g)
	}
	return out
}

// modelOptionGroups adapts the model catalog into the shared option-group
// renderer's shape for the agent model select, marking the agent's current
// model as selected. Option labels are full provider/model references (#1441)
// so the closed native <select> keeps the provider visible — a native select
// can only show the selected option's text. The provider bucketing stays here;
// the markup lives in components.
func modelOptionGroups(models []Model, current *ModelConfig) []components.SelectOptionGroup {
	var name string
	if current != nil {
		name = current.Name
	}
	return modelOptionGroupsFullRef(models, name)
}

// modelOptionGroupsFor adapts the catalog into option groups with short
// display-name labels, for callers holding the current model as a bare
// provider-prefixed name. The provider-settings selects already group by
// provider instance and name it in the field help, and friendly model names
// read better there. Agent-facing selects use modelOptionGroupsFullRef.
func modelOptionGroupsFor(models []Model, current string) []components.SelectOptionGroup {
	return modelOptionGroupsWith(models, current, false)
}

// modelOptionGroupsFullRef labels each option with the full provider/model
// reference (#1441), so the selected option's text carries its provider even
// when the native dropdown is closed.
func modelOptionGroupsFullRef(models []Model, current string) []components.SelectOptionGroup {
	return modelOptionGroupsWith(models, current, true)
}

// modelOptionGroupsWith buckets the catalog by provider and marks current as
// selected. fullRef chooses the option label: the full provider/model value
// (true) or the catalog's short display name (false).
func modelOptionGroupsWith(models []Model, current string, fullRef bool) []components.SelectOptionGroup {
	groups := modelGroups(models)
	out := make([]components.SelectOptionGroup, 0, len(groups))
	for _, g := range groups {
		opts := make([]components.SelectOption, 0, len(g.Models))
		for _, m := range g.Models {
			value := m.Provider + "/" + m.ModelName
			label := modelDisplay(m)
			if fullRef {
				label = value
			}
			opts = append(opts, components.SelectOption{
				Value:    value,
				Label:    label,
				Selected: current != "" && value == current,
			})
		}
		out = append(out, components.SelectOptionGroup{Label: g.Provider, Options: opts})
	}
	return out
}

// modelDisplay prefers the catalog's display name, falling back to
// provider/modelName for models without one.
func modelDisplay(m Model) string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	if m.Provider != "" {
		return m.Provider + "/" + m.ModelName
	}
	return m.ModelName
}

// modelGroup is one provider bucket of catalog models.
type modelGroup struct {
	Provider string
	Models   []Model
}

// --- display helpers (shared by templates) ---

// plural returns "s" for counts other than 1.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// countLabel renders a count with correct pluralisation ("1 memory" /
// "7 memories"). singular/plural are the noun forms.
func countLabel(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return strconv.Itoa(n) + " " + plural
}

// shortID truncates an opaque ID for table display.
func shortID(id string) string {
	if len(id) <= 10 {
		return id
	}
	return id[:10]
}

// relTime humanizes an RFC3339 timestamp via shared.RelativeTime. Unlike the
// upstream helper (which returns "—" on a parse error), the app preserves the
// raw timestamp when it can't be parsed, so the wrapper falls back to iso when
// RelativeTime reports "—" for a non-empty input.
func relTime(iso string) string {
	if iso == "" {
		return "—"
	}
	if out := shared.RelativeTime(iso); out != "—" {
		return out
	}
	return iso
}

// visibilityIntent maps visibility to a badge color. It resolves through
// normalizedVisibility (the same single source as the label and the Settings
// control), so a project badge can never render with a ghost intent and the
// intent always agrees with the label.
func visibilityIntent(v string) ui.BadgeIntent {
	switch normalizedVisibility(v) {
	case agentVisibilityExternal:
		return ui.BadgeSuccess
	case agentVisibilityProject:
		return ui.BadgeInfo
	case agentVisibilityInternal:
		return ui.BadgeNeutral
	default:
		return ui.BadgeGhost
	}
}

// visibilityLabel displays a friendly visibility label. It normalizes the
// stored value through the same single source as the Settings control
// (normalizedVisibility), so the dashboard badge and Settings can never
// disagree: empty or unknown reads as "project" (the server default).
//
// NOTE: blueprint manifest surfaces deliberately bypass this helper and echo the
// raw value verbatim (proposal.templ agent apply preview, blueprints.templ
// detail view and version diff). Those render user-authored YAML — a faithful
// preview of the author's own content, not a persisted kb.agent_definitions
// row — and the blueprint apply path rejects invalid values with a 400, so a
// raw odd value can never be persisted through that route. Normalising it there
// would hide what the author actually wrote. This is a stated decision, not an
// inconsistency to "fix".
func visibilityLabel(v string) string {
	return normalizedVisibility(v)
}

// Valid agent visibility levels, mirroring memory's AgentVisibility enum.
// A missing value defaults to project (the server default).
const (
	agentVisibilityProject  = "project"
	agentVisibilityExternal = "external"
	agentVisibilityInternal = "internal"
)

// agentVisibilityOption is one selectable visibility level: the stored value,
// its short display name, and the one-line description shown both in the
// option label ("Name — description") and as the selected option's helper line.
type agentVisibilityOption struct {
	Value       string
	Label       string
	Description string
}

// agentVisibilityOptions is the ordered visibility list for the General
// settings dropdown. Project leads as the default.
var agentVisibilityOptions = []agentVisibilityOption{
	{agentVisibilityProject, "Project", "Visible in this project's UI and chat. Not advertised in the project's A2A agent card."},
	{agentVisibilityExternal, "External", "Advertised in the project's A2A agent card, so external A2A clients can discover it. The agent's name becomes its public skill id."},
	{agentVisibilityInternal, "Internal", "Hidden from the agents list. For system agents that other agents call — open it by direct link."},
}

// Warning and note copy shown under the Visibility control. Kept factual:
// project agents are not advertised in the A2A agent card but remain resolvable
// by slug; internal agents are neither advertised nor A2A-resolvable (they can
// still be invoked by other agents through delegation). Neither is ever
// described as "not callable".
const (
	agentVisibilityExternalWarning = "External agents are listed in your project's A2A agent card. Anyone with a project API token can discover them (agents:read) and call them (agents:write). Review the system prompt and tools before exposing an agent."
	agentVisibilityInternalNote    = "Internal agents don't appear in the agents list. You can still open this one from its direct link, and other agents can still call it."
)

// agentObjectTypesMigrationNotice explains the legacy reserved-root object
// allowlist on the form that rewrites the scope (Work settings → Agent
// defaults), where the control actually renders: /agents/:id/settings/graph
// 308-redirects there. The stored Config["objectTypes"] still names the
// reserved root; memory's check is exact-spelling, so a case variant is a
// project type and is not flagged. Saving the exact root is refused, so the
// definition is unrestricted until the person saves the scope they want (or
// none, to stay unrestricted).
//
// Only the stored list is legacy. The compiled view the picker renders from
// drops the reserved root (#1571, dropReservedRootObjectType), and this page
// loads it through GetCompiledTypes, so the root cannot appear as a checkbox
// and the copy must not claim it does. The remaining work is the rewrite on
// save; nothing here can be "unchecked".
const agentObjectTypesMigrationNotice = "This agent's stored object types still include Thing, the reserved root. Thing means every object type, so the agent is currently unrestricted on the object axis, and Thing can no longer be saved as a selection: the picker below no longer offers it. Saving this page rewrites the stored object types from the boxes below — leave them all unchecked to keep the agent unrestricted, or select the types it should be limited to."

// agentVisibilityNormalize maps a stored or submitted visibility to one of the
// three valid levels, defaulting empty/missing to project (the server default).
// It returns false for anything else, so callers never forward garbage.
func agentVisibilityNormalize(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "":
		return agentVisibilityProject, true
	case agentVisibilityProject, agentVisibilityExternal, agentVisibilityInternal:
		return v, true
	default:
		return "", false
	}
}

// normalizedVisibility is the single source that maps a stored visibility to
// its canonical level for display. It is shared by the dashboard badge label
// (visibilityLabel), the badge intent (visibilityIntent), and the Settings
// control (agentVisibilityValue), so all three surfaces agree for every input.
// Empty or unknown falls back to project (the server default), matching the
// Settings control.
func normalizedVisibility(v string) string {
	nv, ok := agentVisibilityNormalize(v)
	if !ok {
		return agentVisibilityProject
	}
	return nv
}

// agentVisibilityValue returns the agent's visibility normalized to a known
// level: empty or unknown reads as project (the server default), so an older
// server or a malformed value still preselects a valid option.
func agentVisibilityValue(a *AgentDefinition) string {
	if a == nil {
		return agentVisibilityProject
	}
	return normalizedVisibility(a.Visibility)
}

// agentVisibilityDescription returns the one-line description for a visibility
// value, matching what the dropdown renders for its selected option. Unknown
// values fall back to the project copy.
func agentVisibilityDescription(v string) string {
	nv, ok := agentVisibilityNormalize(v)
	if !ok {
		nv = agentVisibilityProject
	}
	for _, opt := range agentVisibilityOptions {
		if opt.Value == nv {
			return opt.Description
		}
	}
	return ""
}

// chatPlaceholder picks a placeholder mentioning the active agent name.
func chatPlaceholder(agents []AgentDefinitionSummary, preselect string) string {
	name := "Memory"
	id := defaultAgentID(agents, preselect)
	for _, a := range agents {
		if a.ID == id {
			name = a.Name
			break
		}
	}
	return "Message " + name + "…"
}

// defaultAgentID returns the preselect id if valid, else the first agent id.
func defaultAgentID(agents []AgentDefinitionSummary, preselect string) string {
	if preselect != "" {
		for _, a := range agents {
			if a.ID == preselect {
				return preselect
			}
		}
	}
	if len(agents) > 0 {
		return agents[0].ID
	}
	return ""
}

// agentSummaryByID finds an agent summary by id, reporting whether it exists.
func agentSummaryByID(agents []AgentDefinitionSummary, id string) (AgentDefinitionSummary, bool) {
	for _, a := range agents {
		if a.ID == id {
			return a, true
		}
	}
	return AgentDefinitionSummary{}, false
}

// activeChatAgent resolves the agent whose identity the chat pane header should
// show: the agent of the conversation named by convID when it is still in the
// list, otherwise the default/preselected agent. ok is false only when there is
// no agent to show at all, so the caller keeps the generic header copy. A
// conversation whose agent is missing from the (possibly stale) list falls back
// to the default agent rather than leaving the header blank.
func activeChatAgent(agents []AgentDefinitionSummary, convs *ConversationList, preselect, convID string) (AgentDefinitionSummary, bool) {
	activeID := ""
	if convs != nil && convID != "" {
		for _, c := range convs.Conversations {
			if c.ID == convID {
				activeID = c.AgentDefinitionID
				break
			}
		}
	}
	if a, ok := agentSummaryByID(agents, activeID); ok {
		return a, true
	}
	return agentSummaryByID(agents, defaultAgentID(agents, preselect))
}

// assistantAgentID returns the configured assistant agent's ID, or "" when
// unset or the referenced agent no longer exists.
func (s *Server) assistantAgentID(ctx context.Context, agents []AgentDefinitionSummary) string {
	ps, err := s.memory.GetProjectSetting(ctx, settingsAssistantCategory, settingsAssistantKey)
	if err != nil || ps == nil {
		return ""
	}
	id, _ := ps.Value["agentId"].(string)
	if id == "" {
		return ""
	}
	for _, a := range agents {
		if a.ID == id {
			return id
		}
	}
	return ""
}

// chatTitle is the display title of a conversation, falling back to a
// shortened id for untitled chats.
func chatTitle(c Conversation) string {
	if c.Title != "" {
		return c.Title
	}
	return "Chat " + shortID(c.ID)
}

// --- document browser helpers ---

// documentName is the display name of a document, falling back to a shortened
// id for untitled documents.
func documentName(d Document) string {
	if d.Filename != "" {
		return d.Filename
	}
	return "Document " + shortID(d.ID)
}

// documentStatusIntent maps an extraction/processing status to a badge colour.
// Unknown statuses stay neutral.
func documentStatusIntent(status string) ui.BadgeIntent {
	switch strings.ToLower(status) {
	case "completed":
		return ui.BadgeSuccess
	case "failed", "dead_letter":
		return ui.BadgeError
	case "running", "processing":
		return ui.BadgeInfo
	case "pending", "queued":
		return ui.BadgeWarning
	default:
		return ui.BadgeNeutral
	}
}

// uiDocument renders a document's Overview sub-page: metadata, the extraction
// trigger, and a preview of the original file. Chunks and extraction history
// live on their own sub-routes; a failed preview fetch degrades only the
// preview card.
func (s *Server) uiDocument(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")

	doc, err := s.memory.GetDocument(ctx, id)
	if err != nil {
		return s.page(c, pageTitle("Document"), DocumentDetailPage(nil, documentPreview{}, userFacingError(err), "", nil, false))
	}

	preview := s.loadDocumentPreview(ctx, doc)
	blocked := s.extractionModelMissing(ctx)
	flashMsg := flashFromQuery(c, []flashParam{
		{key: "extracted", msg: "Extraction triggered."},
		{key: "discovering", msg: "Schema discovery started for this document."},
	})
	flashErr := flashError(c)
	return s.page(c, pageTitle(documentName(*doc)), DocumentDetailPage(doc, preview, nil, flashMsg, flashErr, blocked))
}

// uiUploadDocument handles the documents page upload form (PRG): it forwards
// the file to memory and redirects back to the list, or to ?err=1 on failure.
func (s *Server) uiUploadDocument(c echo.Context) error {
	file, err := c.FormFile("file")
	if err != nil {
		return redirectWithError(c, "/documents", fmt.Errorf("upload: select a file"))
	}
	if file.Size > maxUploadSize {
		return redirectWithError(c, "/documents", fmt.Errorf("upload: file too large (max 10 MB)"))
	}
	src, err := file.Open()
	if err != nil {
		return redirectWithError(c, "/documents", err)
	}
	defer func() { _ = src.Close() }()

	res, err := s.memory.UploadDocument(c.Request().Context(), file.Filename, src, requestedAutoExtract(c))
	if err != nil {
		return redirectWithError(c, "/documents", err)
	}
	if res.IsDuplicate {
		return c.Redirect(http.StatusSeeOther, "/documents?duplicate=1")
	}
	return c.Redirect(http.StatusSeeOther, "/documents?uploaded=1")
}

// uiTriggerExtraction handles the extraction trigger form (PRG): it creates an
// extraction job and redirects back to the document detail view.
func (s *Server) uiTriggerExtraction(c echo.Context) error {
	id := c.Param("id")
	if s.extractionModelMissing(c.Request().Context()) {
		return redirectWithError(c, "/documents/"+url.PathEscape(id), errNoGenerativeModel)
	}
	if _, err := s.memory.CreateExtractionJob(c.Request().Context(), id); err != nil {
		return redirectWithError(c, "/documents/"+url.PathEscape(id), err)
	}
	return c.Redirect(http.StatusSeeOther, "/documents/"+url.PathEscape(id)+"?extracted=1")
}

// errDocumentIDRequired guards the document mutation routes: every one of them
// is project-scoped by the memory client (X-Project-ID from the session or the
// static project id), and none of them can act without a document id.
var errDocumentIDRequired = errors.New("document id is required")

// uiDeleteDocument handles the delete form on the document detail header and
// the per-row delete on the documents list (PRG, same shape as the project
// deletes): it forwards to memory and redirects back to the list with a
// ?deleted=1 flash, or to ?err=1 when memory rejects the deletion. HTMX
// submits (the boosted form / hx-confirm path) get an HX-Redirect; plain form
// posts get the 303.
func (s *Server) uiDeleteDocument(c echo.Context) error {
	id := c.Param("id")
	if id == "" {
		return redirectWithError(c, "/documents", errDocumentIDRequired)
	}
	if err := s.memory.DeleteDocument(c.Request().Context(), id); err != nil {
		return redirectWithError(c, "/documents", err)
	}
	redirectAfterMutation(c, "/documents?deleted=1")
	return nil
}

// uiBlueprints renders the blueprint gallery: applied blueprints (unapply),
// the project's private drafts (install), and available blueprints
// (install/upgrade/remove). Available blueprints are best-effort (a failure
// still renders the page).
func (s *Server) uiBlueprints(c echo.Context) error {
	ctx := c.Request().Context()
	var flashErr error
	var flashMsg string
	flashErr = flashError(c)
	if c.QueryParam("installed") != "" {
		flashMsg = "Blueprint installed."
	}
	if c.QueryParam("removed") != "" {
		flashMsg = "Blueprint removed."
	}
	if c.QueryParam("checkQueued") != "" {
		flashMsg = "Update check queued. Refresh in a moment to see the result."
	}
	if c.QueryParam("updateQueued") != "" {
		flashMsg = "Update queued. The row shows progress; reload to refresh it."
	}
	if c.QueryParam("ghCredentialSaved") != "" {
		flashMsg = "GitHub access token saved."
	}
	if d := c.QueryParam("derived"); d != "" {
		flashMsg = "Draft " + d + " created."
	}

	var (
		applied    []AppliedBlueprint
		appliedErr error
		records    []BlueprintRecord
		recordsErr error
		drafts     []BlueprintRecord
	)
	var g errgroup.Group
	g.Go(func() error { applied, appliedErr = s.memory.ListAppliedBlueprints(ctx); return nil })
	g.Go(func() error { records, recordsErr = s.memory.ListBlueprints(ctx); return nil })
	g.Go(func() error { drafts, _ = s.listPrivateDrafts(ctx); return nil })
	_ = g.Wait()

	if appliedErr != nil {
		return s.page(c, pageTitle("Blueprints"), BlueprintsPage(nil, nil, nil, nil, userFacingError(appliedErr), flashMsg, flashErr))
	}
	// The applied list carries no job, so resolve each repo-imported row's
	// latest update job separately (best effort) — this is what lets the Update
	// control show queued/running/succeeded/failed across reloads. A missing
	// status (404) is normal before any check has run.
	lastJobs := make([]*BlueprintUpdateJob, len(applied))
	var jg errgroup.Group
	for i := range applied {
		if applied[i].SourceURL == "" {
			continue
		}
		jg.Go(func() error {
			st, err := s.memory.GetBlueprintUpdates(ctx, applied[i].Name)
			if err != nil {
				if !isMemoryNotFound(err) {
					captureError(err)
				}
				return nil
			}
			lastJobs[i] = st.LatestJob
			return nil
		})
	}
	_ = jg.Wait()
	for i := range applied {
		applied[i].LatestJob = lastJobs[i]
	}
	captureError(recordsErr)
	available := buildAvailableList(records, applied)
	var upgrades, avail []AvailableSchemaItem
	for _, a := range available {
		if a.Upgrade {
			upgrades = append(upgrades, a)
		} else {
			avail = append(avail, a)
		}
	}
	return s.page(c, pageTitle("Blueprints"), BlueprintsPage(applied, upgrades, avail, drafts, nil, flashMsg, flashErr))
}

// --- skill browser helpers ---

// scopeIntent maps a skill scope to a badge colour, mirroring
// visibilityIntent: the widest reach reads as the strongest intent.
func scopeIntent(scope string) ui.BadgeIntent {
	switch strings.ToLower(scope) {
	case "global":
		return ui.BadgeSuccess
	case "org":
		return ui.BadgeInfo
	case "project":
		return ui.BadgeNeutral
	default:
		return ui.BadgeGhost
	}
}

// scopeLabel displays a friendly scope label. Skills created from the gateway
// are project-scoped, so an empty scope from an older service renders as
// "project".
func scopeLabel(scope string) string {
	if scope == "" {
		return "project"
	}
	return scope
}

// skillLifecycleLabel renders a lifecycle state for the UI. Unknown states are
// shown verbatim rather than hidden.
func skillLifecycleLabel(state string) string {
	switch state {
	case "archived":
		return "Archived"
	case "stale":
		return "Stale"
	case "active", "":
		return "Active"
	default:
		return state
	}
}

// skillLifecycleIntent maps a non-active lifecycle state to a badge colour:
// archived is the one that removes the skill from agent loading, so it reads as
// a warning; stale is a softer notice.
func skillLifecycleIntent(state string) ui.BadgeIntent {
	switch state {
	case "archived":
		return ui.BadgeWarning
	case "stale":
		return ui.BadgeInfo
	default:
		return ui.BadgeGhost
	}
}

// provenanceLabel renders a skill's source/license/version provenance as one
// "source · license · vX" string, or "" when nothing is recorded.
func provenanceLabel(m *SkillMetadata) string {
	if m == nil {
		return ""
	}
	parts := make([]string, 0, 3)
	if m.Source != "" {
		parts = append(parts, m.Source)
	}
	if m.License != "" {
		parts = append(parts, m.License)
	}
	if m.Version != "" {
		parts = append(parts, "v"+strings.TrimPrefix(m.Version, "v"))
	}
	return strings.Join(parts, " · ")
}

// skillUsage counts, for each skill name, how many agent definitions list it
// in their Skills. The list summary now carries Skills, so no per-agent fetch.
// It is the static assignment count — distinct from the load count, which is
// what actually happens at run time. The pair is the point: a skill assigned to
// three agents and loaded zero times is the row the page exists to show.
func (s *Server) skillUsage(agents []AgentDefinitionSummary) map[string]int {
	counts := map[string]int{}
	for _, a := range agents {
		for _, name := range a.Skills {
			counts[name]++
		}
	}
	return counts
}

// usageLabel renders a skill's agent-assignment count as a short label.
func usageLabel(n int) string {
	switch n {
	case 0:
		return "Unassigned"
	case 1:
		return "1 agent"
	default:
		return strconv.Itoa(n) + " agents"
	}
}

// usageIntent maps a skill's agent-usage count to a badge colour.
func usageIntent(n int) ui.BadgeIntent {
	if n == 0 {
		return ui.BadgeGhost
	}
	return ui.BadgeInfo
}

// proposalKindLabel is the human label for a proposal's change kind.
func proposalKindLabel(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "create":
		return "Create"
	case "patch":
		return "Patch"
	case "delete":
		return "Delete"
	case "install":
		return "Install"
	default:
		return kind
	}
}

// proposalKindIntent maps a proposal kind to a badge colour: destructive last,
// additive first.
func proposalKindIntent(kind string) ui.BadgeIntent {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "create":
		return ui.BadgeSuccess
	case "patch":
		return ui.BadgeInfo
	case "delete":
		return ui.BadgeError
	case "install":
		return ui.BadgeWarning
	default:
		return ui.BadgeGhost
	}
}

// proposalAgentLabel names the agent a proposal targets, falling back to the id
// when memory stored no name.
func proposalAgentLabel(p SkillCaptureProposal) string {
	if p.AgentName != "" {
		return p.AgentName
	}
	if p.AgentID != "" {
		return p.AgentID
	}
	return "an unknown agent"
}

// proposalConfidenceLabel renders the capture confidence as a percentage.
func proposalConfidenceLabel(c float64) string {
	return fmt.Sprintf("%.0f%% confidence", c*100)
}

// proposalFindingIntent maps a linter/security finding severity to a badge
// colour. Anything not "error" is a warning (memory only emits those two).
func proposalFindingIntent(severity string) ui.BadgeIntent {
	if strings.EqualFold(severity, "error") {
		return ui.BadgeError
	}
	return ui.BadgeWarning
}

// proposalStatusLabel is the human label for a proposal's lifecycle status.
func proposalStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case proposalStatusPending:
		return "Pending"
	case proposalStatusApplied:
		return "Applied"
	case proposalStatusRejected:
		return "Rejected"
	case proposalStatusFailed:
		return "Failed"
	case "applying":
		return "Applying"
	default:
		return "Unknown"
	}
}

// proposalStatusIntent maps a proposal status to a badge colour. Only pending
// rows are actionable; the settled states read as outcomes.
func proposalStatusIntent(status string) ui.BadgeIntent {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case proposalStatusPending:
		return ui.BadgeWarning
	case proposalStatusApplied:
		return ui.BadgeSuccess
	case proposalStatusRejected:
		return ui.BadgeNeutral
	case proposalStatusFailed:
		return ui.BadgeError
	case "applying":
		return ui.BadgeInfo
	default:
		return ui.BadgeGhost
	}
}

// proposalFilterLabel is the chip label for a status bucket; "All" is a filter
// bucket, not a status memory ever stores.
func proposalFilterLabel(status string) string {
	if status == proposalStatusAll {
		return "All"
	}
	return proposalStatusLabel(status)
}

// --- skill proposal filter state ---

const (
	// defaultSkillProposalLimit is memory's own default row cap.
	defaultSkillProposalLimit = 50
	// maxSkillProposalLimit is memory's hard ceiling; a larger ?limit= is
	// clamped to it.
	maxSkillProposalLimit = 200
)

// skillProposalLimitChoices is the explicit page-size control. 200 is the
// server ceiling, so it is also where a larger ?limit= lands after clamping.
var skillProposalLimitChoices = []int{25, 50, 100, maxSkillProposalLimit}

// skillProposalStatusFilters is the status filter, in display order.
var skillProposalStatusFilters = []string{
	proposalStatusPending,
	proposalStatusApplied,
	proposalStatusRejected,
	proposalStatusFailed,
	proposalStatusAll,
}

// skillProposalQuery is the validated state of the proposals panel, derived
// from ?status= and ?limit=. The same value drives the memory request, the
// filter/limit links and the count line, so the page can never claim a limit it
// did not ask for or silently swap one control's value.
type skillProposalQuery struct {
	// Status is pending, applied, rejected, failed or all.
	Status string
	// Limit is the row cap sent to memory (50 by default, at most 200).
	Limit int
	// LimitNote explains a ?limit= that could not be honoured verbatim, so a
	// fallback is never silent. Empty when the request value was usable.
	LimitNote string
}

// newSkillProposalQuery validates the raw ?status= / ?limit= values. An absent
// (or unknown) status means pending, the review inbox. An absent or unusable
// limit means memory's 50; a limit above memory's 200 ceiling is clamped to
// 200. Every fallback that differs from the URL value is reported in
// LimitNote.
func newSkillProposalQuery(rawStatus, rawLimit string) skillProposalQuery {
	q := skillProposalQuery{Status: proposalStatusPending, Limit: defaultSkillProposalLimit}
	switch s := strings.ToLower(strings.TrimSpace(rawStatus)); s {
	case proposalStatusApplied, proposalStatusRejected, proposalStatusFailed, proposalStatusAll:
		q.Status = s
	}
	q.Limit, q.LimitNote = parseSkillProposalLimit(rawLimit)
	return q
}

// parseSkillProposalLimit validates one ?limit= value against the page's
// offered sizes and memory's ceiling, returning the effective limit and, when
// the value was not used verbatim, the copy that says so.
func parseSkillProposalLimit(raw string) (int, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultSkillProposalLimit, ""
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return defaultSkillProposalLimit, fmt.Sprintf("Limit %q is not a number — showing up to %d.", raw, defaultSkillProposalLimit)
	}
	if n > maxSkillProposalLimit {
		return maxSkillProposalLimit, fmt.Sprintf("Limit %d is above the maximum — showing at most %d.", n, maxSkillProposalLimit)
	}
	// The control offers one of the sizes below; anything else would leave the
	// page unable to show which limit is in force, so fall back and say so.
	for _, choice := range skillProposalLimitChoices {
		if n == choice {
			return n, ""
		}
	}
	return defaultSkillProposalLimit, fmt.Sprintf("Limit %d is not one of %d, %d, %d or %d — showing up to %d.",
		n, 25, 50, 100, maxSkillProposalLimit, defaultSkillProposalLimit)
}

// skillProposalsHref builds a /skills URL carrying the whole filter state, so
// switching status keeps the limit and changing the limit keeps the status.
func skillProposalsHref(status string, limit int) string {
	q := url.Values{}
	q.Set("status", status)
	q.Set("limit", strconv.Itoa(limit))
	return "/skills?" + q.Encode()
}

// activeChipVariant highlights the chip for the value currently in force.
func activeChipVariant(active bool) ui.ButtonVariant {
	if active {
		return ui.ButtonPrimary
	}
	return ui.ButtonGhost
}

// skillProposalCountLabel is the honest count line above the rows. memory
// returns no total, so a full page says "the most recent N" and points at the
// status filter instead of inventing a total; a short page really is all of
// them.
func skillProposalCountLabel(n, limit int) string {
	if n == limit {
		return fmt.Sprintf("Showing the most recent %d proposals — there may be older ones; narrow the status filter to see them.", n)
	}
	return "Showing all " + countLabel(n, "proposal", "proposals") + "."
}

// skillProposalsEmptyLabel names the filter that came back empty, so the
// history views never read like the pending inbox. The pending copy is the one
// shipped with the inbox and is asserted verbatim.
func skillProposalsEmptyLabel(status string) string {
	switch status {
	case proposalStatusApplied:
		return "No proposals have been applied yet — an approved proposal appears here."
	case proposalStatusRejected:
		return "No proposals have been rejected yet — a rejected proposal appears here."
	case proposalStatusFailed:
		return "No proposals have failed to apply yet — a failed apply appears here."
	case proposalStatusAll:
		return "No skill proposals have been recorded yet."
	default:
		return "No skill proposals are waiting for review. When automatic capture is on, a successful agent run can stage one here."
	}
}

// --- Skill load insights (the numbers the skills pages show) ---

const skillInsightsDefaultDays = 30

// skillInsightsWindows is the window switcher, in display order. The API caps a
// request at 366 days; these are the three a person actually compares.
var skillInsightsWindows = []int{7, 30, 90}

// skillInsightsView is one windowed load report as a page renders it. Report is
// nil when the fetch failed, and Err holds the user-facing message: the numbers
// are an addition to the page, so a failed insights read degrades its panel
// rather than replacing a working list with an error state.
type skillInsightsView struct {
	Days   int
	Report *SkillInsights
	Err    error
}

// parseSkillInsightsDays normalises ?days= to one of the offered windows, so the
// page never sends the API a window it would reject: an unknown or malformed
// value is the default, not an error page for a number the person did not type.
func parseSkillInsightsDays(raw string) int {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return skillInsightsDefaultDays
	}
	for _, w := range skillInsightsWindows {
		if n == w {
			return n
		}
	}
	return skillInsightsDefaultDays
}

// skillInsightsHref is the window switcher's target for one window: base with
// days replaced and the proposals filter carried over, so switching the window
// does not silently reset the panel above it.
func skillInsightsHref(base string, days int, q skillProposalQuery) string {
	v := url.Values{}
	v.Set("days", strconv.Itoa(days))
	if q.Status != "" && q.Status != proposalStatusPending {
		v.Set("status", q.Status)
	}
	if q.Limit > 0 && q.Limit != defaultSkillProposalLimit {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	return base + "?" + v.Encode()
}

// skillInsightsWindowLabel is the human window name ("last 30 days").
func skillInsightsWindowLabel(days int) string {
	if days == 1 {
		return "last day"
	}
	return "last " + strconv.Itoa(days) + " days"
}

// skillLoadDay is the date part of an RFC3339 instant from the report, which is
// always rendered on the UTC axis the rollup uses.
func skillLoadDay(instant string) string {
	if len(instant) >= 10 {
		return instant[:10]
	}
	return instant
}

// loadsBySkillID indexes the window's per-skill rows for the list table: a skill
// absent from the map was not loaded in the window.
func (v skillInsightsView) loadsBySkillID() map[string]SkillLoadBySkill {
	rows := map[string]SkillLoadBySkill{}
	if v.Report == nil {
		return rows
	}
	for _, row := range v.Report.BySkill {
		rows[row.SkillID] = row
	}
	return rows
}

// maxSkillLoads is the largest per-skill count in the window, the scale for the
// table's proportional bars. 0 when nothing was loaded.
func (v skillInsightsView) maxSkillLoads() int64 {
	var max int64
	if v.Report == nil {
		return 0
	}
	for _, row := range v.Report.BySkill {
		if row.Loads > max {
			max = row.Loads
		}
	}
	return max
}

// externalLoads is the window's unattributed load count — external MCP clients
// and system callers, the rows whose agent definition is empty. It is what the
// "Agents" card's helper line adds, so the count is never silently lost.
func (v skillInsightsView) externalLoads() int64 {
	var n int64
	if v.Report == nil {
		return 0
	}
	for _, row := range v.Report.ByAgent {
		if row.AgentDefinitionID == "" {
			n += row.Loads
		}
	}
	return n
}

// uiSkills renders the skills management page: the windowed load report, the
// pending-proposal review panel and the list of skills. A failed skills list
// fetch renders the whole-page error state; a failed proposals or insights
// fetch degrades only its own panel. ?days= picks the report's window
// (7/30/90, default 30). ?created=1 / ?deleted=1 / ?proposalApproved=1 /
// ?proposalRejected=1 / ?err= surface PRG feedback from the create/delete/review
// flows.
func (s *Server) uiSkills(c echo.Context) error {
	ctx := c.Request().Context()
	// The status/limit filter is validated before the request, so memory only
	// ever sees an accepted status and a limit within its ceiling.
	q := newSkillProposalQuery(c.QueryParam("status"), c.QueryParam("limit"))
	// The window is normalised the same way: an unknown ?days= is the default,
	// so the insights request is always one the API accepts.
	insightsView := skillInsightsView{Days: parseSkillInsightsDays(c.QueryParam("days"))}
	var (
		skills       []Skill
		skillsErr    error
		agents       []AgentDefinitionSummary
		agentErr     error
		proposals    []SkillCaptureProposal
		proposalsErr error
		insights     *SkillInsights
		insightsErr  error
	)
	var g errgroup.Group
	g.Go(func() error { skills, skillsErr = s.memory.ListSkillsIncludingArchived(ctx); return nil })
	g.Go(func() error { agents, agentErr = s.memory.ListAgentDefinitions(ctx); return nil })
	g.Go(func() error {
		proposals, proposalsErr = s.memory.ListSkillCaptureProposals(ctx, q.Status, q.Limit)
		return nil
	})
	g.Go(func() error {
		insights, insightsErr = s.memory.GetSkillInsights(ctx, "", insightsView.Days)
		return nil
	})
	_ = g.Wait()
	insightsView.Report = insights
	if insightsErr != nil {
		captureError(insightsErr)
		insightsView.Err = userFacingError(insightsErr)
	}

	var flashMsg string
	flashErr := flashError(c)
	switch {
	case c.QueryParam("created") != "":
		flashMsg = "Skill created."
	case c.QueryParam("deleted") != "":
		flashMsg = "Skill deleted."
	case c.QueryParam("proposalApproved") != "":
		flashMsg = "Proposal approved and applied — the agent that learned it loads it from its next run."
	case c.QueryParam("proposalRejected") != "":
		flashMsg = "Proposal rejected."
	case c.QueryParam("installed") != "":
		flashMsg = "Skills installed."
	}
	captureError(agentErr)
	captureError(proposalsErr)
	assistant := s.assistantAgentID(ctx, agents)
	usedBy := s.skillUsage(agents)
	var loadErr error
	if skillsErr != nil {
		loadErr = userFacingError(skillsErr)
	}
	var proposalsLoadErr error
	if proposalsErr != nil {
		proposalsLoadErr = userFacingError(proposalsErr)
	}
	return s.page(c, pageTitle("Skills"), SkillsPage(skills, loadErr, proposals, proposalsLoadErr, q, flashMsg, flashErr, assistant, usedBy, insightsView))
}

// uiSkill renders one skill: scope + provenance badges, the windowed load panel
// for this skill, the full content, the read-only Files panel, the edit form
// (description + content only — name is immutable), and a delete button with a
// confirm dialog. The files listing and the load report are separate reads, so
// a failure in either degrades its own panel instead of the page.
// ?updated=1 / ?err=1 surface PRG feedback from the update flow.
func (s *Server) uiSkill(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	skill, err := s.memory.GetSkill(ctx, id)
	var flashMsg string
	flashErr := flashError(c)
	if c.QueryParam("updated") != "" {
		flashMsg = "Skill updated."
	}
	if c.QueryParam("restored") != "" {
		flashMsg = "Skill restored."
	}
	if c.QueryParam("installed") != "" {
		flashMsg = "Skill installed from its source."
	}
	if err != nil {
		return s.page(c, pageTitle("Skill"), SkillDetailPage(nil, nil, nil, userFacingError(err), "", nil, skillInsightsView{}))
	}
	files, filesErr := s.memory.ListSkillFiles(ctx, id)
	var filesLoadErr error
	if filesErr != nil {
		captureError(filesErr)
		filesLoadErr = userFacingError(filesErr)
	}
	// The load panel reads the same report scoped to this skill: one window, one
	// subject. It is a separate read from the page's data, so a failure degrades
	// the panel instead of hiding a skill the person can still edit.
	loads := skillInsightsView{Days: parseSkillInsightsDays(c.QueryParam("days"))}
	insights, insightsErr := s.memory.GetSkillInsights(ctx, id, loads.Days)
	loads.Report = insights
	if insightsErr != nil {
		captureError(insightsErr)
		loads.Err = userFacingError(insightsErr)
	}
	return s.page(c, pageTitle(skill.Name), SkillDetailPage(skill, files, filesLoadErr, nil, flashMsg, flashErr, loads))
}

// uiNewSkill renders the create form page. ?err=1 surfaces PRG feedback from
// the create flow.
func (s *Server) uiNewSkill(c echo.Context) error {
	return s.page(c, pageTitle("New skill"), SkillNewPage(flashError(c)))
}

// uiCreateSkill handles the create form on the new-skill page (PRG): it
// forwards the fields to memory and redirects back to the list, or to
// ?err=1 when memory rejects the values (invalid slug, empty
// description/content, content over 1 MiB).
func (s *Server) uiCreateSkill(c echo.Context) error {
	ctx := c.Request().Context()
	name := c.FormValue("name")
	description := c.FormValue("description")
	content := c.FormValue("content")
	if _, err := s.memory.CreateSkill(ctx, name, description, content); err != nil {
		return redirectWithError(c, "/skills/new", err)
	}
	redirectAfterMutation(c, "/skills?created=1")
	return nil
}

// uiUpdateSkill handles the edit form on the detail page (PRG). Only
// description and content are sent — name and scope are not updatable.
func (s *Server) uiUpdateSkill(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	description := c.FormValue("description")
	content := c.FormValue("content")
	if _, err := s.memory.UpdateSkill(ctx, id, description, content); err != nil {
		return redirectWithError(c, "/skills/"+url.PathEscape(id), err)
	}
	redirectAfterMutation(c, "/skills/"+url.PathEscape(id)+"?updated=1")
	return nil
}

// uiDeleteSkill handles the delete confirm form on the detail page (PRG).
func (s *Server) uiDeleteSkill(c echo.Context) error {
	id := c.Param("id")
	if err := s.memory.DeleteSkill(c.Request().Context(), id); err != nil {
		return redirectWithError(c, "/skills", err)
	}
	redirectAfterMutation(c, "/skills?deleted=1")
	return nil
}

// uiRestoreSkill un-archives a skill the curator aged out (PRG). Memory changes
// only the lifecycle state, so unrelated metadata is preserved. pin=1 is the
// durable form: the curator never ages a pinned skill. The id comes from the
// detail page, so the redirect returns there with a flash.
func (s *Server) uiRestoreSkill(c echo.Context) error {
	id := c.Param("id")
	pin := c.FormValue("pin") != ""
	if _, err := s.memory.RestoreSkill(c.Request().Context(), id, pin); err != nil {
		return redirectWithError(c, "/skills/"+url.PathEscape(id), err)
	}
	redirectAfterMutation(c, "/skills/"+url.PathEscape(id)+"?restored=1")
	return nil
}

// uiApproveSkillCaptureProposal applies a staged proposal and returns to the review
// panel (PRG). The approve route re-runs the security scan in memory and can
// still block the write, so a failure redirects with ?err= and the panel
// re-reads the pending list — the proposal never renders as approved after a
// failed call.
func (s *Server) uiApproveSkillCaptureProposal(c echo.Context) error {
	id := c.Param("id")
	if err := s.memory.ApproveSkillCaptureProposal(c.Request().Context(), id); err != nil {
		return redirectWithError(c, "/skills", err)
	}
	redirectAfterMutation(c, "/skills?proposalApproved=1")
	return nil
}

// uiRejectSkillCaptureProposal rejects a staged proposal without writing to the skill
// library and returns to the review panel (PRG).
func (s *Server) uiRejectSkillCaptureProposal(c echo.Context) error {
	id := c.Param("id")
	if err := s.memory.RejectSkillCaptureProposal(c.Request().Context(), id); err != nil {
		return redirectWithError(c, "/skills", err)
	}
	redirectAfterMutation(c, "/skills?proposalRejected=1")
	return nil
}

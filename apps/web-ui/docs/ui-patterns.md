# UI / htmx / Alpine — patterns & unification

> **Hand-maintained mirror — not the source of truth.** The authoritative
> catalogue is the Memory graph (project `memory_coding`, pack `ui-patterns`;
> `UIPattern`, `UIComponent`, `UIRule`, `UIVariant`). Nothing generates this
> file, and a pattern is never added here first: change the graph, then update
> this mirror in the same PR. It is kept because contributors outside the
> organisation cannot reach the graph.

Authoritative reference for the web-ui gateway's rendering, interactivity, and
testing conventions. Complements the Go/templ style enforced in the gateway
package and the component-layer rules in §4. Everything here is grounded in
shipped code; paths are relative to `apps/web-ui/gateway/` unless stated. Verify
before asserting — line numbers drift.

To **choose** a layout or editing affordance (inline auto-save vs form+Save vs
modal, list/detail/settings layouts) use the named-pattern catalog in
`docs/ui-recipes.md`; this file is the cross-cutting *why* behind those patterns.

---

## 1. Page shell & composition

The full document is `appShell` (`ui.templ:28`). It renders the HTML shell
(dark theme, sidebar, topbar, scrollable main) rather than go-daisy's
`layout.PageFull` so the app can self-host htmx v4 with v2-compat config applied
immediately after load (`ui.templ:24-27`).

**Boosted `<main>`** (`ui.templ:141-151`):

```html
<main id="main-content" hx-boost="true" hx-target="#main-content"
      hx-swap="innerHTML" hx-history-elt="true">
```

`hx-history-elt="true"` is load-bearing: htmx v4 history restores select the
`[hx-history-elt]` out of the response and outerSync-swap it. Without it the
fallback targets `document.body`, which replaces the `<link>`/`<script>`s that
live in `<body>` (`ui.templ:210-224`) — see the full rationale at `ui.go:201-207`.

**Server-side page dispatch** is `Server.page` (`ui.go:208`): `render.IsPartial(r)`
→ `render.RenderPartial(w, r, partialWithTitle(title, content))` (`ui.go:210-217`),
else the full `appShell`. `partialWithTitle` (`ui.go:143`) prefixes partials with
a `<title>` so htmx keeps `document.title` in sync on boosted nav. `render.IsPartial`
checks the v4 `HX-Request-Type: partial` header and treats history-restore as
full (`render/render.go:40-49`). `pageTitle` (`ui.go:34`) joins segments with
" — " + brand; `pageTestID` (`ui.go:48`) derives the stable `page-<slug>`
`data-testid` from the first segment.

**Dominant per-page idioms:**

| Idiom | Where | Notes |
|---|---|---|
| `layout.Container(layout.ContainerLG, nil)` | `ui.templ:288`, `agent.templ:21` | go-daisy L0, `max-w-6xl` |
| `layout.Rail(nav, nil)` | `agent.templ:26` | sub-page rail (detail pages) |
| `pageHeader(group,title,description)` | `ui.templ:939` | list-page header; plain Go func so children forward into the action slot |
| `pageHeaderWithMeta(group,title,description,meta)` | `ui.templ:945` | list header with a chip row under the description |
| `detailHeader(crumbs,group,title,description,opts…)` | `ui.templ:984` | detail-page header; `group` may be `""` to inherit it from the trail root |
| `pageHead(headerSpec)` | `ui.templ:802` | **the** header renderer — both wrappers delegate to it |
| `sectionCount(label)` | `ui.templ:1051` | a collection's own count line, above the table/list it counts |
| `pageError(heading, err)` | `ui.templ:256` | fetch-failure state for a page whose error state *is* the page (`h1` + `ui.Alert`) |
| `pageErrorNotice(heading, err)` | `ui.templ:265` | fetch-failure state under an existing header (`h2` label + the same alert) |
| `ui.Section(title, SectionProps)` | `agent.templ:232` | titled panel + empty state |
| `components.PanelCard` | `components/panel.templ:47` | `ui.CardRaw` + `memory-density-comfortable`; `PanelCardOpt` replaces body/surface/border |
| `components.TableCard` | `components/table.templ:25` | `ui.CardRaw` + `memory-density-flush` (zero padding, table meets edges) |
| `components.MetaRow` / `MetaGrid` | `components/meta.templ:18,74` | definition-list cells; single label-style definition |
| `components.EmptyDash` | `components/meta.templ:55` | muted em-dash for absent values |
| `components.SubNav` / `SubNavItem` | `components/nav.templ:10,17` | sub-page nav rail |
| `components.LinkRow` | `components/list.templ:49` | list-page row: documents phone cards, sessions, recent chats, inbox |
| `components.StatusBadge` | `components/badge.templ:24` | L1 domain adapter |

`pageHeader`/`detailHeader` are **Go functions, not templ components**, because
their children must forward into the header's action slot and templ components
clear children context before the body runs (`ui.templ:945-951`,
`ui.templ:984-990`). Both are thin wrappers over `pageHead(headerSpec)`, which is
the only header renderer: one title scale, one description measure, one place
the action row and chip row are positioned.

**The header contract** (all pages, every route):

1. **Crumbs first**, always, starting with the **nav group** the page lives in
   (`Work`, `Agents`, `Memory`, `Project` — the sidebar's groups) and ending
   with the current page as an active, non-navigable item. Both maps are
   **derived from the sidebar** rather than written down beside it: a group's
   landing page is its first item (`navGroupHref` = `groupLandings()`,
   `ui.templ:679,695`) and a section's group is the group it is listed under
   (`sectionGroup` = `sectionGroups()`, `ui.templ:686,710`). A regrouped sidebar
   therefore cannot leave a header pointing at a retired page — #180 renamed
   *Memory Browser* → *Memory* and *Settings* → *Project*, and a hand-written
   map kept rendering the old vocabulary. A detail trail names its section root
   and inherits the group from it; a group that is also the trail's root is
   folded, never repeated (folded by label **and** by landing URL, so an
   `Objects` trail under the `Memory` group does not render `Memory → Objects`
   twice). Ungrouped top-level pages (Chat, Search, Sessions, Approvals, Inbox,
   Organizations) render a single active crumb — a trail root that is a real
   page (the org list) stays a link.

   Breadcrumbs render uppercase from `webui/css/app.css` (`.breadcrumbs.text-sm`) —
   never per call site.
2. **`h1` is text only.** Title scale is `text-2xl font-bold tracking-tight
   lg:text-3xl` everywhere. `TitleLeading` is for an identity tile (the agent
   icon), never a badge.
3. **Chips go under the description** (`Meta`: type, branch, status, version,
   "updated …"). Never inline with the title, never in the action slot.
4. **Counts are not header material.** A count belongs to the collection it
   counts — `sectionCount` above the table, or the section/table's own summary.
5. **One `h1` per page.** `pageError` is for a page whose error state *is* the
   page; a page (or a swapped fragment) that already rendered its header uses
   `pageErrorNotice`, so the error never adds a second `h1`.
6. **Actions sit on the right**: zero, one, or two render inline; three or more
   keep the first inline and collapse the rest behind a "More" dropdown
   (`headerActions`, `ui.templ:852`). A destructive entry carries `Danger: true`
   so it reads as destructive inside the menu too. The backups detail page is
   the one page with three actions today (back / download / delete).

**Action rows in a card follow the same handedness as the header:** the row is
right-aligned and the primary action is rightmost; a secondary or destructive
action sits to its left (`Reject` → `Approve`). A review decision row reuses
`components.InlineFormActions` (`components/form.templ:83`) for the alignment
rather than hand-rolling `justify-end`; see `ui-recipes.md` `edit.row-action`
(review variant) for the full contract.

`objectDetailHeader` (`objects.templ:902`) now renders through `detailHeader`
with `Meta`, so object pages share the same header. Its one special case is
`detailHeaderOpts.KeepTrailLinks`: an **origin trail** (an object opened out of
a document's extraction history, a run opened from its schedule) describes where
the page was reached from, so the trail keeps every link and marks nothing
active — the `h1` names the page.

---

## 2. PRG (post/redirect/get) flow contract

Canonical mutation shape: `form → POST → 303 → GET with a query flag →
flashToasts`. Flags are `?updated=1`, `?created=1`, `?deleted=1` (etc.); errors
ride `?err=<urlencoded>`.

Bulk actions carry the action and its counts instead of a single flag: the objects
selection bar redirects with
`?bulk=<label_add|label_remove|status|delete>&bulk_n=<applied>&bulk_f=<failed>`,
and `objectsBulkFlash` (`objects_bulk.go`) builds the toast, so a partial failure
reports what did change instead of failing the whole request.

**Helpers** (all in `ui.go` unless noted):

| Helper | Where | Does |
|---|---|---|
| `flashToast(kind, message)` | `ui.go:163` | inline script pushing into the Alpine `#toast-container` queue, or stashing `sessionStorage["memory-toast"]` for full loads; duration from `toastDurationMs` (`error` → `0`) |
| `flashToasts(flashMsg, flashErr)` | `ui.templ:1337` | renders error-then-success toast pair; both skipped when unset |
| `flashError(c)` | `ui.go:185` | decodes `?err=`; `"1"` is the legacy generic-failure sentinel |
| `redirectWithError(c, path, err)` | `ui.go:178` | 303 to `path?err=<urlencoded>` |
| `render.RedirectAfterMutation(w,r,path)` | go-daisy `render/render.go:129` | `HX-Redirect`+200 for HTMX requests, 303 otherwise |

The toast queue itself is `ui.ToastQueueWithProps` in the shell (`ui.templ:93`),
Alpine-owned (queue add, dismiss timer, countdown, hover-pause — `app.js:36-45`).

**Toast severity.** The queue is severity-driven: an **`error` toast is
persistent** — duration `0`, no auto-dismiss timer — and renders an explicit
close button; `success`/`info`/`warning` auto-dismiss and are dismissible by
clicking the toast. The severity→duration rule has one definition per side:
`toastDurationMs` (`ui.go:168`) for server `flashToast`/`flashToasts`, and
`toastDuration` (`app.js:139`) for client-side `toast()` calls (inline-save
`HX-Trigger`, stashed flash). Keep the two in step. Persistence is implemented
in go-daisy (`ToastQueueInitPausable` + `toast-queue.templ`): a `duration <= 0`
toast arms no timer, shows no countdown bar, is not click-dismissable, and
renders the close button.

**Rule for redirects:**

- **`render.RedirectAfterMutation`** — use when the mutation can be reached by an
  htmx/boosted submit (single-row htmx submit, or any form inside the boosted
  `<main>`). It gives htmx an `HX-Redirect` and plain browsers a 303.
- **`redirectWithError`** — the error path: carry the real message so the target
  page surfaces it (no state change).
- **`c.Redirect(http.StatusSeeOther, …)`** — only for a guaranteed full-page
  (non-boosted) form post.

**Current inconsistency:** settings/shell-chrome flows use
`RedirectAfterMutation` — assistant (`settings_handlers.go:552`), providers
(`settings_providers.go:455`, with the shell-chrome rationale at
`settings_providers.go:418-422`), project delete/transfer/restore
(`org_context.go:516,580,611`). Several CRUD handlers instead emit raw 303s —
`schedules.go:149,164,173`, `org_context.go:368,434,450`. Raw 303 is correct for
non-boosted posts but would force a full navigation if the same form were ever
boosted. Unify on `RedirectAfterMutation` for any mutation a boosted submit can
reach; keep raw 303 only where the form is provably full-page.

Why shell chrome matters: a boosted 303 swaps only `#main-content`, leaving
elements outside it (topbar "Assistant" button, sidebar provider-warning badge)
stale until a manual refresh — hence `RedirectAfterMutation`'s `HX-Redirect`
full reload (`settings_handlers.go:534-541`, `settings_providers.go:418-422`).

---

## 3. htmx ownership in components

Policy:

> The page/integration site owns `hx-target`, `hx-swap`, `hx-trigger`,
> `hx-include` — pass them through `Attrs`. A component may own only
> self-contained client hints that are meaningless without it
> (`data-copy-target`, `data-dialog-autoopen`). A component whose whole contract
> is a swap region may ship a default but must expose an override.

Consequences:

- **Boosting is shell-wide** (`hx-boost` on `<main>`, `ui.templ:141-151`), not
  per-link. Opt a subtree out with `hx-boost="false"` where a full navigation is
  wanted (or the surface has third-party JS that can't survive a swap — see
  `render.ForceReload`, `render/render.go:156`).
- **Partial rendering** is decided by `render.IsPartial` + the `page()` dispatch
  (`ui.go:208-217`); pages never hand-branch on `HX-Request`.
- **Flash/title handling** lives in the page/dispatch layer, not components:
  title via `partialWithTitle` (`ui.go:143`), flash via `flashToasts` in the page
  body (`agent.templ:324`).
- **`hx-preserve`** (`render/render.go:149`) is available for elements that must
  survive any swap, but is discouraged in favor of rendering those surfaces
  outside `#main-content` (sidepanel, object preview — `ui.templ:128-130`).

### List filters refresh a region, never the document

A filter control on a list surface replaces the results region in place: the
header, the stats strip, the toolbar the user is operating, and the document
itself all stay. The rules, and the failure each one prevents:

- **`hx-get` goes on the `<form>`**, not on a child `<select>`. htmx v4
  serializes the enclosing form only when the source element *is* the form.
- **Request the page URL**, never a fragment route: `hx-get="/objects"` with
  `hx-target="#objects-results"`, `hx-swap="outerHTML"`, `hx-push-url="true"`.
  htmx pushes the *request* URL, so pushing `/objects/partial?…` would leave an
  address bar that does not reload as a page.
- **Set `hx-target`/`hx-swap` explicitly.** `<main>` carries
  `hx-target="#main-content" hx-swap="innerHTML"` and htmx propagates those to
  descendants, so an un-targeted filter swaps the whole page body back in.
- **The server picks page vs region from `HX-Target`** —
  `targetsResultsRegion` in `list_filters.go`, called from the handler. Pages do
  not hand-branch on `HX-Request` (see the partial-rendering rule above).
- **Never `form.submit()` from a `change` handler.** `submit()` does not
  dispatch a `submit` event, so htmx's boosted form never sees it and the
  browser performs a full document load — the exact bug this contract exists to
  prevent. Where a control genuinely needs to submit a form, use
  `requestSubmit()`.
- **Triggers are chosen per control.** A select-only filter form is
  `hx-trigger="change, submit"`. A form that also carries a free-text field is
  `hx-trigger="change target:select, submit"`: only a `<select>`'s change
  applies, so typing a query and tabbing away does not fire a search. A query
  form is `submit` only.
- **Two forms keep each other's state in hidden inputs** and refresh those
  blocks out of band (`hx-swap-oob="innerHTML"`). Otherwise a search after a
  branch change silently drops the branch.
- **Server-rendered chrome the filter changes is refreshed out of band too**
  (the search results count in the header, the branch-scoped stats strip), or,
  when it is pure selection state, painted from the input by CSS —
  `.memory-provenance-segment:has(> input:checked)` — so a swap cannot leave two
  segments lit or the previous mode filled. The same applies to a control the
  filter response changes the *existence* of: the objects filter row hides its
  actor picker while a search is active, so a response that starts or ends a
  search replaces the row as well (the server tells which form asked from
  `HX-Source`, `hxSource` in `list_filters.go`). Refresh the row only when it can
  differ, though: replacing it on a branch change drops focus out of the select
  the user just operated.
- **Mark the elements that replace a list a user can select rows in.** htmx
  dispatches `htmx:after:swap` on the element that issued the request, but
  substitutes the swap target when that element is no longer in the document —
  which is exactly what replacing a region does to the sort links inside it. Put
  the same marker (`data-objects-list-refresh`) on the forms, the sort links and
  the region, and match the event target exactly: a "load more" button that lives
  inside the region must not clear a selection it only appended to.

The helper is `apps/web-ui/gateway/list_filters.go` (`filterFormAttrs`,
`submitFilterFormAttrs`, `selectFilterFormAttrs`, `regionFilterAttrs`); the
region ids live there too. Browser-level proof:
`tests/e2e/specs/gateway-smoke/list-filters.spec.ts` and
`tests/e2e/specs/js/list-filter-wiring.spec.ts`.

---

## 4. Interactive-widget inventory

Component layers — imports flow down only: **L0** go-daisy primitive, **L1**
domain adapter (domain → intent, no extra markup), **L2** app composite (markup
only; no domain, routes, or config), **L3** page-local helper (private to one
page; promote on reuse), **L4** page. A new component earns extraction when it
has ≥2 call sites or encapsulates an invariant (ids, `data-testid`, `aria-*`,
htmx wiring); otherwise inline it.

Legend: L0 = go-daisy primitive, L3 = page-local helper.

| Widget | Implementation | Layer | Open/closed state rendering |
|---|---|---|---|
| Visibility listbox | `agent.templ:440-517` + `agent_visibility_dropdown.go:14` | L3 | Alpine `x-data`/`x-show`; closed state rendered **server-side** `style="display:none"` (`agent.templ:491`) |
| Icon picker | `ui.IconPicker` (go-daisy `icon-picker_templ.go:50` + runtime); used `ui.templ:484`, `agent.templ:403` | L0 | go-daisy runtime `commit()` + hidden input |
| Color picker | `ui.ColorPicker` (go-daisy `color-picker_templ.go:89` + runtime); used `ui.templ:494`, `agent.templ:416` | L0 | text input is the real form control; swatch synced |
| Checkbox pickers (skills/delegation) | `checkboxPicker` (`ui.templ:1140`); used `ui.templ:508,525`, `agent.templ:591,629` | L3 | `ui.SoftBox` of checkbox rows; visible + hidden empty note |
| Model select | `modelSelect` (`ui.templ:1284`) | L3 | native `<select>` with optgroups + synthetic "(current)" option |
| Native `<dialog>` | `ui.Dialog` (go-daisy `dialog_templ.go:42`, emits `<dialog>`); `agentFormDialog` (`ui.templ:458`) | L0 | `showModal()` via `MemoryApp.openDialog` |
| Confirm dialog | `ui.ConfirmDialog` (go-daisy `confirm-dialog_templ.go:33`); `deleteConfirmDialog` (`ui.templ:569`) | L0 | `MemoryApp.openDeleteConfirm` |
| Dialog auto-open | `components.DialogAutoOpen` (`components/dialog.templ:9`) → `data-dialog-autoopen` | L1 | `app.js` opens on load + after htmx swap (`app.js:671-678`) |
| Toasts | `ui.ToastQueueWithProps` (`ui.templ:93`) + `flashToast` (`ui.go:163`) | L0 | Alpine queue; add/dismiss/countdown; `error` toasts are persistent (`duration 0`) with a close button, others auto-dismiss + click-to-dismiss |
| Command palette | `ui.CommandPalette` (`spotlight.templ:48`, go-daisy `command-palette_templ.go:49`) | L0 | `⌘K` modal; rows htmx-nav + uncheck `#spotlight-toggle` |
| Popover (row action menus) | `ui.Popover` (go-daisy `popover_templ.go:75`); `org_context.templ:80,445-457` | L0 | `window.goDaisy.popover.closeAll()` runtime |
| Dropdowns | `ui.Dropdown` (go-daisy `dropdown_templ.go:31`); project switcher `auth_ui.templ:180`, account menu `account_menu.templ:13`, search-mode split button `objects.templ:34`, objects actor picker `objects.templ:225` | L0 | daisyUI focus/focus-within + `go-daisy-a11y.js`; **every trigger must carry `data-gd-menu-trigger`** so the runtime owns the closed marker, roving focus and truthful `aria-expanded` (an unwired trigger sticks closed after the first outside click) |
| Search-mode split button | `objects.templ:34-100` + `objectsSearchModes` (`objects.go:665`) | L3 | `role="menuitemradio"` + `aria-checked`; submits `name="mode"` |
| Actor picker (objects filter) | `objectsActorFilter` (`objects.templ:225`), groups `objectsActorGroup` (`objects.templ:289`), rows `objectsActorOptionItem` (`objects.templ:300`), mark `objectsActorAvatar` (`objects.templ:327`) | L3 | `ui.Dropdown` menu; `role="group"` per Users/Agents, `role="separator"` before them; each row submits `name="actor"` as `<type>:<id>` so the pair cannot desync; avatars are decorative (`aria-hidden`) |
| Objects bulk selection | `objectsBrowserBulkBar` (`objects_browser.templ:602`) + `objectsBrowserBulkDialogs` (`objects_browser.templ:668`), model `objectsBrowserSelectionJS` (`objects_browser.go:19`) | L3 | Alpine `sel` array on the page root; row checkboxes carry no `name`; each dialog owns its own `<form>` and submits the selection as one CSV `ids` to `POST /objects/bulk` |
| autogrow + char-count | `app.js:488-567` (`data-autogrow`, `data-char-counter`) | vanilla `data-*` | delegated on `document`, re-run on `htmx:after:swap` |
| Schema property rows | `app.js:591-614` (`data-add-property` / `data-remove-property`) | vanilla `data-*` | clones a `<template>` row |
| Generic dialog open/close | `app.js:573-589` (`data-dialog-open` / `data-dialog-close`) | vanilla `data-*` | `showModal()` / `close()` |
| Blueprint edit-gate confirm | `app.js:619-640` (`data-requires-confirm`) | vanilla `data-*` | intercepts submit, re-submits on `close` confirm |
| Chat surface | `chat.js` (page client) | JS-heavy | SSE stream, bubbles, session rail |
| Session bulk selection | `chat.js` (`selectionMode`, `.session-select`) + server-rendered row checkboxes (`chat.templ:562`, footer bar `chat.templ:143`) | JS-heavy | server renders the checkboxes hidden and the footer bar hidden; `chat.js` toggles them, mirrors the checked set onto `select-all` (incl. indeterminate), and re-applies after every rail refresh |
| Assistant side panel | `sidepanel.js` (drawer outside `#main-content`, `sidepanel.templ:14`) | JS-heavy | `window.MemorySidepanel` API, localStorage transcript |
| Object preview drawer | `object-preview.js` (`object_preview.templ:17`) | JS-heavy | HTMX fetch of `/objects/:id/preview` |
| Public share page | `share-agent.js` | JS-heavy | self-contained, no shell/htmx |
| Voice call | `voice.js` | JS-heavy | LiveKit UMD client |
| Usage charts | `usage-charts.js` | JS-heavy | dependency-free SVG bars |

The visibility listbox's `style="display:none"` is **not** redundant with
`x-show`/`x-cloak` — see §6.

---

## 5. Alpine vs `data-*` vs go-daisy — policy

**Current reality.** Alpine is bootstrapped once in the app shell
(`@alpine.Tag()`, `ui.templ:181`) and then drives **two** custom widgets:

- The visibility listbox (`agent.templ:440-517`) — Alpine `x-data`/`x-show`/`x-cloak`.
- The org bulk-delete toolbar (`org_context.templ:289,310,330`) — Alpine `x-data`/`x-show`.

The toast queue (`ui.templ:93`) is Alpine-owned but comes from go-daisy
(`ui.ToastQueueWithProps`). Everything else is:

- **`data-*` delegation** in `webui/static/js/app.js` (one `document`-level
  listener per concern, survives htmx swaps), **plus**
- **go-daisy L0 runtime scripts** (icon picker, color picker, popover,
  command palette).

**Rule for the next widget:**

1. Prefer **go-daisy L0** if it exists (icon/color picker, dropdown, dialog,
   popover, palette, disclosure, toast queue). Do not reimplement.
2. For a genuinely custom control, prefer **`data-*` delegation in `app.js`**
   over Alpine — it is the established, single-file pattern, and its `data-*`
   attributes are what the unit contract tests assert on
   (`components/components_test.go`).
3. Reach for **Alpine only when the widget needs reactive local state
   keyboard/ARIA listbox semantics** (the visibility listbox case), and then
   follow §6's closed-state rule strictly.

---

## 6. htmx v4 + Alpine: the same-id attribute-restore trap

Tracked as **issue #1267** (open). Root cause, precisely:

htmx v4's `innerHTML` swap **copies then restores attributes for same-`id`,
same-tag elements** (the stable-id CSS-transition path). Across a swap, htmx
morphs the previous DOM element's attributes onto the incoming element, then
restores the incoming element's original attributes after settle. The incoming
server fragment has no inline `display`, so the restore **drops the inline
`display: none`** that Alpine's `x-show` had set on the previous DOM. Result: the
swapped-in element ends `display: block` while Alpine's data still says hidden.

Three facts that make this a trap:

- **`x-cloak` does NOT protect the post-swap window.** Alpine removes `x-cloak`
  via microtask; htmx's restore snapshot is pre-Alpine, so the restored
  attributes are captured before Alpine ever touched the fresh node.
- **Alpine's MutationObserver does auto-init swapped subtrees**, but it runs
  during htmx's settle window — after the attribute restore that stripped the
  inline `display`.
- The **`id` is what opts the element in**: only same-`id` elements enter the
  restore path.

**Rule for authors** — an Alpine-toggled element must satisfy one of:

- **(a)** have **no `id`**; or
- **(b)** render its closed state server-side — `style="display:none"` — so the
  restored attribute set already carries the hidden state (this is what the
  visibility listbox does, `agent.templ:475-491`, fixed in #1265); or
- **(c)** use `x-if`/`<template>` so nothing exists in the DOM when hidden
  (immune to attribute restore).

**Adopted fix: the `hx-alpine-compat` extension (#1275).** The official
extension is **now adopted** — vendored at
`webui/static/js/hx-alpine-compat.js` and loaded synchronously in `ui.templ:180`
after `htmx.min.js` (`ui.templ:147`) and before the deferred Alpine bootstrap
(`@alpine.Tag()`, `ui.templ:181`). It covers **all htmx swaps** by deferring
Alpine's mutations for the duration of the swap
(`window.Alpine.deferMutations()`) and flushing them once it settles
(`flushAndStopDeferringMutations()`), so Alpine always initialises the swapped
subtree against the settled (post-restore) DOM. **This is what fixes #1267** —
upgrading htmx from `4.0.0-beta6` to `4.0.0` final did **not**: the upstream
`__startCSSTransitions` / same-id restore path is byte-identical in both builds.

**Other platform-level options** (not adopted): `htmx.config.morphIgnore =
["style"]`; or `hx-swap="innerHTML settle:0"` to skip the settle-window restore.
The extension is preferred because it fixes the whole class rather than one
attribute. `ui.templ:155-159` still sets only `implicitInheritance`, `noSwap`,
and `defaultTimeout`.

---

## 7. JS widget architecture (known debt)

Static scripts load in `ui.templ:180-189`:

| File | Responsibility |
|---|---|
| `hx-alpine-compat.js` | htmx `alpine-compat` extension (#1275): defers Alpine mutations across every htmx swap so Alpine initialises against the settled DOM — see §6 |
| `app.js` | app-level client: `data-*` delegation, toasts, agent form/delete dialogs, autogrow/char-count, schema-editor dialogs, `MemoryApp` facade (`app.js:681-688`) |
| `chat-transport.js` | shared no-DOM chat helpers: `parseSSE`/`streamSSE` wire transport + `agentIconifyClass` normalization (loaded on the shell **and** the public share page) |
| `chat-components.js` | shared renderers: tool-call badges, thinking blocks, A2UI surface cards — "exactly one implementation to keep in sync" |
| `chat-stream.js` | shared streaming engine (`createEngine`); pure helpers + stateful engine taking a host `ctx` |
| `chat-host.js` | shared host glue: composer helpers, drag-resize width, timeline sort, SSE dispatcher, gateway POST |
| `chat.js` | `/chat` page client (SSE, persistence, session rail) |
| `sidepanel.js` | global assistant drawer (outside `#main-content`; localStorage restore) |
| `object-preview.js` | inline object-reference preview drawer |
| `share-agent.js` | public share page — deliberately self-contained (no shell/htmx/engine); loads only `chat-transport.js` |
| `usage-charts.js` | dependency-free SVG bar charts |
| `voice.js` | LiveKit voice-call client (wires elements rendered elsewhere) |

`chat-components.js`, `chat-stream.js`, and `chat-host.js` were extracted from
the `chat.js`/`sidepanel.js` pair precisely to kill duplication — see the
"used to duplicate" note in `chat-host.js:4-7` and the "pixel-identical … one
implementation" headers in `chat-components.js:3-4` / `chat-stream.js:4-5`.

**Known debt:** card rendering (thinking/approval/question cards, session-rail
rows) and the composer bar are still partially duplicated between `chat.js` and
`sidepanel.js` — `chat-host.js` absorbed the composer helpers and drag-resize,
but the two surfaces each keep their own element/state accessors and
page-local callbacks (see `chat.js:92-102` vs `sidepanel.js:71-81`). Treat any
new chat-surface work as an opportunity to move shared markup/behaviour into
`chat-host.js` rather than adding a third copy.

---

## 8. Testing

- **Render/unit tests assert the contract — not class strings.** ids,
  `data-testid`, `aria-*`, `hx-*`, `data-copy-target`, `data-dialog-autoopen` —
  and omission where it matters. Class order is not the contract; a theme tweak
  must not fail a unit test. The few exceptions (tool-group disclosure bases,
  confirm-dialog icon circle) are deliberate.
- **Hermetic js-dom gate** — `apps/web-ui/tests/e2e/js-dom.config.ts` targets
  only `specs/js/`, starts no server, and loads the shipped
  `chat-components.js` verbatim into a bare page via `page.addScriptTag`
  (`specs/js/a2ui-wiring.spec.ts`). It guards the #1216-class defect (a runtime
  `ReferenceError` a syntax check can't see). Run
  `npx playwright test --config=js-dom.config.ts` (or `task e2e:js`); the same CI
  job runs `node --check` over every static script first
  (`tests/e2e/README.md:332-379`).
- **Playwright e2e** — `apps/web-ui/tests/e2e/playwright.config.ts` (session mode,
  real gateway + Zitadel + memory API) owns visual/interaction coverage: navigation,
  mutations, live-LLM scenarios. Not CI-runnable; `tests/e2e/README.md` documents
  the coverage, the `data-testid` convention (`page-<slug>` anchor), and the known
  gaps per feature area.

---

## 9. Role gating & untrusted content

- **Hide, don't disable.** A control the caller's role cannot use must not render
  at all — not render `disabled`. Derive the role once from the caller's org
  access tree (`orgRoleFor`/`isOrgAdmin` in `org_context.go`) and gate the render
  on it; never re-derive the role locally. Sidebar entries are appended only when
  the role holds (`sidebarGroups`/`orgSidebarGroups`, `ui.go`). Hide nav entries
  entirely for wholly admin-only pages: landing a non-admin on a page that
  degrades to a 403 is worse than not showing the link.
- **Never `innerHTML` agent-produced content.** Agent/LLM output is untrusted.
  Render markdown through `renderMarkdown` (`markdown.go` — goldmark +
  `bluemonday.UGCPolicy`, raw HTML escaped, dangerous link schemes stripped) and
  then `templ.Raw`; for a plain string use `textContent`, never `innerHTML`. Do
  not feed unsanitized agent output straight into `templ.Raw`.

# docs-astro — the Memory docs site (Astro/Starlight)

The published documentation: Astro 7 + Starlight, themed against the product web
UI, served at `docs.memory.emergent-company.ai` by the app ingress (the dev
environment serves the same tree at the `dev` host of that zone). It is the
**only** docs system — the MkDocs Material site that published to GitHub Pages
is retired, and there is no second tree to keep in step.

```
docs-astro/
  astro.config.mjs        site config, sidebar, Expressive Code theme
  src/content.config.ts   Starlight content collection (Content Layer)
  src/styles/brand.css    product tokens → Starlight tokens
  src/assets/monogram.svg brass "M" logo (copied from the app's brand mark)
  public/favicon.svg
  public/assets/tutorials/<slug>/   screenshots (WebP), recordings, captions, manifests
  src/components/         Card, CardGrid, CardIcon, ConnectOptions, Screenshot, ThemeToggle
  src/content/docs/       every page — authored here, tutorials generated
  src/lib/llms.ts         reads the repo-root docs/llms*.md for the endpoints below
  src/pages/              /llms.md, /llms.txt and the two SDK references, emitted at build
  scripts/shots.mjs       Playwright capture runner for the shot plans
  scripts/redact-tutorial-shots.mjs  PII masking for hand-captured figures
  scripts/build-figures.mjs          PNG → WebP + manifest.json, in place
```

## Run it

```bash
cd docs-astro
npm ci
npm run dev       # http://localhost:4321/
npm run build     # dist/
npm run preview   # serve dist/ on :4322
```

Astro 7 runs `dev` as a background daemon: `npx astro dev status|logs|stop`.

`site` in `astro.config.mjs` is the canonical origin (canonical tags, sitemap,
Open Graph); `DOCS_SITE` overrides it so the dev deployment names itself. `base`
is `/` because the site owns its hostname, which is why internal links are
root-relative and a page's figures are `/assets/...`.

Measured on this host for the 16-page subset: **cold build 4.4 s**, home page
6.2 KB gzipped HTML, User Guide 8.9 KB, Developer Guide 6.5 KB, `dist/` 2.4 MB
(of which Pagefind's index is 816 KB), `_astro/` 220 KB — 97 KB of that is
Scalar's client bundle, the only hydrated island on the site.

## Why Astro over Zensical

Zensical is the low-risk MkDocs exit (Material is EOL 2027-05-05), but it has no
component model — its Module API is unshipped. Astro/Starlight gives the docs:

- **Islands** — a page stays static HTML with one hydrated widget on top
  (`<ApiExplorer>`, `<GraphViewer>`) without a React app build.
- **Content Layer** — generate one page per object type / endpoint from
  `schema.dbml` (rendered on demand by `task schema:dbml`, not checked in) and
  the OpenAPI spec, validated by zod at build time, instead of hand-maintaining
  `developer-guide/schema.md` (23 KB of prose).
- **A settled ecosystem** — Scalar for the API reference (used below), Pagefind
  search, `llms.txt`, ~60 maintained Starlight plugins.

## Theme: product tokens, not a borrowed theme

The web UI theme is daisyUI dark-only, declared once in
`apps/web-ui/gateway/webui/css/app.css` (`@plugin "daisyui/theme"`). Third-party
"looks like X" themes were rejected: the ones that resemble the product are
single-maintainer and stale, and adjusting one costs more than writing the
mapping. `src/styles/brand.css` maps the app's tokens onto Starlight's variables
and ports the `.memory-md` prose rules one-for-one:

| Product (`app.css`) | Docs (`brand.css`) |
|---|---|
| `--color-base-100/200/300` (ink navy) | `--sl-color-bg-nav`, `--sl-color-bg`, `--sl-color-black` |
| `--color-base-content` | `--sl-color-text`, `--sl-color-white`, gray ramp |
| `--color-primary` brass | `--sl-color-text-accent`, `--sl-color-accent*`, links, buttons |
| `--color-accent` mint / `--color-secondary` steel | aside variants (`tip` mint, `note` steel) |
| `html { font-size: 15px }` | same (docs type scale identical to the app) |
| body brass/steel radial glows | same gradients on `body` |
| `--radius-field .25 / --radius-box .5 / --radius-selector 1rem` | `--mem-radius-field/box/selector` (aliased from the design system's `radius.*` tokens), used for every radius: buttons + inline code + badges, cards + code frames + asides, sidebar pills |
| `.memory-md` h1/h2 hairlines, table header tint, brass inline code, blockquote bar | same rules |
| dark-only (`themes: dark --default`) | dark is canonical; light is derived (see below), one-button topbar switch, pre-paint guard in `<head>` |

### Light theme: derived, not designed

The product app ships **one** theme, so dark stays canonical and the light theme
is arithmetic on the same tokens, not a second design:

- hue and chroma are kept, lightness is inverted (`L' = 1 − L`), and each value
  is pulled toward the surface until it clears AA as ink on white;
- accents are the exception: `--color-primary` brass at `L = 0.74` is a **fill**
  colour (2:1 on white), so as text it is darkened to `L = 0.52` — the same
  relationship the app has between a brass button and `primary-content` ink;
- `--sl-color-white` stays "highest-contrast ink" and `--sl-color-black` stays
  "background", because that is what Starlight's own components assume (they
  flip in its light theme too);
- every hairline, tint and overlay in the rules goes through a `--mem-*`
  variable, so a theme is one token block and the rules never branch.

Verified with computed-style sampling in Chrome DevTools on `/`, `/go-sdk/`,
`/swift-sdk/`, `/cli/`, `/developer-guide/security-scopes/` and `/api-reference/`, at 1440 px
and 620 px: no element below AA contrast in either theme, and no light-on-light
or dark-on-dark block in either direction.

Three cascade traps this costs, worth knowing before touching the file:

- **`html > body` for the page colour.** The embedded Scalar bundle injects its
  own preflight (`body{background-color:var(--scalar-background-1)}`) *later* in
  the cascade, so a plain `body` rule loses and a light API page paints a dark
  body under a light header. Specificity, not order, is what fixes it.
- **The pre-paint guard must be theme-aware** (`html[data-theme='light']`,
  plus a `prefers-color-scheme` twin for the first paint), or a light reader gets
  one frame of `#0e1017`.
- **Expressive Code needs both theme slots** (`themes: ['github-dark-default',
  'github-light-default']`) and its *frame* colours (`--ec-frm-*`: tab bar,
  active tab, terminal title bar, tooltip) live in `brand.css`, because they
  have to track `--mem-*`; setting them in `astro.config.mjs` pins them to one
  theme.

### The switch in the topbar

`src/components/ThemeToggle.astro` overrides Starlight's `ThemeSelect`, the
component slot Starlight renders in the topbar (and, below 50 rem, in the mobile
drawer footer). It is one ghost icon button (30 px, `--radius-field`, muted until
hover, brass `:focus-visible` ring) rather than a native `<select>`: two states,
one click, no menu.

**It stays in the topbar on mobile**, which is not where Starlight puts it:
Starlight hides the whole header `.right-group` below 50 rem because the fixed
menu button owns that corner, and offers the theme control only inside the
drawer. The override brings the group back, hides the two things the drawer
already duplicates (social icons, language select), and hides the drawer copy, so
the switch is on screen at every width without opening the menu. No margin or
offset is needed: Starlight pads the header's inline-end by the menu button's
width on exactly the routes that render that button (`[data-has-sidebar]
.header`), and splash routes render neither. Verified at 320/360/390/430/620 px
on a sidebar page and both splash routes: no overlap with the search control or
the menu button, no horizontal scroll.

Below 50 rem the search collapses to a glyph, so it is pushed to the end of the
bar to sit beside the switch (its wrapper takes `margin-inline-start: auto`, the
header gap sets the 15 px between them) and both controls are painted as **bare
glyphs**: no field background, no border, and hover changes the ink colour only.
A fill on hover is the wrong idiom on touch — a tapped button keeps `:hover`, so
the fill sticks and reads as a broken control. The desktop search keeps its
bordered field, where the background actually delineates an input.

- The glyph is the theme the reader is **in** — moon on dark, sun on light —
  and both icons ship in the HTML, swapped in CSS off `data-theme`, so the
  correct one is painted with the first frame instead of after hydration.
- `auto` remains the default: with no stored preference the pre-paint script
  resolves the theme from the OS and the button shows what was resolved. The
  first click stores an explicit `light`/`dark` in `localStorage.starlight-theme`;
  deleting that key returns the reader to OS-following.
- Overriding the component also overrides its script, which is where Starlight
  keeps the theme logic (`data-theme`, storage, the OS-change listener), so
  `ThemeToggle.astro` reimplements those three pieces. The `starlight-theme-select`
  element is kept as the wrapper, so any Starlight CSS still keyed on that tag
  keeps its hook.
- `aria-label`/`title` are rewritten per resolved theme ("Switch to dark theme"),
  so the announced action is never stale.

`color-scheme` flips with the theme, so native controls (scrollbars, form
widgets, the select popup of any future control) follow.

### The bar on splash routes

The home page and the API reference render no sidebar, and Starlight lays the
header out against the viewport on those routes while the content is confined to
`--sl-content-width` and centred. So the logo sat at the 22.5 px nav gutter and
the right-hand icons at the screen edge — 232 px outside the column at 1440 px
wide, and further out as the viewport grows. `brand.css` copies the column's own
geometry onto the bar
(`:root:not([data-has-sidebar]) header.header`), in Starlight's two regimes:

- **below 72 rem** the column is left-anchored in the content gutter, so the bar
  takes `--sl-content-pad-x` on the left and stops where the column stops
  (`100% - pad - width`, floored at the pad). Note that this is the *content*
  gutter, not `--sl-nav-pad-x`: between 50 and 72 rem those differ (15 px vs
  22.5 px) and the nav value leaves the logo 7.5 px out;
- **from 72 rem** Starlight centres the column (`margin-inline: auto`), so both
  sides become its margin, `(100% - width)/2`, floored at the pad so a full-bleed
  column (the API reference is 96 rem) is not pulled to zero.

The media query is the same one Starlight uses for the centring, so the bar
changes regime exactly when the prose does. `rem` in a media query resolves
against the *initial* font size (16 px), not `html { font-size: 15px }` — 72 rem
here is 1152 px, not 1080. Measured on `/` and `/api-reference/` from 390 to
1600 px: logo left edge and last icon right edge both exactly on the column
(0.0 px delta) at every width, including the left-anchored 945–1151 px band;
sidebar routes are untouched (logo at the nav gutter, icons at the header edge).

Two Starlight details cost real time and are worth knowing before editing
`brand.css`:

- Starlight nests `<div class="header">` inside `<header class="header">`, so a
  header rule must target `header.header` or it draws a second, inset hairline.
- `.not-content` is an **opt-out class the element carries** (LinkButton, card
  CTAs), so `:not(:where(.not-content *))` does not exempt it — that selector
  misses the element itself and underlined every button. The prose link rule
  needs both `:not(.not-content)` and `:not(:where(.not-content *))`.

## Authoring a page

A page is a `.mdx` file under `src/content/docs/`, and it is the only copy of
that page. Frontmatter `title` becomes the H1, so the file does not repeat it:

```mdx
---
title: "Provider setup"
description: "One line for search results and social cards."
---

Prose is Markdown. A page that uses a component imports only it:

import { Aside, Tabs, TabItem } from '@astrojs/starlight/components';
import Screenshot from '../../../components/Screenshot.astro';
```

| Construct | Use |
|---|---|
| `# H1` | not needed — Starlight renders `title` as the page heading |
| note/caution box | `<Aside type="note\|tip\|caution\|danger" title="…">` |
| content tabs | `<Tabs><TabItem label="…">…</TabItem></Tabs>` |
| icon | `<Icon name="lucide:rocket" />`, or `icon="lucide:rocket"` on a `<Card>` |
| card grid | `<CardGrid><Card title="…" icon="lucide:…">…</Card></CardGrid>` |
| figure | `<Screenshot src="/assets/…/01.webp" alt="…" width={752} height={555} />` |
| another page | a normal `[relative link](../developer-guide/mcp-servers/)` |

Two MDX rules bite: an autolink (`<https://…>`) parses as the start of a JSX tag,
so write it `[https://…](https://…)`; and an unescaped `|` inside inline code in
a table row splits the cell, so escape it `\|`.

### Navigation

`astro.config.mjs` holds the sidebar, and it is the only registration a page
needs. A new page is a file **and** a sidebar entry — there is no autogeneration,
so a page missing from the sidebar is reachable only by URL. `slug:` in an entry
is the file's path under `src/content/docs/` without the extension; `label:`
overrides the page's own title when the sidebar wants something shorter.

## Generated tutorial pages

A tutorial page (`src/content/docs/tutorials/<slug>.mdx`) is **generated** from
the `tutorials` pack in the Memory graph — its steps, the prose and the figures
each step shows. The generator lives in the rig repo, not here:

```bash
# rig = the internal infra checkout
python3 "$RIG/scripts/tutorials-export.py" --mdx <slug> --repo <product-checkout> \
  --out docs-astro/src/content/docs/tutorials/<slug>.mdx
python3 "$RIG/scripts/tutorials-export.py" --check --captures <product-checkout> \
  --pages <product-checkout>
```

`--mdx` renders the published page: the frontmatter title, `!!!` admonitions as
`<Aside>`, `===` tabs as `<Tabs>`, a figure as `<Screenshot>` sized from the
figure build's `manifest.json`, and a relative `*.md` link as the route it
publishes at. It is a plain function of the graph, so a change to a tutorial is a
`diff` of two files the graph owns — edit the graph, never the page. The
frontmatter carries `editUrl: false` for that reason: the "Edit page" link would
otherwise send a reader to a file no hand may write.

`--check --pages` is the drift gate: every committed page must be byte-identical
to what the graph renders, and a stale page, a hand edit, a missing page and a
page no tutorial generates are all findings. It needs the graph and the pack, so
it runs in a lane (with a product checkout at hand), not in this repo's CI.

The reasoning behind the split — what is graph data, what stays a capture script,
and why — is `docs/tutorials-graph.md` in the rig repo.

## Getting Started — the one place the site changes the old IA

The MkDocs site opened the User Guide with a single `getting-started.md` that
started at "create an organization", which assumes an instance already exists and
never says how you got one. The site replaces that page with three, hand-written
because the structure does not exist upstream:

| Page | Holds |
|---|---|
| `user-guide/getting-started.mdx` | The choice: self-hosted or Memory Cloud, a comparison table, and what both paths then share |
| `…/getting-started/self-hosted.mdx` | Four target cards that open the installer, what each target needs, the install per target, then first admin → project → blueprint → client |
| `…/getting-started/memory-cloud.mdx` | Sign in → project → blueprint → client, on the hosted instance |

The sidebar puts the group at the top of the sidebar, above the User Guide,
matching the order a reader actually needs — the guide is what you read before
you have an instance, not after. Both detail pages end at the same third of the
work — a project, a blueprint, a client — so that section is one component,
`src/components/ConnectOptions.astro`, parameterised by the instance's API and
app hostnames rather than written twice: the MCP share, the CLI commands and the
`curl` call cannot drift apart between the two pages. It is an Astro component,
so its prose is HTML (no backtick fences) and the snippets go through
`astro-expressive-code`'s `<Code>`, which is what fenced markdown compiles to —
same theme slots, same frame.

The self-hosted page deliberately does **not** screenshot the installer's target
chooser. A picture of four buttons makes the reader read them in an image and
then go hunting for the site; four `<Card>`s with a `<LinkButton>` each deep-link
straight into that target's page in the installer
(`deploy.memory.emergent-company.ai/setup/railway|docker|gcp|aws`), opening in a
new tab so the guide stays behind the wizard. Each card is an equal option — no
"recommended" badge and no primary button — because the right target is the one
the reader already runs. What each target needs is a table, and the install is a
paragraph per target: Railway keeps the three figures that show its wizard
(authorize, workspace + admin email, install complete) while Docker and the two
cloud bundles are described in prose, since what they hand back is a script we
have not run end to end.

The rest of the figures are the self-hosted install's, re-used from the
tutorial: the sign-in and first-password screens are the same whatever the
target. The blueprint install, the MCP Sharing screen and the API-token screen
still need captures; they belong in `shots/installer.plan.json` (which already
ends logged in as the admin it just created, so the flow continues with no second
login) rather than being taken by hand.

## Screenshots

Every figure the site serves lives under `public/assets/tutorials/<slug>/`. The
pipeline is capture → redact → build, and each step writes beside the next:

1. **Capture** — `scripts/shots.mjs` writes one PNG per `shot` action into
   `--out` (default `public/assets/tutorials/railway/`), at **4× device pixel
   ratio**, and a `.shots.json` beside them recording that ratio and each frame's
   real pixel size.

   Cropping happens **here, not afterwards**: a `shot` may carry `clip` (a
   selector, or a measured `{x, y, width, height}` in CSS pixels) and `pad`, so
   the figure is the subject the reader is looking at — the Zitadel card, the
   sign-in card — rather than the whole browser window, and a re-capture lands
   ready to publish.

2. **Redact** — `scripts/redact-tutorial-shots.mjs`. A scripted capture is not a
   clean capture: the installer's own screens name the Railway account the
   capture host is signed into (`Railway connected as <address>.`, the workspace
   picker, the install ID), so the same figures that a human once had to blur
   still need it afterwards. The mask boxes are in **native capture pixels** and
   each entry declares the width it was measured at, so a capture at another
   scale aborts instead of blanking a patch of empty panel; every capture must be
   named in `OPS` (mask) or `CLEAN` (verified to carry nothing), so a renamed or
   newly added figure cannot be published unclassified. The fill is the modal
   colour of a clear strip of the same surface — no invented text — and each mask
   is re-read from the written file and asserted uniform before the run counts.

   Uniformity alone cannot tell a mask that landed from one 200 px to the left:
   that box is uniform too, and it publishes the value it missed (#929). So each
   box is also sampled from the **source** before compositing and must contain
   ink more than 32 levels from the fill — a box over bare panel aborts with
   "this box masks nothing — did the capture scale or the layout change?". A
   `keep` rect per mask (the `Install ID` label, the `admin@example.com` value,
   the word `Railway`) is compared before and after and must be unchanged, so
   "the label survives" is tested rather than eyeballed. `.redaction-state.json`
   records the op table and output hash of the last run, so a second run stays
   byte-identical instead of mistaking its own fill for an empty mask (the
   capture directory is gitignored). `npm run shots:test` runs a self-test that
   shifts a box ±200 px on a synthetic capture and requires the ink and keep
   guards to reject it.

3. **Build** — `scripts/build-figures.mjs` caps each picture at **2400 px wide**
   (a 2× zoom ceiling over a 4× capture's on-screen width, so zooming never has
   to downsample first), writes the WebP beside the PNG, and records
   `width`/`height` (real pixels) with `cssWidth`/`cssHeight` (pixels ÷ the
   `.shots.json` ratio) in `manifest.json`. It works in place: the PNGs are the
   intermediate and are gitignored, the WebPs and the manifest are committed.
   A recording's `.webm`, `.vtt` and poster are not rasters — it leaves them
   alone.

Regenerating the set after a new app version is therefore: capture, redact,
build, and re-export any page whose figures changed:

```bash
# on the capture host
node scripts/shots.mjs scripts/shots/installer.plan.json \
  --profile .profile --out "captures/$(date +%Y-%m-%dT%H-%M)"

# where the docs are built: captures land in the served directory
cp captures/<run>/*.png captures/<run>/.shots.json \
   docs-astro/public/assets/tutorials/railway/
cd docs-astro && npm run shots:build && npm run build
```

`npm run shots:build` is two steps and the order matters — redaction happens on
the capture, before anything is resized:

```
node scripts/redact-tutorial-shots.mjs   # masks, in native pixels
node scripts/build-figures.mjs           # → WebP + manifest, in place
```

`.shots.json` is merged rather than replaced, so re-shooting two figures against
an existing deployment updates those entries and leaves the rest alone.

`src/components/Screenshot.astro` is a figure with click-to-zoom: a native
`<dialog>` created on first click (no framework, no hydration; Escape and
backdrop close work by themselves). Two rules keep the zoom honest:

- **never wider than the pixels that exist** — the cap is
  `min(naturalWidth, cssSize × 2)`, so a 440 css Zitadel card opens at 880 and a
  1600 css full frame at its own 1600, but neither is invented;
- **never wider than the window** — `96vw`, with `94vh` of height.

A figure narrower than the text column stays at its own size and sits centred: a
card stretched to 723 px is exactly the mush this avoids.

Product screenshots are **dark UI captures** and stay that way in both themes;
terminal output and JSON stay copyable text, never a picture.

### Capturing a flow, not just a page

Four of the tutorial's screens — Zitadel's login name, its password prompt, the
**2-Factor Setup** step and the forced password change — are states you can only
reach by walking the flow. The originals for them were captured in a Polish
browser, so Zitadel rendered "Witaj z powrotem!" into published docs: it picks the
login language from `Accept-Language` whenever the account carries no stored
preference, which makes the operator's OS locale part of the artifact.

`scripts/shots.mjs` replaces the human with a script, so the capture cannot
depend on whose machine produced it:

```bash
SHOT_USER=you@example.com SHOT_PASSWORD='…' \
  node scripts/shots.mjs scripts/shots/zitadel.plan.json
npm run shots:build && npm run build
```

A plan is one browser session and an ordered list of steps (`goto`, `type`,
`click`, `waitFor`, `expect`, `shot`), because a tutorial is one path through
the UI.

**The page is generated from the graph; the plan is a script it links to.** The
page — steps, prose and the figures each step shows — lives in the `tutorials`
pack of the Memory graph (rig repo: `docs/tutorials-graph.md`). The plan stays
here, hand-authored, because a selector cannot be run, diffed or debugged where
it is stored. The two cannot quietly disagree: the Tutorial names this plan in
`capture_plan`, and a check compares the figures on the page with the plan's
`shot` entries, in order. The retracted draft of this tutorial is what drift
looks like: a page describing v4's login beside pictures of v1's.

`--check --captures` also refuses a figure nothing captures, a shot nothing uses,
a reordered step (reported at the position they diverge), a capture below 4×, a
light-theme capture, a non-English browser, a figure with no alt text, or a page
with pictures and no `capture_plan`. A plan it cannot read at all is exit 2
(`cannot proceed`), not drift. `shots/installer.plan.json`, the end-to-end
62-step run that produces all thirteen figures, is that linked plan.

Credentials come from `vars`, which name **environment variables**, so no secret
is committed. `--only <shot-id>` replays the plan up to one picture.

Three guards make a bad capture fail instead of being written:

- **language** — the page's `<html lang>` must match the plan's `locale`;
- **theme** — the painted background must be dark when the plan says dark, so a
  shot cannot land in the gap before the login UI applies its stored theme
  (Zitadel reads `cp-theme`, not `prefers-color-scheme`, so the plan pins it
  with `themeStorage`);
- **expect** — required page text, so a redirect into a login wall is caught.

### Recording a walkthrough, not a set of figures

Some tutorials are easier to follow as a short video: the *Install a blueprint*
walkthrough is 28 seconds of a real import, with a checklist panel on the right
that fills in as each step lands. That recording is a **path plan** under
`scripts/paths/`, run by
[`mkucharz/ui-path-recorder`](https://github.com/mkucharz/ui-path-recorder) — a
separate skill, not vendored here. Clone it and install what it records through:

```bash
git clone https://github.com/mkucharz/ui-path-recorder /tmp/ui-path-recorder
cd /tmp/ui-path-recorder && npm ci && npx playwright-core install chromium ffmpeg
```

A path plan is the caption-carrying cousin of a shot plan: the same `goto`,
`click` and `waitFor` steps, plus a caption for each screen a viewer must
understand, the checklist rows the steps tick, an intro card and an end card.
`paths/install-a-blueprint.plan.json` is the reference — copy its shape for a new
recording: `1920×1080`, `colorScheme: "dark"`, `deviceScaleFactor: 2`, a pinned
`humanize.seed`, `video.theme: "memory"` and a docked 360 px checklist. It takes
**no `shot` entries**, so `--check` applies the 1× ratio rule instead of the 4×
figure rule — a recording encodes what Chromium painted, and a 1080p frame at 2×
is already sharper than the video carries.

Run these **from `docs-astro/`**: it is the only directory whose `.gitignore`
covers `captures/` and `.profile/`, and started at the repo root the profile — a
live session — lands on a path nothing ignores.

```bash
cd docs-astro
# once per host: a visible window opens, sign in, press Enter
node /tmp/ui-path-recorder/scripts/path-shots.mjs --login \
  --login-url "$MEMORY_URL/" --profile .profile/personal
# then record; --profile implies a headed browser, so run it where a display exists
node /tmp/ui-path-recorder/scripts/path-shots.mjs scripts/paths/install-a-blueprint.plan.json \
  --profile .profile/personal --video --video-fps 30 --review
```

The run lands in `captures/<slug>-<stamp>/`: `video/01-main.webm` (the master),
`video/01-main.vtt`, and `review.html`. Watch the video before publishing it — a
recording is the one artefact whose defects are invisible in a still.

Publishing is three files in one directory under
`public/assets/tutorials/<slug>/` — `walkthrough.webm`, `walkthrough.vtt`,
`poster.webp` — because a re-shoot replaces that directory whole and `--check`
refuses a caption or poster from somewhere else:

```bash
slug=install-a-blueprint
out=public/assets/tutorials/$slug
# 1440×810 VP9, no audio — the published install-a-blueprint is 715 KB for 27.7 s
ffmpeg -y -i captures/<run>/video/01-main.webm -vf scale=1440:810:flags=lanczos \
  -c:v libvpx-vp9 -b:v 0 -crf 34 -row-mt 1 -cpu-used 2 -r 30 -an $out/walkthrough.webm
cp captures/<run>/video/01-main.vtt $out/walkthrough.vtt
# a frame that carries the point, caption pill included
ffmpeg -y -ss <seconds> -i $out/walkthrough.webm -frames:v 1 \
  -vf scale=1280:720:flags=lanczos -c:v libwebp -quality 82 $out/poster.webp
```

The runner writes no poster — its review player uses the first frame — so that
last command is the poster. Keep the master out of the repo (it is the file for
YouTube): the 1440×810 copy is a deliberate size/quality trade, and the 1080p
master is several times the bytes for detail the page's 1280 px player does not
show at 1×.

The three files are committed where they play — Astro serves `public/` at the
host root, so the page's `<video>` names `/assets/...` and there is no copy step
to keep in step. The Tutorial names all three paths (`video`, `video_captions`,
`video_poster`) and the page emits one `<video>` above the written steps, which
stay: the page is what search indexes.

### Flows that need a human once: the Railway installer

`shots/installer.plan.json` walks the public installer at
`deploy.memory.emergent-company.ai` through a **real** Railway deployment — the
page claims its figures come from a real installation, so they have to. Railway
will not authorise a script it cannot see signed in, so the login happens once,
by hand, in the browser the capture uses:

```bash
node scripts/shots.mjs --login --profile .profile      # a window opens; sign in; press Enter
SHOT_NEW_PASSWORD='…' node scripts/shots.mjs scripts/shots/installer.plan.json \
  --profile .profile --out "captures/$(date +%Y-%m-%dT%H-%M)" --review
```

`SHOT_NEW_PASSWORD` is the password the plan sets when Zitadel forces the
first-admin change; it only has to satisfy Zitadel's checklist.

The profile is a capture-host file: the session stays where the human signed in
and is never copied off the machine, committed or pasted into a chat. On a host
without `sharp` (a Mac with Chrome) the runner skips the trim step and writes the
raw frames, which is why the bundle there needs only `playwright-core`.

The run takes around twenty minutes — it provisions a real deployment and waits
for Zitadel to bootstrap — so on a capture host you reach over ssh it goes under
`nohup` and is watched for the runner's own completion line rather than polled:

```bash
ssh <capture-host> 'cd ~/railway-capture && SHOT_NEW_PASSWORD=… \
  nohup node shots.mjs scripts/shots/installer.plan.json \
    --profile .profile --out "captures/$(date +%Y-%m-%dT%H-%M)" \
    --vars-out "$PWD/run.vars.json" > /tmp/capture.log 2>&1 < /dev/null &'
```

`--vars-out` writes the values the plan read or generated into
`run.vars.json` — it lifts `adminPassword` off `#admin-password`, because the
installer prints the temporary password exactly once and a resume plan has no
other way to know it. That file is a credential: it stays on the capture host
with the profile, and is never committed.

**This run creates a real Railway project** in the selected workspace, plus five
services and a bucket. Delete it afterwards unless the deployment is meant to
stay. Nothing is configured by hand: the admin address is the plan's literal
`admin@example.com`, and the generated password is lifted off `#admin-password`
with `setVar`, because the installer prints it exactly once.

The plan drives the portal's own markup, so it is a guard as well as a recipe:
`#deploy`, `#progress-step`, `#success-card`, `#open-memory` are the portal's
`cmd/deploy-portal/portal.templ` ids (rig repo), and the stage names it waits
for — *Creating Railway project*, *Waiting for Zitadel*, *Restarting Memory* —
are the strings `runner.go` writes. Rename one and the run fails instead of
publishing a stale figure.

The step kinds this flow needs, on top of `goto`/`type`/`click`/`waitFor`/
`expect`/`shot`:

- `clickIfPresent` — Railway's cookie banner is regional, so absence is not an
  error;
- `clickNewPage` — `Open Memory` opens a second tab and the plan continues there;
- `setVar` — read a value off the page into a `${var}`; the installer prints the
  temporary password exactly once;
- `waitHidden` — wait for something the *server rendered* to disappear. The
  projects page ships its bulk-delete toolbar in the HTML and hides it on boot,
  so a shot on first paint publishes a red "Delete N selected" control that no
  reader ever sees;
- `when` — guard a step on `url` or `text`, so a screen that offers itself on one
  install and not another skips instead of failing the run.

Two details are specific to Zitadel's v4 login and worth knowing before editing
any plan: its submit button only enables after **real key events**, so the plan
says `type` (character by character) rather than `fill`; and its theme and
language switchers are pinned to the viewport corner, so each `shot` clips to
the card (`clip`) rather than capturing and trimming the whole frame.

The Zitadel sequence on a **fresh install** is login name → temporary password →
**2-Factor Setup** (**Skip**, bottom left) → forced password change → "Your
password was changed successfully." → **Next** → the app. The confirmation does
not advance by itself, so the plan clicks it. The installer plan therefore starts
at `/oauth/railway/logout`, which puts the consent screen in every run instead of
only the first.

`shots/zitadel-railway.plan.json`, `app-landing.plan.json` and
`zitadel-finish.plan.json` re-shoot a subset against an **existing** install,
which is how figures 09–13 were captured without paying for a second deployment.
They pin that install's `baseUrl`, so they are a convenience for a run that is
still up, not a reproducible entry point — the reproducible one is
`installer.plan.json` against a fresh install. `shots/zitadel.plan.json` is the
different one: a throwaway dev account in the `passwordChangeRequired` state,
deleted afterwards — its `baseUrl` is a placeholder, so point it at the install
under test.

Figures never carry the operator's address: the admin email is a literal
`admin@example.com` in the plan, and the temporary password is masked by the
app's own password field. The Railway workspace name is the account's own label
and stays, because the reader is looking at a real workspace.

## Icons

The docs draw the **product UI's icon set**. The gateway renders
`lucide--<name>` Iconify classes (`app.css` → `@plugin "@iconify/tailwind4"`),
so the docs use the same `lucide` set through `astro-icon` +
`@iconify-json/lucide`: a concept is the same glyph in the app and on the page.

Icons are inlined as SVG at build time — no runtime JS, no icon font. Two entry
points:

- `<Card title="…" icon="lucide:rocket">` — `src/components/Card.astro`.
- `<Icon name="lucide:rocket" />` inline, for an icon in prose.

Starlight's own `Icon`/`Card` come with a fixed set that has no network, robot,
key, bell or package glyph, and its `Card` tints a rotating accent palette the
app doesn't have — hence the two local components (`Card`, `CardGrid`), which
keep Starlight's `.card` markup so `brand.css` styles both identically.
`@iconify-json/lucide` is validated at build time, so a name that does not exist
in the set fails the build rather than drawing nothing.

## What the site is

- **Interactive API reference**: `@scalar/astro` in `renderMode="client"` (the
  mode its docs prescribe for Starlight's client-side navigation) renders all
  420 endpoints from the published `swagger.json`, full width, with try-it.
- **Search**: Pagefind, indexed at build time (`dist/pagefind/`).
- **LLM reference files**: `/llms.md`, `/llms-go-sdk.md` and
  `/llms-python-sdk.md` are emitted by endpoints in `src/pages/` that read the
  repo-root `docs/llms*.md` at build time — one authored copy, no duplication —
  and `/llms.txt` is a generated discovery index (`llmsIndex()` in
  `src/lib/llms.ts`), which has no repo-root source. The old MkDocs site copied
  the three files into its output; the Astro port lost that, and the docs host
  answered 404 until these endpoints restored them.
- **Mobile**, both themes, no FOUC (theme-aware pre-paint colour guard mirroring
  `foucBackgroundGuard()` in `ui.templ`).

## Known gaps / follow-ups

1. **Scalar is not branded, and not theme-aware.** Its runtime theme wins over
   `--scalar-*` from our stylesheet (verified: pixel-identical renders with and
   without the overrides), so the embedded reference is Scalar's own dark
   palette. `configuration.darkMode` is fixed at build time, so the reference
   stays dark in the light docs theme too — which is defensible only because it
   reads as an embedded tool: in light it gets a hairline ring
   (`:root[data-theme='light'] .api-page .scalar-app`). Making it follow the page
   needs Scalar's `customCss`/theme hook, not a CSS tweak, and a light Scalar
   palette that does not exist yet in its shipped themes.
2. **The API reference reads the spec from gh-pages.** `api-reference.mdx` points
   Scalar at `https://emergent-company.github.io/emergent.memory/swagger.json`,
   because the OpenAPI spec is generated in CI and never committed; the docs
   workflow syncs it to the gh-pages root. Serving it same-origin (`/swagger.json`
   on the docs host, as the MkDocs site did) means generating the spec during the
   docs deploy, which is not built yet — the LLM files are the part of that set
   that could be restored without a build dependency.
3. **Sidebar is hand-written** in `astro.config.mjs`, not `autogenerate` — a new
   page needs a file *and* a sidebar entry, and nothing catches the omission.
4. **Fonts**: the app declares no webfont (system sans), so the docs do the
   same. If the product ever adopts one, `--sl-font` follows.
5. **The capture plan is a script, not graph data** — deliberately, and settled
   the other way round from the first draft. `installer.plan.json`, the run that
   produces all thirteen figures, is hand-authored; the graph links to it with
   `capture_plan` and `--check --captures` compares the page's figures against
   its `shot` entries, in order, so the two cannot drift silently. Storing the
   selectors as entities was tried and dropped: it made four of the runner's
   features (`when`, `clip`+`pad`, `setVar`, literal-vs-env values) into schema
   fields and left the selectors unreviewable. What the split cannot do is notice
   a *stale* picture — a capture that still matches the plan but no longer
   matches the app — which stays a `status: stale` decision and a re-run.

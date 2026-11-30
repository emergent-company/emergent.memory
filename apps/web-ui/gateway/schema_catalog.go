package main

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/labstack/echo/v4"
)

// CatalogGroup is one category group on the browse page.
type CatalogGroup struct {
	Key   string
	Types []CatalogSummary
}

// catalogPackName is the default project schema pack the catalog materializes
// into. It mirrors blueprints.CatalogPackOptions' default; a project may install
// the catalog under a custom --name, so badge decisions use catalogPackFor,
// which follows the pack the project actually owns its catalog types under.
const catalogPackName = "schemaorg-catalog"

// catalogInstallState is what the project already has under a catalog type's
// name: nothing (installable), a type the catalog pack provides, or a same-named
// type another pack provides, whose definition wins and which an install would
// merge into rather than replace.
type catalogInstallState struct {
	Installed   bool
	ProvidedBy  string
	ProvidedVer string
}

// Available reports whether the catalog type can be installed into the project.
func (s catalogInstallState) Available() bool { return !s.Installed && s.ProvidedBy == "" }

// ProvidedLabel names the providing pack with its version when known.
func (s catalogInstallState) ProvidedLabel() string {
	if s.ProvidedVer != "" {
		return s.ProvidedBy + " " + s.ProvidedVer
	}
	return s.ProvidedBy
}

// catalogTypeNames is the set of object-type names the built-in catalog
// declares. It identifies a project's catalog pack (see catalogPackFor), so it
// must be the whole manifest — a filtered browse page is not enough.
func catalogTypeNames(list *CatalogList) map[string]bool {
	names := map[string]bool{}
	if list == nil {
		return names
	}
	for _, t := range list.Types {
		if t.Name != "" {
			names[t.Name] = true
		}
	}
	return names
}

// catalogTypeNameSet fetches the unfiltered catalog so the manifest's whole
// name set is available on pages whose own listing is filtered or absent. A
// failed fetch yields an empty set, which makes catalogPackFor fall back to the
// default pack name rather than guess.
func (s *Server) catalogTypeNameSet(ctx context.Context) map[string]bool {
	list, err := s.memory.ListCatalog(ctx, "", "", "")
	if err != nil {
		captureError(err)
		return map[string]bool{}
	}
	return catalogTypeNames(list)
}

// catalogPackFor names the project pack the built-in catalog was installed
// under. Install uses the default name unless the installer passed a custom
// --name, so:
//
//   - a project that owns types under the default name installed the catalog
//     there — that pack is the catalog pack, whatever else is present;
//   - otherwise the catalog pack is the pack whose whole set of owned object
//     types are catalog types (InstallCatalog refuses to write into a pack
//     holding any other type), preferring the pack owning the most catalog
//     types so the largest catalog install wins;
//   - a project with no catalog types installed falls back to the default name.
//
// Nothing records the effective pack name (see #1149), so the compiled view is
// the only project-scoped signal the browser has; a pack that happens to own
// nothing but catalog-named types is the catalog pack as far as this heuristic
// can tell.
func catalogPackFor(compiled *CompiledSchemaTypes, catalogNames map[string]bool) string {
	if compiled == nil || len(catalogNames) == 0 {
		return catalogPackName
	}
	owned := make(map[string][]string)
	for _, t := range compiled.ObjectTypes {
		if t.Shadowed || t.Name == "" || t.SchemaName == "" {
			continue
		}
		owned[t.SchemaName] = append(owned[t.SchemaName], t.Name)
	}
	if len(owned[catalogPackName]) > 0 {
		return catalogPackName
	}
	best, bestCount := "", 0
	for pack, names := range owned {
		if !allCatalogTypes(names, catalogNames) {
			continue
		}
		better := len(names) > bestCount || (len(names) == bestCount && pack < best)
		if better {
			best, bestCount = pack, len(names)
		}
	}
	if best == "" {
		return catalogPackName
	}
	return best
}

// allCatalogTypes reports whether every named type is a catalog type and there
// is at least one. A pack with any non-catalog type is not a catalog pack.
func allCatalogTypes(names []string, catalogNames map[string]bool) bool {
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		if !catalogNames[n] {
			return false
		}
	}
	return len(seen) > 0
}

// catalogStates maps each compiled object type name to what provides it. The
// compiled view orders declarations by assignment and flags the losing
// same-name rows Shadowed, so only unshadowed rows are considered: the winner is
// the definition the project actually resolves. A row with no schema name has no
// providing pack — it is skipped like the server skips it, so it stays unowned
// rather than being recorded as installable-catalog state.
func catalogStates(compiled *CompiledSchemaTypes, catalogNames map[string]bool) map[string]catalogInstallState {
	states := map[string]catalogInstallState{}
	if compiled == nil {
		return states
	}
	packName := catalogPackFor(compiled, catalogNames)
	for _, t := range compiled.ObjectTypes {
		if t.Shadowed || t.Name == "" || t.SchemaName == "" {
			continue
		}
		if t.SchemaName == packName {
			states[t.Name] = catalogInstallState{Installed: true, ProvidedBy: t.SchemaName, ProvidedVer: t.SchemaVersion}
			continue
		}
		states[t.Name] = catalogInstallState{ProvidedBy: t.SchemaName, ProvidedVer: t.SchemaVersion}
	}
	return states
}

// catalogInstallReport is what an install reports on the page the PRG redirect
// lands on, mirroring the response's three name lists and keeping them
// separate:
//
//   - Types — the catalog pack's types after an additive install: the requested
//     set unioned with what the pack already held, minus every name the
//     registry refused and minus the ancestors below.
//   - Projected — the ancestors the install materialised so a requested type's
//     declared parent resolves: names the reader did not ask for.
//   - Refused — names the registry refused to write, so they have no row from
//     this install: a declaration the project retired, or a name another pack
//     already provides (the same meaning the CLI prints, see
//     apps/cli/internal/cmd/blueprints.go).
//
// The gateway keeps no server-side state between the POST and the GET, so the
// report travels as flagged query params — the mechanism ?installed=1 and
// ?err= already use (ui-rule-prg-contract). A GET without the flag renders
// nothing, and the flag makes the report URL state: reloading the exact URL the
// redirect landed on re-shows it, the same bound ?installed=1 has always had.
// A strictly one-shot report would need a server-side stash or a flash cookie,
// which the gateway has no mechanism for.
type catalogInstallReport struct {
	Types     []string
	Projected []string
	Refused   []string
}

// SchemaCatalogView is the catalog browse page model.
type SchemaCatalogView struct {
	Catalog  *CatalogList
	Query    string
	Category string
	States   map[string]catalogInstallState
	Groups   []CatalogGroup
	FlashMsg string
	FlashErr error
	Report   *catalogInstallReport
}

// SchemaCatalogTypeView is the catalog type detail page model.
type SchemaCatalogTypeView struct {
	Detail   *CatalogTypeDetail
	State    catalogInstallState
	FlashMsg string
	FlashErr error
	Report   *catalogInstallReport
}

// uiSchemaCatalog renders the catalog browser: category facets, a lexical
// filter, and one card per type with an install action for types the project
// does not have yet.
func (s *Server) uiSchemaCatalog(c echo.Context) error {
	ctx := c.Request().Context()
	q := strings.TrimSpace(c.QueryParam("q"))
	category := strings.TrimSpace(c.QueryParam("category"))

	list, err := s.memory.ListCatalog(ctx, q, category, "")
	if err != nil {
		return s.page(c, pageTitle("Catalog"), SchemaCatalogPage(nil, userFacingError(err)))
	}
	// The catalog pack is identified from the manifest's whole name set, which a
	// filtered page does not carry, so ask for the unfiltered list when needed.
	catalogNames := catalogTypeNames(list)
	if q != "" || category != "" {
		catalogNames = s.catalogTypeNameSet(ctx)
	}
	compiled, cerr := s.memory.GetCompiledTypes(ctx)
	if cerr != nil {
		compiled = nil
	}
	view := &SchemaCatalogView{
		Catalog:  list,
		Query:    q,
		Category: category,
		States:   catalogStates(compiled, catalogNames),
		Groups:   groupCatalogTypes(list),
	}
	view.Report = catalogInstallReportFromQuery(c)
	if c.QueryParam("installed") != "" {
		view.FlashMsg = "Catalog types installed."
	}
	view.FlashErr = flashError(c)
	return s.page(c, pageTitle("Catalog"), SchemaCatalogPage(view, nil))
}

// uiSchemaCatalogType renders one catalog type: hierarchy, properties, related
// relationships, and an install action.
func (s *Server) uiSchemaCatalogType(c echo.Context) error {
	ctx := c.Request().Context()
	name := pathUnescape(c.Param("name"))
	detail, err := s.memory.GetCatalogType(ctx, name)
	if err != nil {
		return s.page(c, pageTitle("Catalog type"), SchemaCatalogTypePage(nil, userFacingError(err)))
	}
	compiled, cerr := s.memory.GetCompiledTypes(ctx)
	if cerr != nil {
		compiled = nil
	}
	catalogNames := s.catalogTypeNameSet(ctx)
	view := &SchemaCatalogTypeView{
		Detail: detail,
		State:  catalogStates(compiled, catalogNames)[detail.Type.Name],
	}
	view.Report = catalogInstallReportFromQuery(c)
	if c.QueryParam("installed") != "" {
		view.FlashMsg = "Type installed."
	}
	view.FlashErr = flashError(c)
	return s.page(c, pageTitle(catalogTypeTitle(detail)), SchemaCatalogTypePage(view, nil))
}

// uiSchemaCatalogInstall installs the selected catalog type(s) and redirects to
// the type page (single) or the list (multiple). A selection whose name another
// pack already provides, or whose declaration the project retired, is refused by
// the registry; the redirect carries that name under the report's refused list
// rather than substituting a message for it, so the page says which name the
// install did not write.
//
// The redirect carries the install's own report — the types the pack holds, the
// ancestors the install materialised and the names it refused — so the page it
// lands on can show a derived ancestor separately from a requested type (4.11).
// Both branches carry it; the browser UI posts one type per form, but the
// handler has always accepted a multi-name POST and the list page renders the
// same report for it.
func (s *Server) uiSchemaCatalogInstall(c echo.Context) error {
	ctx := c.Request().Context()
	types := catalogFormTypes(c)
	if len(types) == 0 {
		return redirectWithError(c, "/schema/catalog", fmt.Errorf("select at least one type"))
	}
	res, err := s.memory.InstallCatalog(ctx, types, false, nil)
	if err != nil {
		return redirectWithError(c, "/schema/catalog", err)
	}
	target := "/schema/catalog"
	if len(types) == 1 {
		target = catalogTypeHref(types[0])
	}
	vals := catalogInstallReportQuery(res)
	vals.Set("installed", "1")
	// redirectAfterMutation, not a bare c.Redirect: the catalog page is
	// htmx-boosted, and the helper answers an htmx request with HX-Redirect so
	// the boosted swap navigates instead of swapping the target page's markup
	// into the page. It also keeps rewriteScopedRedirects' project-base rewrite
	// working (it walks Location and HX-Redirect alike). redirectWithError above
	// takes the same path.
	redirectAfterMutation(c, target+"?"+vals.Encode())
	return nil
}

// catalogInstallReportQuery encodes a result for the PRG redirect. Names are
// repeated `types`/`projected`/`refused` query params: an object-type name is
// identifier-shaped, so repeated params carry the lists without a delimiter to
// escape or a value to mis-split.
//
// The encoding is bounded by URL length, and the bound is measured rather than
// guessed: the shipped catalogue at this head declares 272 unique types across
// apps/server/domain/catalog/data/*.yaml (20 data files, `objectTypeSchemas`,
// counted by type name), and one `types=` param per name — names
// URL-escaped — encodes to 5030 bytes (4.9 KB). So a report naming the entire
// catalogue fits inside Go's default 1 MB header limit, but it is not a
// number to scale past: a proxy that enforces the common 8 KB request-line
// limit would refuse one around 440 types. The UI posts one type per form, so a
// real report is a fraction of that; the ceiling matters for a mature project's
// additive Types list. The report is URL state, not a one-shot stash — see
// catalogInstallReport.
func catalogInstallReportQuery(res *CatalogInstallResult) url.Values {
	vals := url.Values{}
	if res == nil {
		return vals
	}
	for _, name := range res.Types {
		if name != "" {
			vals.Add("types", name)
		}
	}
	for _, name := range res.ProjectedTypes {
		if name != "" {
			vals.Add("projected", name)
		}
	}
	for _, name := range res.Refused {
		if name != "" {
			vals.Add("refused", name)
		}
	}
	return vals
}

// catalogInstallReportFromQuery decodes the report a flagged PRG GET carries.
// It returns nil when the request is not a flagged GET or carries none of the
// three lists, so a plain visit and an old ?installed=1 bookmark render no
// panel.
func catalogInstallReportFromQuery(c echo.Context) *catalogInstallReport {
	if c.QueryParam("installed") == "" {
		return nil
	}
	types := dedupeCatalogNames(c.QueryParams()["types"])
	projected := dedupeCatalogNames(c.QueryParams()["projected"])
	refused := dedupeCatalogNames(c.QueryParams()["refused"])
	if len(types) == 0 && len(projected) == 0 && len(refused) == 0 {
		return nil
	}
	return &catalogInstallReport{Types: types, Projected: projected, Refused: refused}
}

// dedupeCatalogNames trims, drops empties and de-duplicates in first-seen order.
func dedupeCatalogNames(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// catalogFormTypes reads the posted type names. It goes through FormParams,
// which parses the request body: reading c.Request().Form directly left the map
// nil on this route — no middleware parses forms — so a real install POST always
// redirected as if nothing had been selected.
func catalogFormTypes(c echo.Context) []string {
	params, err := c.FormParams()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, v := range params["type"] {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// groupCatalogTypes groups types by category, honoring the facet order the
// server returned (alphabetical), with the uncategorised bucket last.
func groupCatalogTypes(list *CatalogList) []CatalogGroup {
	if list == nil {
		return nil
	}
	byCat := map[string][]CatalogSummary{}
	for _, t := range list.Types {
		key := t.Category
		if key == "" {
			key = "other"
		}
		byCat[key] = append(byCat[key], t)
	}
	var keys []string
	for _, c := range list.Categories {
		if _, ok := byCat[c.Key]; ok {
			keys = append(keys, c.Key)
		}
	}
	if _, ok := byCat["other"]; ok {
		keys = append(keys, "other")
	}
	groups := make([]CatalogGroup, 0, len(keys))
	for _, k := range keys {
		groups = append(groups, CatalogGroup{Key: k, Types: byCat[k]})
	}
	return groups
}

func catalogTypeTitle(d *CatalogTypeDetail) string {
	if d == nil {
		return "Catalog type"
	}
	if d.Type.Label != "" {
		return d.Type.Label
	}
	return d.Type.Name
}

// sortedCatalogPropertyKeys returns property keys in stable order for a table.
func sortedCatalogPropertyKeys(props map[string]CatalogProperty) []string {
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// filterQuery keeps q on category links.
func catalogCategoryHref(category, q string) string {
	vals := url.Values{}
	if category != "" {
		vals.Set("category", category)
	}
	if q != "" {
		vals.Set("q", q)
	}
	if len(vals) == 0 {
		return "/schema/catalog"
	}
	return "/schema/catalog?" + vals.Encode()
}

// catalogTypeHref is the detail page link for one catalog type.
func catalogTypeHref(name string) string {
	return "/schema/catalog/" + url.PathEscape(name)
}

// objectTypeHref is the compiled-type page for a name the project already has,
// where the live definition (its pack, properties and history) is shown.
func objectTypeHref(name string) string {
	return "/schema/object-types/" + url.PathEscape(name)
}

func catalogSummaryLabel(t CatalogSummary) string {
	if t.Label != "" {
		return t.Label
	}
	return t.Name
}

func catalogTypeLabel(t CatalogType) string {
	if t.Label != "" {
		return t.Label
	}
	return t.Name
}

func catalogPropertyDescription(p CatalogProperty) string {
	if p.Description != "" {
		return p.Description
	}
	if p.Title != "" {
		return p.Title
	}
	return p.Type
}

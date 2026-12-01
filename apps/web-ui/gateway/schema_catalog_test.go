package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestRenderSchemaCatalogPage(t *testing.T) {
	list := &CatalogList{
		Version: "1.0.0",
		Total:   3,
		Categories: []CatalogCategoryCount{
			{Key: "media", Count: 1},
			{Key: "identity", Count: 2},
		},
		Types: []CatalogSummary{
			{Name: "Movie", Label: "Movie", Description: "A film.", Category: "media", Parent: "CreativeWork", Labels: []string{"film"}, UI: &CatalogUI{Icon: "tabler--movie", Color: "#DB2777"}},
			{Name: "Person", Label: "Person", Category: "identity", UI: &CatalogUI{Icon: "tabler--user"}},
			{Name: "Organization", Label: "Organization", Category: "identity", UI: &CatalogUI{Icon: "tabler--building"}},
		},
	}
	view := &SchemaCatalogView{
		Catalog: list,
		States: map[string]catalogInstallState{
			"Person":       {Installed: true, ProvidedBy: "schemaorg-catalog", ProvidedVer: "1.0.0"},
			"Organization": {ProvidedBy: "personal-memory", ProvidedVer: "4.1.0"},
		},
		Groups: groupCatalogTypes(list),
	}
	html := renderHTML(t, SchemaCatalogPage(view, nil))
	for _, want := range []string{
		`data-testid="catalog-search-form"`,
		`data-testid="catalog-category-filter"`,
		`category=media`,
		`data-catalog-type="Movie"`,
		`href="/schema/catalog/Movie"`,
		`action="/schema/catalog/install"`,
		`name="type" value="Movie"`,
		"Installed",
		"Provided by personal-memory 4.1.0",
		`href="/schema/object-types/Organization"`,
		"tabler--movie",
		"film",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("catalog page missing %q", want)
		}
	}
	// Installed and provided-by names are not installable in this project: the
	// first is already ours, the second belongs to another pack's definition.
	for _, name := range []string{"Person", "Organization"} {
		if strings.Contains(html, `name="type" value="`+name+`"`) {
			t.Errorf("%s must not render an install form", name)
		}
	}
}

func TestCatalogStatesUseProvenanceNotNameAlone(t *testing.T) {
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		// A same-named type from another pack: not installed, provided by it.
		{Name: "Person", SchemaName: "personal-memory", SchemaVersion: "4.1.0"},
		// Ours.
		{Name: "Movie", SchemaName: "schemaorg-catalog", SchemaVersion: "1.0.0"},
		// The loser of a cross-pack collision must not decide the owner.
		{Name: "Organization", SchemaName: "personal-memory", SchemaVersion: "4.1.0"},
		{Name: "Organization", SchemaName: "schemaorg-catalog", SchemaVersion: "1.0.0", Shadowed: true},
	}}
	names := map[string]bool{"Person": true, "Movie": true, "Organization": true, "Offer": true}
	states := catalogStates(compiled, names)

	if got := states["Person"]; got.Installed || got.ProvidedBy != "personal-memory" || got.Available() {
		t.Errorf("Person = %+v, want provided by personal-memory", got)
	}
	if got := states["Movie"]; !got.Installed || got.ProvidedLabel() != "schemaorg-catalog 1.0.0" || got.Available() {
		t.Errorf("Movie = %+v, want installed from the catalog pack", got)
	}
	if got := states["Organization"]; got.Installed || got.ProvidedBy != "personal-memory" {
		t.Errorf("Organization = %+v, want provided by the unshadowed declaration", got)
	}
	if got := states["Offer"]; !got.Available() {
		t.Errorf("Offer = %+v, want available", got)
	}
	if got := catalogStates(nil, names); len(got) != 0 {
		t.Errorf("catalogStates(nil) = %v, want empty", got)
	}
}

// TestCatalogStatesSkipsUnownedRows pins the empty-schema-name case: the
// compiled view can carry a same-named row with no providing pack, and the
// server treats such a name as unowned. Recording a state for it would claim a
// provenance (and an install) the server will not honour.
func TestCatalogStatesSkipsUnownedRows(t *testing.T) {
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Offer", SchemaName: ""},
		{Name: "Movie", SchemaName: "schemaorg-catalog", SchemaVersion: "1.0.0"},
	}}
	states := catalogStates(compiled, map[string]bool{"Offer": true, "Movie": true})
	if got, ok := states["Offer"]; ok {
		t.Errorf("Offer = %+v, want no state for an unowned row", got)
	}
	if got := states["Movie"]; !got.Installed {
		t.Errorf("Movie = %+v, want installed from the catalog pack", got)
	}
}

// TestCatalogPackForFollowsCustomName pins issue #1149 item 3: a project that
// installed the catalog with a custom --name owns its catalog types under that
// pack, so the badge must read the pack the project actually uses rather than
// the hardcoded default. A pack owning any non-catalog type is not the catalog
// pack; a shadowed row does not vote.
func TestCatalogPackForFollowsCustomName(t *testing.T) {
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Movie", SchemaName: "my-catalog", SchemaVersion: "1.0.0"},
		{Name: "Person", SchemaName: "my-catalog", SchemaVersion: "1.0.0"},
		{Name: "Person", SchemaName: "personal-memory", SchemaVersion: "4.1.0", Shadowed: true},
		{Name: "note", SchemaName: "agent-notes", SchemaVersion: "2.0.0"},
	}}
	names := map[string]bool{"Movie": true, "Person": true, "Organization": true}

	if got := catalogPackFor(compiled, names); got != "my-catalog" {
		t.Fatalf("catalogPackFor = %q, want my-catalog", got)
	}
	states := catalogStates(compiled, names)
	if got := states["Movie"]; !got.Installed || got.ProvidedLabel() != "my-catalog 1.0.0" {
		t.Errorf("Movie = %+v, want installed from my-catalog", got)
	}
	if got := states["Person"]; !got.Installed || got.ProvidedBy != "my-catalog" {
		t.Errorf("Person = %+v, want installed from my-catalog", got)
	}
}

// TestCatalogPackForDefaultAndFallbacks pins the pack-name derivation edges: a
// project that owns types under the default name is read as the default catalog
// pack even when another pack owns more catalog types, a pack holding any
// non-catalog type is not a catalog pack, and no candidate leaves the default.
func TestCatalogPackForDefaultAndFallbacks(t *testing.T) {
	names := map[string]bool{"Movie": true, "Person": true}
	twoPacks := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Movie", SchemaName: "schemaorg-catalog"},
		{Name: "Person", SchemaName: "my-catalog"},
	}}
	if got := catalogPackFor(twoPacks, names); got != "schemaorg-catalog" {
		t.Errorf("catalogPackFor with the default pack present = %q, want the default", got)
	}

	nonCatalogPack := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Movie", SchemaName: "my-catalog"},
		{Name: "note", SchemaName: "my-catalog"},
	}}
	if got := catalogPackFor(nonCatalogPack, names); got != catalogPackName {
		t.Errorf("catalogPackFor with a non-catalog pack = %q, want the default", got)
	}

	if got := catalogPackFor(nil, names); got != catalogPackName {
		t.Errorf("catalogPackFor(nil) = %q, want the default", got)
	}
	if got := catalogPackFor(twoPacks, nil); got != catalogPackName {
		t.Errorf("catalogPackFor without catalog names = %q, want the default", got)
	}
}

func TestRenderSchemaCatalogPageEmpty(t *testing.T) {
	html := renderHTML(t, SchemaCatalogPage(&SchemaCatalogView{Catalog: &CatalogList{}}, nil))
	if !strings.Contains(html, "No catalog types match") {
		t.Error("empty catalog state missing")
	}
}

func TestRenderSchemaCatalogTypePage(t *testing.T) {
	detail := &CatalogTypeDetail{
		Type: CatalogType{
			Name:        "Movie",
			Label:       "Movie",
			Description: "A feature film.",
			Category:    "media",
			Parent:      "CreativeWork",
			Labels:      []string{"film"},
			UI:          &CatalogUI{Icon: "tabler--movie", Color: "#DB2777"},
			Properties: map[string]CatalogProperty{
				"duration": {Type: "integer", Description: "Runtime in minutes."},
			},
		},
		Ancestors: []string{"CreativeWork", "Thing"},
		Children:  []string{"Documentary"},
		RelatedRelationships: []CatalogRelationship{
			{Name: "directed_by", SourceType: "Movie", TargetType: "Person", Description: "Directed by a person."},
		},
	}
	html := renderHTML(t, SchemaCatalogTypePage(&SchemaCatalogTypeView{Detail: detail}, nil))
	for _, want := range []string{
		`data-testid="catalog-type-detail"`,
		"Movie",
		"CreativeWork",
		"Documentary",
		"duration",
		"directed_by",
		"Movie → Person",
		`action="/schema/catalog/install"`,
		"Install into project",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("catalog type page missing %q", want)
		}
	}
}

// TestRenderCatalogPropertiesRowsShareColumnTracks pins issue #1679: a reader
// reported the properties table's columns drifting, with one row's columns at a
// different x than another's. The rows were independent flex lines, so a long
// property name widened only its own row's label. The column tracks now live
// once on the list and every row subgrids them, which is what this test locks:
// a row cannot carry a track definition of its own.
func TestRenderCatalogPropertiesRowsShareColumnTracks(t *testing.T) {
	detail := &CatalogTypeDetail{
		Type: CatalogType{
			Name:  "JewelryStore",
			Label: "Jewelry Store",
			Properties: map[string]CatalogProperty{
				"url":             {Type: "string", Description: "Store website."},
				"aggregateRating": {Type: "object", Description: "The overall rating."},
				"priceRange":      {Type: "string", Description: "A price range."},
			},
		},
	}
	html := renderHTML(t, SchemaCatalogTypePage(&SchemaCatalogTypeView{Detail: detail}, nil))

	idx := strings.Index(html, `data-testid="catalog-properties"`)
	if idx < 0 {
		t.Fatal("properties list missing")
	}
	// The list element (the tag the testid sits on) carries the only column
	// template, so all rows share identical tracks.
	open := strings.LastIndex(html[:idx], "<div class=\"")
	if open < 0 {
		t.Fatal("properties list has no opening tag")
	}
	listTag := html[open:idx]
	tracks := `grid-cols-[minmax(10rem,14rem)_auto_minmax(0,1fr)]`
	if !strings.Contains(listTag, tracks) {
		t.Errorf("properties list tag %q missing shared column tracks %q", listTag, tracks)
	}
	if got := strings.Count(html, tracks); got != 1 {
		t.Errorf("column template appears %d times, want exactly 1 (on the list)", got)
	}

	rows := strings.Count(html, `class="col-span-3 grid grid-cols-subgrid `)
	if want := len(detail.Type.Properties); rows != want {
		t.Errorf("subgrid rows = %d, want %d (one per property)", rows, want)
	}
	// The per-row min-width label is what let one row's label column outgrow
	// another's; the shared track replaces it.
	if strings.Contains(html, "min-w-40") {
		t.Error("per-row min-width label survived: rows can still size a column on their own")
	}
}

// TestRenderSchemaCatalogTypePageProvidedBy pins the detail page for a name the
// project already has from another pack: it names that pack and its live
// definition instead of offering an install, because installing would merge the
// catalog's properties into a type the project does not resolve from the
// catalog. Both the header badge and the panel carry the pack's version.
func TestRenderSchemaCatalogTypePageProvidedBy(t *testing.T) {
	detail := &CatalogTypeDetail{Type: CatalogType{Name: "Organization", Label: "Organization", Description: "An organization."}}
	state := catalogInstallState{ProvidedBy: "personal-memory", ProvidedVer: "4.1.0"}
	html := renderHTML(t, SchemaCatalogTypePage(&SchemaCatalogTypeView{Detail: detail, State: state}, nil))
	for _, want := range []string{
		`data-testid="catalog-provided-by"`,
		"Provided by personal-memory 4.1.0",
		"View the project type",
		`href="/schema/object-types/Organization"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("provided-by detail page missing %q", want)
		}
	}
	if strings.Contains(html, `action="/schema/catalog/install"`) {
		t.Error("a type another pack provides must not render an install form")
	}
}

// TestUISchemaCatalogFollowsCustomPackName drives the browse route end to end
// with a catalog installed under a custom pack name: its types read Installed
// instead of being offered for install as if unowned.
func TestUISchemaCatalogFollowsCustomPackName(t *testing.T) {
	f := &fakeMemory{
		catalogList: &CatalogList{
			Version: "1.0.0",
			Total:   2,
			Categories: []CatalogCategoryCount{
				{Key: "media", Count: 1},
				{Key: "identity", Count: 1},
			},
			Types: []CatalogSummary{
				{Name: "Movie", Label: "Movie", Category: "media"},
				{Name: "Person", Label: "Person", Category: "identity"},
			},
		},
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Movie", SchemaName: "my-catalog", SchemaVersion: "1.0.0"},
			{Name: "Person", SchemaName: "personal-memory", SchemaVersion: "4.1.0"},
		}},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/schema/catalog", s.uiSchemaCatalog)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/schema/catalog", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"Installed", "Provided by personal-memory 4.1.0"} {
		if !strings.Contains(body, want) {
			t.Errorf("catalog page missing %q", want)
		}
	}
	if strings.Contains(body, `name="type" value="Movie"`) {
		t.Error("a catalog type owned under a custom pack name must not render an install form")
	}
}

// TestUISchemaCatalogTypeFollowsCustomPackName is the detail-page counterpart:
// the type it shows is read from the same custom-named catalog pack.
func TestUISchemaCatalogTypeFollowsCustomPackName(t *testing.T) {
	f := &fakeMemory{
		catalogList: &CatalogList{Types: []CatalogSummary{
			{Name: "Movie", Label: "Movie"},
			{Name: "Person", Label: "Person"},
		}},
		catalogDetail: &CatalogTypeDetail{Type: CatalogType{Name: "Movie", Label: "Movie"}},
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Movie", SchemaName: "my-catalog", SchemaVersion: "1.0.0"},
		}},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/schema/catalog/:name", s.uiSchemaCatalogType)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/schema/catalog/Movie", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Installed") {
		t.Error("catalog detail page missing the Installed badge for a custom-named catalog pack")
	}
	if strings.Contains(body, "Install into project") {
		t.Error("an installed catalog type must not render an install form")
	}
}

func TestGroupCatalogTypesOrder(t *testing.T) {
	list := &CatalogList{
		Categories: []CatalogCategoryCount{{Key: "media", Count: 1}, {Key: "identity", Count: 1}},
		Types: []CatalogSummary{
			{Name: "Movie", Category: "media"},
			{Name: "Person", Category: "identity"},
			{Name: "Mystery"},
		},
	}
	groups := groupCatalogTypes(list)
	if len(groups) != 3 {
		t.Fatalf("groups = %d, want 3", len(groups))
	}
	if groups[0].Key != "media" || groups[1].Key != "identity" || groups[2].Key != "other" {
		t.Fatalf("group order = %v", []string{groups[0].Key, groups[1].Key, groups[2].Key})
	}
}

func TestCatalogLinks(t *testing.T) {
	if got := catalogTypeHref("Movie"); got != "/schema/catalog/Movie" {
		t.Errorf("catalogTypeHref = %q", got)
	}
	if got := catalogCategoryHref("media", "film"); !strings.Contains(got, "category=media") || !strings.Contains(got, "q=film") {
		t.Errorf("catalogCategoryHref = %q", got)
	}
}

// TestRenderSchemaCatalogPageBeyondTheOldPageCap pins that the browse page
// renders every type it was given. #1553 truncated the catalogue upstream at a
// page-sized default, so this exercises a vocabulary past that cap and fails if
// a limit reappears in the grouping or rendering path.
func TestRenderSchemaCatalogPageBeyondTheOldPageCap(t *testing.T) {
	const n = 205
	list := &CatalogList{
		Version:    "1.0.0",
		Total:      n,
		Limit:      n,
		Categories: []CatalogCategoryCount{{Key: "test", Count: n}},
	}
	for i := 0; i < n; i++ {
		list.Types = append(list.Types, CatalogSummary{
			Name:     fmt.Sprintf("Type%03d", i),
			Label:    fmt.Sprintf("Type %03d", i),
			Category: "test",
		})
	}
	html := renderHTML(t, SchemaCatalogPage(&SchemaCatalogView{
		Catalog: list,
		States:  map[string]catalogInstallState{},
		Groups:  groupCatalogTypes(list),
	}, nil))

	if got := strings.Count(html, `data-catalog-type=`); got != n {
		t.Fatalf("rendered %d catalog cards, want all %d", got, n)
	}
	if !strings.Contains(html, `data-catalog-type="Type204"`) {
		t.Fatal("the last type in the catalogue is missing from the browse page")
	}
}

// catalogTestServer wires the two install surfaces this task renders: the POST
// the catalog forms send and the GET pages the redirect lands on.
func catalogTestServer(f *fakeMemory) *echo.Echo {
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/schema/catalog/install", s.uiSchemaCatalogInstall)
	e.GET("/schema/catalog", s.uiSchemaCatalog)
	e.GET("/schema/catalog/:name", s.uiSchemaCatalogType)
	return e
}

// catalogPost drives the install POST the catalog forms send and returns the
// PRG redirect's Location.
func catalogPost(t *testing.T, e *echo.Echo, names ...string) string {
	t.Helper()
	form := url.Values{}
	for _, name := range names {
		form.Add("type", name)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/schema/catalog/install", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("install status = %d, body = %s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if loc == "" {
		t.Fatal("install redirect has no Location")
	}
	return loc
}

// catalogGet renders the page a redirect landed on.
func catalogGet(t *testing.T, e *echo.Echo, target string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d, body = %s", target, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// catalogReportSections splits a rendered page at the report's list markers, so
// a test can prove each list is reported in its own block and nothing leaks into
// the types list. refused is empty when the page renders no refused section,
// which is the normal case.
func catalogReportSections(t *testing.T, body string) (typesSection, projectedSection, refusedSection string) {
	t.Helper()
	reportIdx := strings.Index(body, `data-testid="catalog-install-report"`)
	typesIdx := strings.Index(body, `data-testid="catalog-install-types"`)
	projIdx := strings.Index(body, `data-testid="catalog-install-projected"`)
	refusedIdx := strings.Index(body, `data-testid="catalog-install-refused"`)
	if reportIdx < 0 || typesIdx < reportIdx || projIdx < typesIdx {
		t.Fatalf("report sections out of order or missing: report=%d types=%d projected=%d", reportIdx, typesIdx, projIdx)
	}
	projectedSection = body[projIdx:]
	if refusedIdx >= 0 {
		if refusedIdx < projIdx {
			t.Fatalf("refused section at %d precedes the projected section at %d", refusedIdx, projIdx)
		}
		projectedSection = body[projIdx:refusedIdx]
		refusedSection = body[refusedIdx:]
	}
	return body[typesIdx:projIdx], projectedSection, refusedSection
}

// TestUISchemaCatalogInstallReportsProjectedAncestor is the single-type half of
// 4.11: installing Movie on a project with no catalogue pack renders the
// ancestor the install materialised (CreativeWork, from the result's
// projectedTypes) in its own list, not inside the types list, and the redirect
// carries it so it survives the PRG. It fails while the handler discards the
// install result.
func TestUISchemaCatalogInstallReportsProjectedAncestor(t *testing.T) {
	f := &fakeMemory{
		catalogDetail:  &CatalogTypeDetail{Type: CatalogType{Name: "Movie", Label: "Movie"}},
		catalogInstall: &CatalogInstallResult{Types: []string{"Movie"}, ProjectedTypes: []string{"CreativeWork"}},
	}
	e := catalogTestServer(f)

	loc := catalogPost(t, e, "Movie")
	if !strings.HasPrefix(loc, "/schema/catalog/Movie?") {
		t.Fatalf("location = %q, want the type page", loc)
	}
	if !strings.Contains(loc, "projected=CreativeWork") {
		t.Errorf("location = %q, want the projected ancestor carried across the redirect", loc)
	}

	typesSection, projectedSection, refusedSection := catalogReportSections(t, catalogGet(t, e, loc))
	if refusedSection != "" {
		t.Error("a clean install must render no refused section")
	}
	if !strings.Contains(typesSection, "Movie") {
		t.Error("types list missing the requested type")
	}
	if strings.Contains(typesSection, "CreativeWork") {
		t.Error("a projected ancestor must not be merged into the types list")
	}
	if !strings.Contains(projectedSection, "CreativeWork") {
		t.Error("projected list missing the derived ancestor")
	}
}

// TestUISchemaCatalogInstallReportsRequestedAndProjectedSeparately is the
// multi-type half: a POST naming one leaf type and one type the project already
// holds lands on the list page, which reports the derived ancestor separately
// from the requested types. Organization is neither posted nor a catalog card,
// so it can only reach the page through res.Types — proving the report renders
// the result rather than the names the request carried.
func TestUISchemaCatalogInstallReportsRequestedAndProjectedSeparately(t *testing.T) {
	f := &fakeMemory{
		catalogList: &CatalogList{
			Total:      2,
			Categories: []CatalogCategoryCount{{Key: "media", Count: 1}, {Key: "identity", Count: 1}},
			Types: []CatalogSummary{
				{Name: "Movie", Label: "Movie", Category: "media"},
				{Name: "Person", Label: "Person", Category: "identity"},
			},
		},
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Person", SchemaName: "schemaorg-catalog", SchemaVersion: "1.0.0"},
		}},
		catalogInstall: &CatalogInstallResult{
			Types:          []string{"Movie", "Person", "Organization"},
			ProjectedTypes: []string{"CreativeWork"},
		},
	}
	e := catalogTestServer(f)

	loc := catalogPost(t, e, "Movie", "Person")
	if !strings.HasPrefix(loc, "/schema/catalog?") {
		t.Fatalf("location = %q, want the list page", loc)
	}
	if !strings.Contains(loc, "projected=CreativeWork") {
		t.Errorf("location = %q, want the projected ancestor carried across the redirect", loc)
	}

	typesSection, projectedSection, refusedSection := catalogReportSections(t, catalogGet(t, e, loc))
	if refusedSection != "" {
		t.Error("a clean install must render no refused section")
	}
	for _, want := range []string{"Movie", "Person", "Organization"} {
		if !strings.Contains(typesSection, want) {
			t.Errorf("types list missing %q", want)
		}
	}
	if strings.Contains(typesSection, "CreativeWork") {
		t.Error("a projected ancestor must not be merged into the types list")
	}
	if !strings.Contains(projectedSection, "CreativeWork") {
		t.Error("projected list missing the derived ancestor")
	}
}

// TestUISchemaCatalogInstallReportsNoNewAncestors pins the rendered zero: a
// second install of a type the project already holds reports that no ancestor
// was projected, rather than relying on the absence of a name (which would also
// pass on a page that renders nothing at all).
func TestUISchemaCatalogInstallReportsNoNewAncestors(t *testing.T) {
	f := &fakeMemory{
		catalogDetail: &CatalogTypeDetail{Type: CatalogType{Name: "Movie", Label: "Movie"}},
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Movie", SchemaName: "schemaorg-catalog", SchemaVersion: "1.0.0"},
		}},
		catalogInstall: &CatalogInstallResult{Types: []string{"Movie"}},
	}
	e := catalogTestServer(f)

	body := catalogGet(t, e, catalogPost(t, e, "Movie"))
	for _, want := range []string{
		`data-testid="catalog-install-report"`,
		"Projected ancestors (0)",
		"none — every parent type this install needed was already in the project",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("re-install report missing %q", want)
		}
	}
	if strings.Contains(body, "Projected ancestors (1") {
		t.Error("re-install must not report a projected ancestor")
	}
}

// TestUISchemaCatalogInstallRedirectsAnHTMXPostWithHXRedirect pins the transport
// convention rather than the URL alone: the catalog page is htmx-boosted, and a
// boosted form POST must be answered with HX-Redirect (a 200 carrying the
// target) so the boosted swap navigates instead of swapping the target page's
// markup into the current page. That is what redirectAfterMutation does and what
// a bare c.Redirect(303) does not; the flash-message errors on this handler have
// always taken that path.
func TestUISchemaCatalogInstallRedirectsAnHTMXPostWithHXRedirect(t *testing.T) {
	f := &fakeMemory{
		catalogDetail:  &CatalogTypeDetail{Type: CatalogType{Name: "Movie", Label: "Movie"}},
		catalogInstall: &CatalogInstallResult{Types: []string{"Movie"}, ProjectedTypes: []string{"CreativeWork"}},
	}
	e := catalogTestServer(f)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/schema/catalog/install", strings.NewReader("type=Movie"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("htmx install status = %d, want 200 (HX-Redirect carries the target)", rec.Code)
	}
	hx := rec.Header().Get("HX-Redirect")
	if !strings.HasPrefix(hx, "/schema/catalog/Movie?") {
		t.Fatalf("HX-Redirect = %q, want the type page with the report", hx)
	}
	if !strings.Contains(hx, "projected=CreativeWork") {
		t.Errorf("HX-Redirect = %q, want the report carried across the redirect", hx)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("htmx response carries Location %q; the browser would not follow it from a swap", loc)
	}
}

// TestUISchemaCatalogInstallReportsRefusedName pins the third list: #1559 made
// the server report a name the registry refused (a declaration the project
// retired, or a name another pack owns) under Refused and subtract it from
// Types, so a panel that renders only Types and Projected silently loses a name
// the caller asked for. The refused name gets its own visible list — not a
// narrowed Types sentence — and the projected zero is still rendered, because a
// refusal does not make an empty projection something other than zero.
func TestUISchemaCatalogInstallReportsRefusedName(t *testing.T) {
	f := &fakeMemory{
		catalogDetail: &CatalogTypeDetail{Type: CatalogType{Name: "Movie", Label: "Movie"}},
		catalogInstall: &CatalogInstallResult{
			Types:   []string{"Movie"},
			Refused: []string{"Person"},
		},
	}
	e := catalogTestServer(f)

	loc := catalogPost(t, e, "Movie", "Person")
	if !strings.Contains(loc, "refused=Person") {
		t.Errorf("location = %q, want the refused name carried across the redirect", loc)
	}

	typesSection, projectedSection, refusedSection := catalogReportSections(t, catalogGet(t, e, loc))
	if strings.Contains(typesSection, "Person") {
		t.Error("a refused name must not appear in the types list")
	}
	if !strings.Contains(refusedSection, "Refused (1, not installed") {
		t.Errorf("refused section missing its count and meaning:\n%s", refusedSection)
	}
	if !strings.Contains(refusedSection, "Person") {
		t.Error("refused list missing the name the install did not write")
	}
	if !strings.Contains(projectedSection, "Projected ancestors (0)") {
		t.Error("a refused name must not suppress the affirmative projected zero")
	}
}

// TestUISchemaCatalogInstallReportDoesNotSurviveAPlainGet pins the transport's
// bound: the report is query state on the redirect target, so a later GET of
// the page without that state renders no report.
func TestUISchemaCatalogInstallReportDoesNotSurviveAPlainGet(t *testing.T) {
	f := &fakeMemory{
		catalogDetail:  &CatalogTypeDetail{Type: CatalogType{Name: "Movie", Label: "Movie"}},
		catalogInstall: &CatalogInstallResult{Types: []string{"Movie"}, ProjectedTypes: []string{"CreativeWork"}},
	}
	e := catalogTestServer(f)

	if body := catalogGet(t, e, catalogPost(t, e, "Movie")); !strings.Contains(body, `data-testid="catalog-install-report"`) {
		t.Fatal("the redirect target must render the report")
	}
	// The flag is the contract, not the presence of names: a URL that still
	// carries the report params but not ?installed=1 is not a PRG landing page.
	for _, target := range []string{
		"/schema/catalog/Movie",
		"/schema/catalog/Movie?types=Movie&projected=CreativeWork",
	} {
		body := catalogGet(t, e, target)
		for _, unwanted := range []string{`data-testid="catalog-install-report"`, "Projected ancestors ("} {
			if strings.Contains(body, unwanted) {
				t.Errorf("GET %s must not render a stale report, found %q", target, unwanted)
			}
		}
	}
}

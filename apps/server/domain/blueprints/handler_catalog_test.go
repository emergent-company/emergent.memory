package blueprints

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// newCatalogHandler wires a Handler with no repository. Both catalogue browse
// handlers read the embedded dataset through the service (catalog.Load) and
// never touch s.repo, so a nil Repo is safe here and no DB is needed — unlike
// newAuthzHandler, which seeds a real Postgres for the CRUD paths.
func newCatalogHandler(t *testing.T) *Handler {
	t.Helper()
	return NewHandler(NewService(ServiceParams{Log: testLogger()}))
}

// newCatalogCtx builds a GET echo context for a catalogue browse request. The
// handlers read only query parameters, so no auth user is injected.
func newCatalogCtx(t *testing.T, target string) (*echo.Context, *httptest.ResponseRecorder) {
	t.Helper()
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	return e.NewContext(req, rec), rec
}

// loadedTypes is the shipped vocabulary, used as the oracle for "what the
// hierarchy actually is" rather than pinning a copy of it in the test.
func loadedTypes(t *testing.T) []catalog.Type {
	t.Helper()
	cat, err := catalog.Load()
	require.NoError(t, err, "the shipped catalog must load")
	require.NotEmpty(t, cat.Types)
	return cat.Types
}

// childNamesOf returns every type whose Parent is parent — the immediate
// children, by definition, with no descendants.
func childNamesOf(types []catalog.Type, parent string) []string {
	var out []string
	for _, ty := range types {
		if ty.Parent == parent {
			out = append(out, ty.Name)
		}
	}
	return out
}

func parentOfType(types []catalog.Type, name string) (string, bool) {
	for _, ty := range types {
		if ty.Name == name {
			return ty.Parent, true
		}
	}
	return "", false
}

func summaryNames(summaries []catalog.Summary) []string {
	out := make([]string, 0, len(summaries))
	for _, s := range summaries {
		out = append(out, s.Name)
	}
	return out
}

// TestHandler_GetCatalogType_MidLevelHierarchy drives GET
// /api/blueprints/catalog/type for a mid-level type and checks the three things
// the browse UI needs from it: the parent, the ancestor chain nearest-first, and
// the immediate children only.
//
// The type is Article, measured from apps/server/domain/catalog/data: it sits
// under CreativeWork, which sits under the reserved root Thing, and it has six
// declared subtypes, one of which (TechArticle) has its own child APIReference.
// APIReference is therefore a grandchild and must NOT appear in Article's
// Children. Movie was the other candidate but has no children at all on this
// vocabulary (pure-function coverage of its ancestors lives in
// catalog.TestDetail), so it cannot show a grandchild being excluded.
func TestHandler_GetCatalogType_MidLevelHierarchy(t *testing.T) {
	h := newCatalogHandler(t)
	types := loadedTypes(t)

	parent, ok := parentOfType(types, "Article")
	require.True(t, ok, "Article must be in the shipped catalog")
	require.Equal(t, "CreativeWork", parent, "measured tree changed; re-derive the expectations below")

	grandchildParent, ok := parentOfType(types, "APIReference")
	require.True(t, ok, "APIReference must be in the shipped catalog")
	require.NotEqual(t, "Article", grandchildParent,
		"APIReference must still be a grandchild, not a direct child, for this test to mean anything")

	c, rec := newCatalogCtx(t, "/api/blueprints/catalog/type?name=Article")
	require.NoError(t, h.GetCatalogType(c))
	require.Equal(t, http.StatusOK, rec.Code)

	var detail catalog.TypeDetail
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))

	t.Run("parent is the direct supertype", func(t *testing.T) {
		assert.Equal(t, "Article", detail.Type.Name)
		assert.Equal(t, "CreativeWork", detail.Type.Parent)
	})

	t.Run("ancestors are nearest-first and omit the implicit root", func(t *testing.T) {
		// Fails if the walk is reversed ([CreativeWork, Thing]) or if it skips
		// the immediate parent by starting at t.Parent's parent. The reserved
		// root is implicit top-level, so it is omitted from browse hierarchy.
		assert.Equal(t, []string{"CreativeWork"}, detail.Ancestors)
	})

	t.Run("children are the immediate subtypes only", func(t *testing.T) {
		require.NotEmpty(t, detail.Children)
		assert.ElementsMatch(t, childNamesOf(types, "Article"), detail.Children)
		assert.NotContains(t, detail.Children, "APIReference",
			"a grandchild (APIReference is a subtype of TechArticle) must not be listed as a child")
		for _, child := range detail.Children {
			gotParent, found := parentOfType(types, child)
			require.True(t, found, "child %q is not in the shipped catalog", child)
			assert.Equal(t, "Article", gotParent, "child %q is not an immediate subtype of Article", child)
		}
	})
}

// TestHandler_GetCatalogType_RootIsNotBrowsable pins the browse-side omission:
// the reserved root is implicit top-level, so it has no catalog detail or card;
// asking for it is the same 404 as an unknown type, while a direct child's
// detail reports no parent and no root ancestor.
func TestHandler_GetCatalogType_RootIsNotBrowsable(t *testing.T) {
	h := newCatalogHandler(t)

	c, rec := newCatalogCtx(t, "/api/blueprints/catalog/type?name="+catalog.RootTypeName)
	err := h.GetCatalogType(c)
	assertAppErrorCode(t, err, apperror.ErrNotFound.Code)
	assert.Empty(t, rec.Body.Bytes())

	c, rec = newCatalogCtx(t, "/api/blueprints/catalog/type?name=CreativeWork")
	require.NoError(t, h.GetCatalogType(c))
	require.Equal(t, http.StatusOK, rec.Code)
	var detail catalog.TypeDetail
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Equal(t, "CreativeWork", detail.Type.Name)
	assert.Empty(t, detail.Type.Parent, "a direct child's parent is implicit top-level")
	assert.Empty(t, detail.Ancestors)
}

// TestHandler_ListCatalog_RootFilter drives GET /api/blueprints/catalog?parent=
// and checks the filter is an exact parent match: the root request returns the
// direct children of Thing, a mid-level request returns that type's children,
// and neither returns the other's set.
func TestHandler_ListCatalog_RootFilter(t *testing.T) {
	h := newCatalogHandler(t)
	types := loadedTypes(t)

	list := func(t *testing.T, parent string) catalog.ListResult {
		t.Helper()
		// limit=1000 (the cap) makes this the unpaginated set, so Total must
		// equal len(Types) whatever the vocabulary grows to.
		c, rec := newCatalogCtx(t, "/api/blueprints/catalog?parent="+parent+"&limit=1000")
		require.NoError(t, h.ListCatalog(c))
		require.Equal(t, http.StatusOK, rec.Code)
		var res catalog.ListResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		return res
	}

	t.Run("root filter returns only direct children of Thing", func(t *testing.T) {
		res := list(t, catalog.RootTypeName)

		// A filter that silently matched nothing would otherwise pass the
		// per-item assertion vacuously.
		require.NotEmpty(t, res.Types)
		assert.Equal(t, len(res.Types), res.Total, "unpaginated Total must equal the returned page")
		for _, s := range res.Types {
			assert.Empty(t, s.Parent, "%s is not reported as a direct child of the implicit root", s.Name)
		}
		assert.ElementsMatch(t, childNamesOf(types, catalog.RootTypeName), summaryNames(res.Types))
		assert.Contains(t, summaryNames(res.Types), "CreativeWork")
		assert.Contains(t, summaryNames(res.Types), "Person")
		// Article's parent is CreativeWork, Movie's is CreativeWork: neither is a
		// root child, so a filter comparing t.Name (or t.Category) would leak them.
		assert.NotContains(t, summaryNames(res.Types), "Article")
		assert.NotContains(t, summaryNames(res.Types), "Movie")
	})

	t.Run("mid-level filter returns that type's children, not the root's", func(t *testing.T) {
		res := list(t, "CreativeWork")

		require.NotEmpty(t, res.Types)
		assert.Equal(t, len(res.Types), res.Total)
		for _, s := range res.Types {
			assert.Equal(t, "CreativeWork", s.Parent, "%s is not a direct child of CreativeWork", s.Name)
		}
		assert.ElementsMatch(t, childNamesOf(types, "CreativeWork"), summaryNames(res.Types))
		assert.Contains(t, summaryNames(res.Types), "Movie")
		assert.Contains(t, summaryNames(res.Types), "Article")
		assert.NotContains(t, summaryNames(res.Types), catalog.RootTypeName)
		assert.NotContains(t, summaryNames(res.Types), "Person")
	})
}

// TestHandler_GetCatalogType_UnknownAndMissingName separates the two failure
// modes: an unknown name is 404 (the catalog loaded but does not define it) and
// a missing/blank name is 400 (the request is malformed). A handler that
// answered 400 for both would pass a sloppy "returns an app error" assertion,
// which is why both the code and the status are checked.
func TestHandler_GetCatalogType_UnknownAndMissingName(t *testing.T) {
	h := newCatalogHandler(t)

	assertStatus := func(t *testing.T, err error, wantCode string, wantStatus int) {
		t.Helper()
		assertAppErrorCode(t, err, wantCode)
		apErr, ok := errors.AsType[*apperror.Error](err)
		require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
		assert.Equal(t, wantStatus, apErr.HTTPStatus)
	}

	t.Run("unknown name is 404", func(t *testing.T) {
		c, rec := newCatalogCtx(t, "/api/blueprints/catalog/type?name=NotAType")
		assertStatus(t, h.GetCatalogType(c), apperror.ErrNotFound.Code, http.StatusNotFound)
		assert.Empty(t, rec.Body.Bytes(), "the handler must not write a success body")
	})

	t.Run("missing name is 400", func(t *testing.T) {
		c, rec := newCatalogCtx(t, "/api/blueprints/catalog/type")
		assertStatus(t, h.GetCatalogType(c), apperror.ErrBadRequest.Code, http.StatusBadRequest)
		assert.Empty(t, rec.Body.Bytes())
	})

	t.Run("blank name is 400, not 404", func(t *testing.T) {
		c, rec := newCatalogCtx(t, "/api/blueprints/catalog/type?name=%20%20")
		assertStatus(t, h.GetCatalogType(c), apperror.ErrBadRequest.Code, http.StatusBadRequest)
		assert.Empty(t, rec.Body.Bytes())
	})

	t.Run("the two codes differ", func(t *testing.T) {
		assert.NotEqual(t, apperror.ErrBadRequest.Code, apperror.ErrNotFound.Code)
	})
}

// TestHandler_ListCatalog_NoLimitReturnsWholeCatalogue pins the contract the
// browser surface relies on: a request with no limit gets the whole catalogue.
// The vocabulary has grown past the page-sized default that used to truncate it
// (#1553), so this asserts every shipped type comes back on one unfiltered page
// rather than a capped prefix of it.
func TestHandler_ListCatalog_NoLimitReturnsWholeCatalogue(t *testing.T) {
	h := newCatalogHandler(t)
	types := loadedTypes(t)

	c, rec := newCatalogCtx(t, "/api/blueprints/catalog")
	require.NoError(t, h.ListCatalog(c))
	require.Equal(t, http.StatusOK, rec.Code)

	var res catalog.ListResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))

	browsable := summaryNamesOfTypes(types)
	require.Equal(t, len(browsable), res.Total)
	require.Len(t, res.Types, len(browsable), "the unfiltered browse page must carry the whole catalogue")
	require.Equal(t, res.Total, res.Limit)
	require.ElementsMatch(t, summaryNamesOfTypes(types), summaryNames(res.Types))
}

// summaryNamesOfTypes lists the browsable shipped type names (the reserved root
// is implicit top-level and omitted from browse cards), so the whole-page
// assertion above compares names and not just a count.
func summaryNamesOfTypes(types []catalog.Type) []string {
	out := make([]string, 0, len(types))
	for _, ty := range types {
		if catalog.IsRootTypeName(ty.Name) {
			continue
		}
		out = append(out, ty.Name)
	}
	return out
}

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestListCatalogRequestsTheWholeCatalogue guards the browse page's
// completeness contract (#1553): the gateway must not send a limit, because the
// catalogue endpoint returns every type only for an unpaged request and a
// numeric limit silently truncates the page once the vocabulary outgrows it.
func TestListCatalogRequestsTheWholeCatalogue(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"1.0.0","total":2,"limit":2,"types":[{"name":"Movie"},{"name":"Person"}]}`))
	}))
	defer srv.Close()

	list, err := NewMemoryClient(srv.URL, "proj-1").ListCatalog(context.Background(), "film", "media", "CreativeWork")
	require.NoError(t, err)
	require.Len(t, list.Types, 2)
	require.False(t, gotQuery.Has("limit"), "the catalogue browse request must not cap the page")
	require.Equal(t, "film", gotQuery.Get("q"))
	require.Equal(t, "media", gotQuery.Get("category"))
	require.Equal(t, "CreativeWork", gotQuery.Get("parent"))
}

package mcp

// guard: the js-dom Playwright fixture is the document the server actually
// serves, regenerated from appsUIEntityCardHTML on every `go test` run (#1869).

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// updateMCPAppsFixture regenerates the entity-card document the hermetic
// browser spec in apps/web-ui/tests/e2e/specs/js loads. The spec drives the
// exact bytes a host receives — not a hand-copied excerpt — so a change to the
// view cannot pass without the fixture diff landing in the same PR (#1869).
var updateMCPAppsFixture = flag.Bool("update-mcpapps-fixture", false,
	"regenerate the MCP Apps entity-card Playwright fixture from the served document")

// mcpAppsFixturePath is where the browser spec reads the document from,
// relative to this package (go test runs with the package directory as its
// working directory).
const mcpAppsFixturePath = "../../../../apps/web-ui/tests/e2e/specs/js/fixtures/mcp-entity-card.html"

// TestMCPAppsEntityCardFixtureRatchet keeps the rendered-document fixture in
// sync with appsUIEntityCardHTML.
//
// The render had never been executed anywhere but inside a host's iframe, so
// no test could tell a working card from a document whose script throws on
// load (#1869). The browser spec wires a stub MCP Apps App into this document
// and asserts the card, so the fixture has to be the one the server serves: a
// hand-copied excerpt would let the view drift while the spec stayed green.
//
// Regenerate after changing the document:
//
//	go test ./domain/mcp -run TestMCPAppsEntityCardFixtureRatchet -update-mcpapps-fixture
func TestMCPAppsEntityCardFixtureRatchet(t *testing.T) {
	svc := &Service{
		publicBaseURL: "https://api.example.com",
		webUIURL:      "https://app.example.com",
	}

	result, ok := svc.readUIResource(appsUIEntityCardURI, "claude-desktop")
	require.True(t, ok)
	require.Len(t, result.Contents, 1)
	document := result.Contents[0].Text
	require.Contains(t, document, "https://app.example.com", "the fixture pins the web UI origin the spec asserts on")
	require.NotContains(t, document, "__MEMORY_WEB_UI__", "the served document is fully substituted")

	path := mcpAppsFixturePath
	if *updateMCPAppsFixture {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(document), 0o644))
		t.Logf("regenerated %s", path)
		return
	}

	want, err := os.ReadFile(path)
	require.NoError(t, err,
		"read %s — regenerate with `go test ./domain/mcp -run TestMCPAppsEntityCardFixtureRatchet -update-mcpapps-fixture`", path)
	require.Equal(t, string(want), document,
		"%s is stale: the served entity-card document no longer matches it. "+
			"Regenerate with `go test ./domain/mcp -run TestMCPAppsEntityCardFixtureRatchet -update-mcpapps-fixture` "+
			"and commit the diff with the document change.", path)
}

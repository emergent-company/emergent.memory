package mcp

import (
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

func appsUIHostCapabilities(mimeTypes ...string) map[string]any {
	values := make([]any, 0, len(mimeTypes))
	for _, mimeType := range mimeTypes {
		values = append(values, mimeType)
	}
	return map[string]any{
		"extensions": map[string]any{
			appsUIExtension: map[string]any{"mimeTypes": values},
		},
	}
}

func TestClientSupportsAppsUI(t *testing.T) {
	require.True(t, clientSupportsAppsUI(appsUIHostCapabilities(appsUIMIMEType)))
	require.True(t, clientSupportsAppsUI(map[string]any{
		"extensions": map[string]any{
			appsUIExtension: map[string]any{"mimeTypes": []string{appsUIMIMEType}},
		},
	}))
	// Other extensions or other content types do not opt the host in.
	require.False(t, clientSupportsAppsUI(appsUIHostCapabilities("text/html")))
	require.False(t, clientSupportsAppsUI(map[string]any{
		"extensions": map[string]any{"io.modelcontextprotocol/other": map[string]any{"mimeTypes": []any{appsUIMIMEType}}},
	}))
	require.False(t, clientSupportsAppsUI(map[string]any{"roots": map[string]any{}}))
	require.False(t, clientSupportsAppsUI(nil))
	require.False(t, clientSupportsAppsUI("not-an-object"))
}

// The expected value is the one the Claude connector docs print for
// https://example.com/mcp; a mismatch means Claude refuses to render the app.
func TestAppsUIDomainMatchesClaudeExample(t *testing.T) {
	require.Equal(t,
		"c3d80a4ed901ee05b21755a88273b4a4.claudemcpcontent.com",
		appsUIDomain("https://example.com/mcp"))
	require.Empty(t, appsUIDomain(""))
}

func TestAnnotateToolsForAppsUIOnlyAnnotatesEntity(t *testing.T) {
	catalog := []ToolDefinition{
		{Name: "entity"},
		{Name: "search"},
		{Name: "entity", Meta: map[string]any{"vendor": "x"}},
	}

	annotated := annotateToolsForAppsUI(catalog)

	ui, ok := annotated[0].Meta["ui"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, appsUIEntityCardURI, ui["resourceUri"])

	require.Nil(t, annotated[1].Meta, "search is not a UI tool in this change")
	require.Equal(t, map[string]any{"vendor": "x"}, annotated[2].Meta, "existing metadata wins")
	require.Nil(t, catalog[0].Meta, "the input catalog must not be mutated")
}

func TestReadUIResourceServesHTMLWithClaudeDomain(t *testing.T) {
	svc := &Service{publicBaseURL: "https://api.example.com", webUIURL: "https://app.example.com"}

	result, ok := svc.readUIResource(appsUIEntityCardURI, "claude-desktop")
	require.True(t, ok)
	require.Len(t, result.Contents, 1)

	content := result.Contents[0]
	require.Equal(t, appsUIEntityCardURI, content.URI)
	require.Equal(t, appsUIMIMEType, content.MimeType)
	require.Contains(t, content.Text, "https://app.example.com", "the web UI origin is injected")
	require.NotContains(t, content.Text, "__MEMORY_WEB_UI__", "the placeholder is substituted")
	require.Contains(t, content.Text, appsUIAppSDKURL, "the SDK import is pinned in the bundle")

	ui, ok := content.Meta["ui"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, appsUIDomain("https://api.example.com/api/mcp"), ui["domain"])
	csp, ok := ui["csp"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, csp["resourceDomains"], appsUIAppSDKOrigin)

	_, ok = svc.readUIResource("memory://schema/entity-types", "")
	require.False(t, ok, "non-app URIs fall through to the JSON resources")
}

// ui.domain is Claude's format. Another host gets the same bundle with no
// domain, so it falls back to its own sandbox origin instead of being handed a
// value it never asked for.
func TestReadUIResourceOmitsDomainForNonClaudeHosts(t *testing.T) {
	svc := &Service{publicBaseURL: "https://api.example.com", webUIURL: "https://app.example.com"}

	for _, clientName := range []string{"", "ChatGPT", "VS Code Copilot", "goose"} {
		result, ok := svc.readUIResource(appsUIEntityCardURI, clientName)
		require.True(t, ok)
		ui, ok := result.Contents[0].Meta["ui"].(map[string]any)
		require.True(t, ok)
		require.NotContains(t, ui, "domain", "client %q must not receive a Claude-shaped origin", clientName)
		require.Contains(t, ui, "csp", "the bundle's only network dependency is still declared")
	}
}

func TestReadUIResourceOmitsDomainWithoutPublicURL(t *testing.T) {
	svc := &Service{}
	result, ok := svc.readUIResource(appsUIEntityCardURI, "claude-desktop")
	require.True(t, ok)

	ui, ok := result.Contents[0].Meta["ui"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, ui, "domain", "a guessed sandbox origin is worse than none")
}

func newAppsUITestHandler() *Handler {
	return &Handler{
		svc:      &Service{publicBaseURL: "https://api.example.com", webUIURL: "https://app.example.com"},
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		sessions: make(map[string]*Session),
	}
}

func appsUIInitializeRequest(t *testing.T, capabilities any) *Request {
	t.Helper()
	raw, err := json.Marshal(InitializeParams{
		ProtocolVersion: LatestProtocolVersion,
		Capabilities:    capabilities,
		ClientInfo:      ClientInfo{Name: "claude-desktop", Version: "1.0"},
	})
	require.NoError(t, err)
	return &Request{JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize", Params: raw}
}

func TestInitializeNegotiatesAppsUI(t *testing.T) {
	user := &auth.AuthUser{ID: "user-1", Scopes: []string{"graph:read"}}

	h := newAppsUITestHandler()
	resp := h.handleInitialize(tokenContext("token-ui", user), appsUIInitializeRequest(t, appsUIHostCapabilities(appsUIMIMEType)), user)
	require.Nil(t, resp.Error)
	require.True(t, h.getSession("token-ui").SupportsAppsUI)

	var result InitializeResult
	encoded, err := json.Marshal(resp.Result)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(encoded, &result))
	require.Contains(t, result.Capabilities.Extensions, appsUIExtension)

	// A host that did not negotiate it is told nothing and keeps the plain
	// catalog.
	h2 := newAppsUITestHandler()
	resp = h2.handleInitialize(tokenContext("token-plain", user), appsUIInitializeRequest(t, map[string]any{"roots": map[string]any{}}), user)
	require.Nil(t, resp.Error)
	require.False(t, h2.getSession("token-plain").SupportsAppsUI)
	encoded, err = json.Marshal(resp.Result)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), appsUIExtension)
}

func TestToolsListAttachesUIMetadataOnlyWhenNegotiated(t *testing.T) {
	user := &auth.AuthUser{ID: "user-1", Scopes: []string{"graph:read"}}

	for _, tc := range []struct {
		name       string
		capability any
		expectMeta bool
	}{
		{name: "negotiated", capability: appsUIHostCapabilities(appsUIMIMEType), expectMeta: true},
		{name: "not negotiated", capability: map[string]any{}, expectMeta: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAppsUITestHandler()
			token := "token-" + tc.name
			require.Nil(t, h.handleInitialize(tokenContext(token, user), appsUIInitializeRequest(t, tc.capability), user).Error)

			resp := h.handleToolsList(tokenContext(token, user), &Request{JSONRPC: "2.0", ID: json.RawMessage(`2`), Method: "tools/list"}, user)
			require.Nil(t, resp.Error)

			var listed ToolsListResult
			encoded, err := json.Marshal(resp.Result)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(encoded, &listed))

			found := false
			for _, tool := range listed.Tools {
				if tool.Name != appsUIToolName {
					continue
				}
				found = true
				if tc.expectMeta {
					require.Equal(t, appsUIEntityCardURI, tool.Meta["ui"].(map[string]any)["resourceUri"])
				} else {
					require.Nil(t, tool.Meta)
				}
			}
			require.True(t, found, "the entity tool is always listed")
		})
	}
}

func TestResourcesListAddsAppResourceOnlyWhenNegotiated(t *testing.T) {
	user := &auth.AuthUser{ID: "user-1", Scopes: []string{"graph:read"}}

	h := newAppsUITestHandler()
	require.Nil(t, h.handleInitialize(tokenContext("token-ui", user), appsUIInitializeRequest(t, appsUIHostCapabilities(appsUIMIMEType)), user).Error)
	require.Nil(t, h.handleInitialize(tokenContext("token-plain", user), appsUIInitializeRequest(t, map[string]any{}), user).Error)

	for _, tc := range []struct {
		token     string
		expectApp bool
	}{{"token-ui", true}, {"token-plain", false}} {
		resp := h.handleResourcesList(tokenContext(tc.token, user), &Request{JSONRPC: "2.0", ID: json.RawMessage(`3`), Method: "resources/list"}, user)
		require.Nil(t, resp.Error)

		var listed ResourcesListResult
		encoded, err := json.Marshal(resp.Result)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(encoded, &listed))

		var uris []string
		for _, resource := range listed.Resources {
			uris = append(uris, resource.URI)
		}
		if tc.expectApp {
			require.Contains(t, uris, appsUIEntityCardURI)
		} else {
			require.False(t, strings.Contains(strings.Join(uris, ","), appsUIEntityCardURI))
		}
	}
}

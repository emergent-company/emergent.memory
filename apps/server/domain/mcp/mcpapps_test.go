package mcp

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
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
	require.Equal(t, "x", annotated[2].Meta["vendor"], "existing metadata is preserved")
	_, hasUI := annotated[2].Meta["ui"]
	require.True(t, hasUI, "the UI member is added alongside existing metadata")
	require.Nil(t, catalog[0].Meta, "the input catalog must not be mutated")
	require.Equal(t, map[string]any{"vendor": "x"}, catalog[2].Meta,
		"the caller's metadata map must not gain the ui key")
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

// ============================================================================
// /api/mcp — the transport every client is handed
// ============================================================================
//
// The legacy /api/mcp/rpc Handler is not what Claude, ChatGPT or any other host
// connects to: the connector URL is /api/mcp, served by StreamableHTTPHandler.
// These tests drive that endpoint, because a feature wired only to the legacy
// handler would be invisible to every real host.

// appsUITestCapabilities is the capability object a UI host advertises.
func appsUITestCapabilities() map[string]any {
	return map[string]any{
		"extensions": map[string]any{
			appsUIExtension: map[string]any{
				"mimeTypes": []any{appsUIMIMEType},
			},
		},
	}
}

func newAppsUITestStreamableHandler() *StreamableHTTPHandler {
	return NewStreamableHTTPHandler(&Service{
		publicBaseURL: "https://api.example.com",
		webUIURL:      "https://app.example.com",
	}, slog.Default())
}

func appsUITestUser() *auth.AuthUser {
	return &auth.AuthUser{
		ID: "user-1", ProjectID: streamTestProjectID, APITokenID: "tok-1",
		Scopes: []string{"graph:read", "data:read"},
	}
}

// TestStreamableEndpointNegotiatesAppsUI is the end-to-end wire on the live
// transport: negotiate, see the tool metadata, then read the app document.
func TestStreamableEndpointNegotiatesAppsUI(t *testing.T) {
	h := newAppsUITestStreamableHandler()
	user := appsUITestUser()

	initRec, initResp := streamEndpointRequest(t, h, user, "initialize", InitializeParams{
		ProtocolVersion: LatestProtocolVersion,
		ClientInfo:      ClientInfo{Name: "claude-ai", Version: "1.0"},
		Capabilities:    appsUITestCapabilities(),
	}, "")
	require.Nil(t, initResp.Error)
	result, ok := initResp.Result.(map[string]any)
	require.True(t, ok)
	capabilities, ok := result["capabilities"].(map[string]any)
	require.True(t, ok)
	extensions, ok := capabilities["extensions"].(map[string]any)
	require.True(t, ok, "a negotiating host must be told the extension is supported")
	require.Contains(t, extensions, appsUIExtension)

	sessionID := initRec.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	// tools/list carries the UI metadata for `entity` and only for `entity`.
	_, toolsResp := streamEndpointRequest(t, h, user, "tools/list", nil, sessionID)
	require.Nil(t, toolsResp.Error)
	tools, ok := toolsResp.Result.(map[string]any)["tools"].([]any)
	require.True(t, ok)
	var entityMeta, otherMeta any
	for _, entry := range tools {
		tool, ok := entry.(map[string]any)
		require.True(t, ok)
		if tool["name"] == appsUIToolName {
			entityMeta = tool["_meta"]
			continue
		}
		if tool["_meta"] != nil && otherMeta == nil {
			otherMeta = tool["_meta"]
		}
	}
	require.NotNil(t, entityMeta, "entity must carry _meta for a UI host")
	entityUI, ok := entityMeta.(map[string]any)["ui"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, appsUIEntityCardURI, entityUI["resourceUri"])
	require.Contains(t, entityUI["visibility"], "app")
	require.Nil(t, otherMeta, "no other tool carries UI metadata")

	// resources/list advertises the app beside the JSON resources.
	_, listResp := streamEndpointRequest(t, h, user, "resources/list", nil, sessionID)
	require.Nil(t, listResp.Error)
	resources, ok := listResp.Result.(map[string]any)["resources"].([]any)
	require.True(t, ok)
	uris := make([]string, 0, len(resources))
	for _, entry := range resources {
		resource, ok := entry.(map[string]any)
		require.True(t, ok)
		uris = append(uris, resource["uri"].(string))
	}
	require.Contains(t, uris, appsUIEntityCardURI)

	// resources/read serves the document as an app, before any project gate.
	_, readResp := streamEndpointRequest(t, h, user, "resources/read", map[string]any{"uri": appsUIEntityCardURI}, sessionID)
	require.Nil(t, readResp.Error)
	contents, ok := readResp.Result.(map[string]any)["contents"].([]any)
	require.True(t, ok)
	require.Len(t, contents, 1)
	content, ok := contents[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, appsUIMIMEType, content["mimeType"])
	html, _ := content["text"].(string)
	require.Contains(t, strings.ToLower(html), "<!doctype html>")
	meta, ok := content["_meta"].(map[string]any)
	require.True(t, ok, "the content item carries the sandbox policy")
	ui, ok := meta["ui"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "e3f1c1d43aca0a395cb18d5947e1c79a.claudemcpcontent.com", ui["domain"],
		"the domain hashes the externally reachable connector URL, not the internal one")
}

// TestStreamableEndpointLeavesNonNegotiatingHostsAlone guards the degradation
// promise on the transport that matters: a host that did not ask sees exactly
// today's catalog, with no extension, no tool metadata and no ui:// resource.
func TestStreamableEndpointLeavesNonNegotiatingHostsAlone(t *testing.T) {
	h := newAppsUITestStreamableHandler()
	user := appsUITestUser()

	initRec, initResp := streamEndpointRequest(t, h, user, "initialize", InitializeParams{
		ProtocolVersion: LatestProtocolVersion,
		ClientInfo:      ClientInfo{Name: "some-other-client", Version: "1.0"},
	}, "")
	require.Nil(t, initResp.Error)
	result, ok := initResp.Result.(map[string]any)
	require.True(t, ok)
	capabilities, ok := result["capabilities"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, capabilities, "extensions")

	sessionID := initRec.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	_, toolsResp := streamEndpointRequest(t, h, user, "tools/list", nil, sessionID)
	require.Nil(t, toolsResp.Error)
	tools, ok := toolsResp.Result.(map[string]any)["tools"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, tools)
	for _, entry := range tools {
		tool, ok := entry.(map[string]any)
		require.True(t, ok)
		require.Nil(t, tool["_meta"], "tool %v must stay plain", tool["name"])
	}

	_, listResp := streamEndpointRequest(t, h, user, "resources/list", nil, sessionID)
	require.Nil(t, listResp.Error)
	resources, ok := listResp.Result.(map[string]any)["resources"].([]any)
	require.True(t, ok)
	for _, entry := range resources {
		resource, ok := entry.(map[string]any)
		require.True(t, ok)
		require.NotEqual(t, appsUIEntityCardURI, resource["uri"])
	}
}

// TestStreamableOperatorEndpointDoesNotNegotiateAppsUI keeps the operator
// transport a plain tool surface: it has no `entity` tool and no resources.
func TestStreamableOperatorEndpointDoesNotNegotiateAppsUI(t *testing.T) {
	h := NewAdminStreamableHTTPHandler(&Service{log: slog.Default()}, slog.Default()).StreamableHTTPHandler
	user := &auth.AuthUser{ID: "admin-1", APITokenID: "tok-admin", Scopes: []string{"graph:read", "data:read"}}

	initRec, initResp := streamEndpointRequest(t, h, user, "initialize", InitializeParams{
		ProtocolVersion: LatestProtocolVersion,
		ClientInfo:      ClientInfo{Name: "claude-ai", Version: "1.0"},
		Capabilities:    appsUITestCapabilities(),
	}, "")
	require.Nil(t, initResp.Error)
	result, ok := initResp.Result.(map[string]any)
	require.True(t, ok)
	capabilities, ok := result["capabilities"].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, capabilities, "extensions")

	session := h.getSession(initRec.Header().Get("Mcp-Session-Id"))
	require.NotNil(t, session)
	require.False(t, session.SupportsAppsUI)
}

// TestSSETransportNegotiatesAppsUI covers the deprecated transport for the same
// reason as the streamable one: it keeps its own session state, so a host that
// negotiates there must be answered there — advertisement, tool metadata, the
// app in resources/list, and the document with this session's client name.
func TestSSETransportNegotiatesAppsUI(t *testing.T) {
	svc := &Service{publicBaseURL: "https://api.example.com", webUIURL: "https://app.example.com"}
	h := NewSSEHandler(svc, NewHandler(svc, slog.Default(), nil), slog.Default())
	user := appsUITestUser()

	e := echo.New()
	newCtx := func() *echo.Context {
		c := e.NewContext(httptest.NewRequest(http.MethodPost, "/api/mcp/sse/messages", nil), httptest.NewRecorder())
		c.Set(string(auth.UserContextKey), user)
		return c
	}
	initReq := Request{
		JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize",
		Params: mustJSON(t, InitializeParams{
			ProtocolVersion: LatestProtocolVersion,
			ClientInfo:      ClientInfo{Name: "claude-ai", Version: "1.0"},
			Capabilities:    appsUITestCapabilities(),
		}),
	}

	initResp := h.processRequest(newCtx(), &initReq, streamTestProjectID, user, "sse-ui")
	require.Nil(t, initResp.Error)
	initResult := initResp.Result.(InitializeResult)
	require.Contains(t, initResult.Capabilities.Extensions, appsUIExtension,
		"SSE must advertise the extension it is willing to serve")

	var tools ToolsListResult
	toolsResp := h.processRequest(newCtx(), &Request{JSONRPC: "2.0", ID: json.RawMessage(`2`), Method: "tools/list"}, streamTestProjectID, user, "sse-ui")
	require.Nil(t, toolsResp.Error)
	require.NoError(t, json.Unmarshal(mustJSON(t, toolsResp.Result), &tools))
	var entityFound bool
	for _, tool := range tools.Tools {
		if tool.Name != appsUIToolName {
			require.Nil(t, tool.Meta)
			continue
		}
		entityFound = true
		ui, ok := tool.Meta["ui"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, appsUIEntityCardURI, ui["resourceUri"])
	}
	require.True(t, entityFound, "the catalog must include entity")

	var listed ResourcesListResult
	listResp := h.processRequest(newCtx(), &Request{JSONRPC: "2.0", ID: json.RawMessage(`3`), Method: "resources/list"}, streamTestProjectID, user, "sse-ui")
	require.Nil(t, listResp.Error)
	require.NoError(t, json.Unmarshal(mustJSON(t, listResp.Result), &listed))
	var uris []string
	for _, resource := range listed.Resources {
		uris = append(uris, resource.URI)
	}
	require.Contains(t, uris, appsUIEntityCardURI)

	readResp := h.processRequest(newCtx(), &Request{
		JSONRPC: "2.0", ID: json.RawMessage(`4`), Method: "resources/read",
		Params: mustJSON(t, ResourceReadParams{URI: appsUIEntityCardURI}),
	}, streamTestProjectID, user, "sse-ui")
	require.Nil(t, readResp.Error)
	readResult, ok := readResp.Result.(*ResourceReadResult)
	require.True(t, ok)
	require.Len(t, readResult.Contents, 1)
	require.Equal(t, appsUIMIMEType, readResult.Contents[0].MimeType)
	ui, ok := readResult.Contents[0].Meta["ui"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "e3f1c1d43aca0a395cb18d5947e1c79a.claudemcpcontent.com", ui["domain"],
		"the SSE session's client name must reach the domain rule")
}

// TestSSETransportLeavesPlainHostsAlone is the degradation counterpart on SSE.
func TestSSETransportLeavesPlainHostsAlone(t *testing.T) {
	svc := &Service{publicBaseURL: "https://api.example.com"}
	h := NewSSEHandler(svc, NewHandler(svc, slog.Default(), nil), slog.Default())
	user := appsUITestUser()

	e := echo.New()
	newCtx := func() *echo.Context {
		c := e.NewContext(httptest.NewRequest(http.MethodPost, "/api/mcp/sse/messages", nil), httptest.NewRecorder())
		c.Set(string(auth.UserContextKey), user)
		return c
	}
	h.processRequest(newCtx(), &Request{
		JSONRPC: "2.0", ID: json.RawMessage(`1`), Method: "initialize",
		Params: mustJSON(t, InitializeParams{
			ProtocolVersion: LatestProtocolVersion,
			ClientInfo:      ClientInfo{Name: "some-other-client", Version: "1.0"},
		}),
	}, streamTestProjectID, user, "sse-plain")

	var tools ToolsListResult
	toolsResp := h.processRequest(newCtx(), &Request{JSONRPC: "2.0", ID: json.RawMessage(`2`), Method: "tools/list"}, streamTestProjectID, user, "sse-plain")
	require.Nil(t, toolsResp.Error)
	require.NoError(t, json.Unmarshal(mustJSON(t, toolsResp.Result), &tools))
	for _, tool := range tools.Tools {
		require.Nil(t, tool.Meta, "tool %v must stay plain", tool.Name)
	}

	var listed ResourcesListResult
	listResp := h.processRequest(newCtx(), &Request{JSONRPC: "2.0", ID: json.RawMessage(`3`), Method: "resources/list"}, streamTestProjectID, user, "sse-plain")
	require.Nil(t, listResp.Error)
	require.NoError(t, json.Unmarshal(mustJSON(t, listResp.Result), &listed))
	for _, resource := range listed.Resources {
		require.NotEqual(t, appsUIEntityCardURI, resource.URI)
	}
}

package agents

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// allowAnyProject is the permissive project-authorization hook for tests that
// exercise handler logic against a stub repository. Project authorization has
// its own coverage (a2a_project_authz_test.go for the guard, the DB-backed
// suite for the routes); stubbing it open here keeps a nil/stub database from
// masking the behaviour those tests are about.
func allowAnyProject(context.Context, string) error { return nil }

// newTestA2AHandler builds a handler with no repository, for tests of the
// handler-level validation and error paths. Project authorization has its own
// tests (a2a_project_authz_test.go); here it is stubbed open so a missing
// database does not mask the behaviour under test.
func newTestA2AHandler() *A2AHandler {
	return &A2AHandler{
		repo:             nil,
		executor:         nil,
		log:              slog.Default(),
		authorizeProject: allowAnyProject,
	}
}

func newA2AEchoContextNoAuth(method, path string) (*echo.Context, *httptest.ResponseRecorder) {
	e := echo.New()
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	return e.NewContext(req, rec), rec
}

func TestGlobalAgentCard_NoTenantLeak(t *testing.T) {
	card := GlobalAgentCard()
	j := mustJSON(t, card)

	// No project / org / tenant identifiers may leak.
	for _, sub := range []string{
		"projectId", "project_id", "orgId", "org_id", "tenant",
		"proj-", "org-",
	} {
		assert.NotContains(t, j, sub)
	}

	// The card is static platform identity, not tenant data.
	assert.Equal(t, A2APlatformName, card.Name)
	assert.Equal(t, A2APlatformDescription, card.Description)
	// Skills are the static platform directory — never a project's agent
	// definitions. Asserting the literal ids (rather than card.Skills ==
	// PlatformSkills(), which is true by construction) means this fails if
	// PlatformSkills itself ever becomes tenant-aware.
	ids := make([]string, 0, len(card.Skills))
	for _, skill := range card.Skills {
		ids = append(ids, skill.ID)
	}
	assert.Equal(t, []string{
		"knowledge-graph-search",
		"document-retrieval",
		"agent-delegation",
	}, ids, "global card skills must be the static platform directory")
}

func TestGlobalAgentCard_RequiredFields(t *testing.T) {
	card := GlobalAgentCard()

	assert.NotEmpty(t, card.Name)
	assert.NotEmpty(t, card.Description)
	assert.NotEmpty(t, card.Version)
	assert.NotNil(t, card.Provider)
	assert.NotEmpty(t, card.Provider.Organization)
	assert.NotNil(t, card.SupportedInterfaces)
	assert.NotNil(t, card.DefaultInputModes)
	assert.NotNil(t, card.DefaultOutputModes)
	assert.NotNil(t, card.Skills)
}

func TestGlobalAgentCard_SingleHTTPJSONInterface(t *testing.T) {
	card := GlobalAgentCard()
	require.Len(t, card.SupportedInterfaces, 1)

	iface := card.SupportedInterfaces[0]
	assert.Equal(t, "HTTP+JSON", iface.ProtocolBinding)
	assert.Equal(t, "1.0", iface.ProtocolVersion)
	assert.Empty(t, iface.Tenant, "interfaces must not advertise a tenant")
}

func TestGlobalAgentCard_Capabilities(t *testing.T) {
	card := GlobalAgentCard()
	assert.True(t, card.Capabilities.Streaming)
	assert.True(t, card.Capabilities.ExtendedAgentCard)
}

func TestGlobalAgentCard_A2UIExtension(t *testing.T) {
	card := GlobalAgentCard()
	ext := findExtension(t, card, A2UIA2AExtensionURI)
	ids, ok := ext.Params["supportedCatalogIds"].([]string)
	require.True(t, ok, "supportedCatalogIds must be a string array")
	assert.Equal(t, []string{"memory-basic"}, ids)

	// No tenant data leaks through the extension params.
	j := mustJSON(t, card)
	assert.NotContains(t, j, "projectId")
	assert.NotContains(t, j, "orgId")
}

func TestGlobalAgentCard_AgentMetadataExtension(t *testing.T) {
	card := GlobalAgentCard()
	ext := findExtension(t, card, A2AAgentMetadataExtensionURI)

	assert.Equal(t, A2AAuthorName, ext.Params["authorName"])
	assert.Equal(t, A2AContactEmail, ext.Params["contactEmail"])

	// Gemini Enterprise ignores values that do not meet these requirements.
	author, ok := ext.Params["authorName"].(string)
	require.True(t, ok)
	assert.LessOrEqual(t, len(author), 256)
	assert.NotContains(t, strings.ToLower(author), "google", "Gemini Enterprise suppresses author names containing \"Google\"")

	email, ok := ext.Params["contactEmail"].(string)
	require.True(t, ok)
	assert.LessOrEqual(t, len(email), 256)
	assert.Contains(t, email, "@")
}

func TestGlobalAgentCard_CarriesDirectoryFields(t *testing.T) {
	card := GlobalAgentCard()

	// A registry renders the card itself as the listing, so the fields below must
	// be populated or the agent appears as a blank tile.
	assert.NotEmpty(t, card.DocumentationURL, "documentationUrl must be advertised")
	require.NotEmpty(t, card.Skills, "a gallery listing with no skills shows an empty agent")
	for _, skill := range card.Skills {
		assert.NotEmpty(t, skill.ID)
		assert.NotEmpty(t, skill.Name)
		assert.NotEmpty(t, skill.Description)
		assert.NotEmpty(t, skill.Tags, "skill %q must carry tags", skill.ID)
	}
}

func TestPlatformSkills_NotSharedMutableState(t *testing.T) {
	first := PlatformSkills()
	require.NotEmpty(t, first)
	first[0].Tags[0] = "mutated"
	assert.NotEqual(t, "mutated", PlatformSkills()[0].Tags[0], "PlatformSkills must return fresh slices")
}

func TestWithInterfaceOrigin_AdvertisesIconURL(t *testing.T) {
	c, _ := newA2AEchoContextNoAuth(http.MethodGet, "/.well-known/agent-card.json")

	// Production shape: the API host (APP_URL) serves A2A, the UI host
	// (WEB_UI_URL) serves /assets/*, so the icon must be anchored to the frontend
	// origin. Anchoring it to the interface origin 404s in production.
	h := &A2AHandler{
		appURL:      "https://api.example.com",
		frontendURL: "https://app.example.com",
	}
	card := h.withInterfaceOrigin(c, GlobalAgentCard())
	assert.Equal(t, "https://app.example.com"+a2aIconPath, card.IconURL)
	require.Len(t, card.SupportedInterfaces, 1)
	assert.Equal(t, "https://api.example.com", card.SupportedInterfaces[0].URL)

	// With no frontend origin configured the icon follows the interface origin, so
	// it is still absolute rather than empty.
	h = &A2AHandler{a2aOrigin: "https://a2a.example.com"}
	card = h.withInterfaceOrigin(c, GlobalAgentCard())
	assert.Equal(t, "https://a2a.example.com"+a2aIconPath, card.IconURL)
}

func findExtension(t *testing.T, card AgentCard, uri string) AgentExtension {
	t.Helper()
	for _, ext := range card.Capabilities.Extensions {
		if ext.URI == uri {
			return ext
		}
	}
	require.Failf(t, "extension not advertised", "card capabilities do not carry %s", uri)
	return AgentExtension{}
}

func TestAgentDefinitionToSkill_SlugID(t *testing.T) {
	def := &AgentDefinition{Name: "My Cool Agent"}
	skill := AgentDefinitionToSkill(def)
	assert.Equal(t, "my-cool-agent", skill.ID)
}

func TestAgentDefinitionToSkill_DescriptionPrefersACPConfig(t *testing.T) {
	desc := "definition description"
	def := &AgentDefinition{
		Name:        "Agent",
		Description: &desc,
		ACPConfig:   &ACPConfig{Description: "acp description", DisplayName: "Display"},
	}
	skill := AgentDefinitionToSkill(def)
	assert.Equal(t, "acp description", skill.Description)
	assert.Equal(t, "Display", skill.Name)
}

func TestAgentDefinitionToSkill_NonNilTags(t *testing.T) {
	def := &AgentDefinition{Name: "Agent"}
	skill := AgentDefinitionToSkill(def)
	assert.NotNil(t, skill.Tags, "tags must be non-nil (empty array is acceptable)")
	assert.Empty(t, skill.Tags)

	j := mustJSON(t, skill)
	assert.Contains(t, j, `"tags":[]`)
}

func TestAgentDefinitionToSkill_InputOutputModes(t *testing.T) {
	def := &AgentDefinition{
		Name:      "Agent",
		ACPConfig: &ACPConfig{InputModes: []string{"application/json"}, OutputModes: []string{"text/plain"}},
	}
	skill := AgentDefinitionToSkill(def)
	assert.Equal(t, []string{"application/json"}, skill.InputModes)
	assert.Equal(t, []string{"text/plain"}, skill.OutputModes)
}

func TestExtendedAgentCard_BearerSchemeNoOAuth2OIDC(t *testing.T) {
	schemes, requirements := bearerSecurityDeclaration()

	scheme, ok := schemes[A2ABearerSchemeName]
	require.True(t, ok)
	require.NotNil(t, scheme.HTTPAuth)
	assert.Equal(t, "Bearer", scheme.HTTPAuth.Scheme)
	assert.Equal(t, "emt", scheme.HTTPAuth.BearerFormat)

	// No OAuth2/OIDC scheme is declared.
	j := mustJSON(t, scheme)
	assert.Contains(t, j, `"httpAuthSecurityScheme"`)
	assert.NotContains(t, j, `"oauth2SecurityScheme"`)
	assert.NotContains(t, j, `"openIdConnectSecurityScheme"`)

	require.Len(t, requirements, 1)
	_, ok = requirements[0].Schemes[A2ABearerSchemeName]
	assert.True(t, ok)
}

func TestExtendedAgentCardFromSkills(t *testing.T) {
	skills := []AgentSkill{
		{ID: "skill-a", Name: "Skill A", Description: "desc", Tags: []string{}},
	}
	card := ExtendedAgentCardFromSkills(skills)

	assert.Equal(t, skills, card.Skills)
	assert.NotNil(t, card.SecuritySchemes)
	assert.NotNil(t, card.SecurityRequirements)
	assert.True(t, card.Capabilities.ExtendedAgentCard)
}

func TestExtendedAgentCardHandler_NoAuth_Returns401(t *testing.T) {
	h := newTestA2AHandler()
	c, _ := newA2AEchoContextNoAuth(http.MethodGet, "/extendedAgentCard")

	err := h.ExtendedAgentCardHandler(c)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)
}

func TestExtendedAgentCardHandler_NoProject_Returns400(t *testing.T) {
	h := newTestA2AHandler()
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/extendedAgentCard", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set(string(auth.UserContextKey), &auth.AuthUser{ID: "u", Email: "u@x.com", ProjectID: ""})

	err := h.ExtendedAgentCardHandler(c)
	require.Error(t, err)

	// A missing project selector is a distinct 400 PROJECT_REQUIRED, not the
	// generic INVALID_AGENT_RESPONSE (see #762).
	var a2aErr *A2AError
	require.ErrorAs(t, err, &a2aErr)
	assert.Equal(t, http.StatusBadRequest, a2aErr.Code.HTTPStatus())
	assert.Equal(t, A2AReasonProjectRequired, a2aErr.Reason)
}

func TestGlobalAgentCardHandler_ContentType(t *testing.T) {
	h := newTestA2AHandler()
	c, rec := newA2AEchoContextNoAuth(http.MethodGet, "/.well-known/agent-card.json")

	require.NoError(t, h.GlobalAgentCardHandler(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, A2AContentType, rec.Header().Get(echo.HeaderContentType))

	var card map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &card))
	assert.Equal(t, A2APlatformName, card["name"])
	assert.False(t, strings.Contains(rec.Body.String(), "projectId"))
}

func TestGlobalAgentCardHandler_InterfaceURLNonEmpty(t *testing.T) {
	h := newTestA2AHandler()
	c, rec := newA2AEchoContextNoAuth(http.MethodGet, "/.well-known/agent-card.json")

	require.NoError(t, h.GlobalAgentCardHandler(c))

	var card AgentCard
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &card))
	require.Len(t, card.SupportedInterfaces, 1)
	assert.NotEmpty(t, card.SupportedInterfaces[0].URL, "supportedInterfaces[0].url must not be empty")
	assert.False(t, strings.Contains(rec.Body.String(), `"url":""`))
}

func TestResolveInterfaceOrigin_ConfiguredOriginWins(t *testing.T) {
	h := &A2AHandler{a2aOrigin: "https://api.example.com"} // constructor trims trailing slash
	c, _ := newA2AEchoContextNoAuth(http.MethodGet, "/")

	assert.Equal(t, "https://api.example.com", h.resolveInterfaceOrigin(c))
}

func TestResolveInterfaceOrigin_DerivedFromRequest(t *testing.T) {
	h := newTestA2AHandler() // a2aOrigin == ""
	c, _ := newA2AEchoContextNoAuth(http.MethodGet, "/")

	origin := h.resolveInterfaceOrigin(c)
	assert.NotEmpty(t, origin)
	assert.True(t, strings.HasPrefix(origin, "http://"), "derived origin should be a valid scheme://host, got %q", origin)
}

func TestResolveInterfaceOrigin_AppURLWinsOverForwardedHeader(t *testing.T) {
	// A spoofed X-Forwarded-Host must not override the configured APP_URL.
	h := &A2AHandler{appURL: "https://app.emergent-company.ai"}
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Host", "attacker.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	assert.Equal(t, "https://app.emergent-company.ai", h.resolveInterfaceOrigin(c))
}

func TestResolveInterfaceOrigin_A2AOriginWinsOverAppURL(t *testing.T) {
	h := &A2AHandler{a2aOrigin: "https://api.example.com", appURL: "https://app.emergent-company.ai"}
	c, _ := newA2AEchoContextNoAuth(http.MethodGet, "/")

	assert.Equal(t, "https://api.example.com", h.resolveInterfaceOrigin(c))
}

func TestResolveInterfaceOrigin_ForwardedHeaderLastResort(t *testing.T) {
	// With neither config set, the request-derived origin (including forwarded
	// headers) is used as a last resort.
	h := &A2AHandler{}
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-Host", "proxy.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	assert.Equal(t, "https://proxy.example.com", h.resolveInterfaceOrigin(c))
}

func TestExtendedAgentCardHandler_InternalErrorDoesNotLeak(t *testing.T) {
	// newUUIDSyntaxRepository makes every DB query fail with a Postgres 22P02
	// syntax error, which the old code would have leaked into the envelope via
	// err.Error(). The fix returns a stable wire message and logs the cause.
	h := &A2AHandler{repo: newUUIDSyntaxRepository(t), log: slog.Default(), authorizeProject: allowAnyProject}
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/extendedAgentCard", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.Set(string(auth.UserContextKey), &auth.AuthUser{ID: "u", ProjectID: "proj-test-id"})

	require.NoError(t, h.ExtendedAgentCardHandler(c))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	body := rec.Body.String()
	assert.NotContains(t, body, "22P02", "internal SQLSTATE must not leak")
	assert.NotContains(t, body, "invalid input syntax", "internal driver detail must not leak")
	assert.Contains(t, body, "failed to build extended agent card")
}

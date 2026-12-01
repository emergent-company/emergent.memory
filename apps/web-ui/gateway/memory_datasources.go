package main

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
)

// --- data-source integrations (Data Source Integrations API) ---

// DSProvider is one entry of the data-source provider catalog
// (GET /api/data-source-integrations/providers).
type DSProvider struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Description string `json:"description"`
	SourceType  string `json:"sourceType"`
	// Vendor/VendorName identify the app vendor behind the provider (e.g.
	// "google"/"Google"). OAuth apps are vendor-level, so the credentials UI
	// labels them by vendor and shows the provider's Name as the data source.
	Vendor     string `json:"vendor"`
	VendorName string `json:"vendorName"`
	IconURL    string `json:"iconUrl,omitempty"`
	Available  bool   `json:"available"`
	// SelfRegistering marks a provider whose OAuth client registers itself via
	// RFC 7591 dynamic client registration at connect time (no admin-configured
	// app). The credentials UI skips such providers: there is no client
	// id/secret to manage, so a "Set up OAuth app" action would be misleading.
	SelfRegistering bool `json:"selfRegistering,omitempty"`
	// AuthMethods is the provider's advertised connect methods ("oauth" and/or
	// "credentials"). The chooser renders from it rather than a hard-coded list.
	AuthMethods []string `json:"authMethods,omitempty"`
	// Strategies is the provider's advertised org-selectable OAuth scope
	// strategies (e.g. ["drive.file","drive.readonly"]). The org OAuth-client
	// form renders its strategy control from it.
	Strategies []string `json:"strategies,omitempty"`
	// SchemaPack names the object-type pack the provider installs on connect,
	// so the Schema packs page can group it under Data Sources and link it to
	// the provider's installed sources.
	SchemaPack        string `json:"schemaPack,omitempty"`
	SchemaPackVersion string `json:"schemaPackVersion,omitempty"`
}

// DSProviderSupportsOAuth reports whether a provider advertises the oauth auth
// method.
func (p DSProvider) DSProviderSupportsOAuth() bool {
	return slices.Contains(p.AuthMethods, "oauth")
}

// DSProviderSupportsStrategy reports whether the provider advertises an
// org-selectable OAuth scope strategy.
func (p DSProvider) DSProviderSupportsStrategy(strategy string) bool {
	return slices.Contains(p.Strategies, strategy)
}

// DSProviderSupportsCredentials reports whether a provider advertises the
// credentials auth method.
func (p DSProvider) DSProviderSupportsCredentials() bool {
	return slices.Contains(p.AuthMethods, "credentials")
}

// DSProviderSupportsConfigOnly reports whether a provider advertises the config
// auth method — connecting with non-secret config only, and no credential
// fields.
func (p DSProvider) DSProviderSupportsConfigOnly() bool {
	return slices.Contains(p.AuthMethods, "config")
}

// DSProviderSelfRegistering reports whether a provider registers its own OAuth
// client (RFC 7591) at connect time. Such providers must not appear in the
// admin "OAuth app" management surface: there is no client id/secret to
// configure, so a "Set up OAuth app" action would be misleading.
func (p DSProvider) DSProviderSelfRegistering() bool {
	return p.SelfRegistering
}

// DSProviderSchema is a provider's JSON config schema
// (GET /api/data-source-integrations/providers/:providerType/schema). Properties
// are the raw schema objects, so the connect form can be rendered from the
// server's declared contract rather than a hard-coded field list.
type DSProviderSchema struct {
	Type       string         `json:"type"`
	Properties map[string]any `json:"properties"`
	Required   []string       `json:"required,omitempty"`
}

// DSWritePrincipal is one additional writer allowed on a source's objects under
// the exclusive write policy (#1701). User and agent principals name one
// identity; role names every project member holding that role; project means
// every member and agent.
type DSWritePrincipal struct {
	Kind        string  `json:"kind"`
	PrincipalID *string `json:"principalId,omitempty"`
	Role        string  `json:"role,omitempty"`
}

// DSIntegration is a data-source integration (GET /api/data-source-integrations).
// It carries no credential material — the server never returns it.
type DSIntegration struct {
	ID                  string  `json:"id"`
	ProjectID           string  `json:"projectId"`
	Name                string  `json:"name"`
	Description         *string `json:"description,omitempty"`
	ProviderType        string  `json:"providerType"`
	SourceType          string  `json:"sourceType"`
	SyncMode            string  `json:"syncMode"`
	SyncIntervalMinutes *int    `json:"syncIntervalMinutes,omitempty"`
	// WritePolicy is shared (the default) or exclusive: exclusive makes the
	// objects this source owns read-only to every writer but the source and its
	// listed principals. Work state (status/assignee) is never gated.
	WritePolicy string `json:"writePolicy"`
	// WritePrincipals lists the additional writers allowed under the exclusive
	// policy. Empty means the owning source only.
	WritePrincipals []DSWritePrincipal `json:"writePrincipals,omitempty"`
	// McpSlug is the immutable MCP tool-name segment for a source-backed server.
	McpSlug *string `json:"mcpSlug,omitempty"`
	// Config carries the non-secret config values (credential keys stripped) so
	// the edit UI can round-trip a source's persisted settings.
	Config map[string]any `json:"config,omitempty"`
	// CredentialID names the saved credential backing this source, when it was
	// connected with one. The saved credential's secret fields are never
	// returned — only this metadata id.
	CredentialID string `json:"credentialId,omitempty"`
	// OAuthAppID names the named OAuth app the source uses; empty means the
	// deployment default or automatic resolution.
	OAuthAppID   string `json:"oauthAppId,omitempty"`
	OAuthAppName string `json:"oauthAppName,omitempty"`
	// OAuthStrategy is the effective scope strategy the server resolved for this
	// source (project → org → provider default). Present on the single-source
	// read only; empty means the provider default applies.
	OAuthStrategy string `json:"oauthStrategy,omitempty"`
	// OAuthGrantedStrategy is the scope strategy the stored token was actually
	// granted at connect (resolved from the token response's granted scope).
	// Present on the single-source read only; empty for older sources connected
	// before this was persisted, or for custom/unrecognised scopes.
	OAuthGrantedStrategy string  `json:"oauthGrantedStrategy,omitempty"`
	LastSyncedAt         *string `json:"lastSyncedAt,omitempty"`
	NextSyncAt           *string `json:"nextSyncAt,omitempty"`
	Status               string  `json:"status"`
	ErrorMessage         *string `json:"errorMessage,omitempty"`
	ErrorCount           int     `json:"errorCount"`
	CreatedAt            string  `json:"createdAt"`
	UpdatedAt            string  `json:"updatedAt"`
}

// DSFolderTarget is one folder a Drive source syncs (the canonical
// `folders` config entry).
type DSFolderTarget struct {
	FolderID string `json:"folder_id"`
	Name     string `json:"name,omitempty"`
	DriveID  string `json:"drive_id,omitempty"`
}

// DSPickerSession is the short-lived Google Picker bootstrap returned by
// GET /api/data-source-integrations/:id/picker-session.
type DSPickerSession struct {
	AccessToken  string `json:"accessToken"`
	DeveloperKey string `json:"developerKey"`
	AppID        string `json:"appId"`
	Origin       string `json:"origin,omitempty"`
	ExpiresAt    string `json:"expiresAt,omitempty"`
}

// DSSyncJob is one sync job of a source. It mirrors the SDK SyncJob shape so the
// full progress contract (phase, message, item counts, trigger, timings) is
// available to the UI.
type DSSyncJob struct {
	ID              string  `json:"id"`
	IntegrationID   string  `json:"integrationId"`
	Status          string  `json:"status"`
	TotalItems      int     `json:"totalItems"`
	ProcessedItems  int     `json:"processedItems"`
	SuccessfulItems int     `json:"successfulItems"`
	FailedItems     int     `json:"failedItems"`
	SkippedItems    int     `json:"skippedItems"`
	CurrentPhase    *string `json:"currentPhase,omitempty"`
	StatusMessage   *string `json:"statusMessage,omitempty"`
	ErrorMessage    *string `json:"errorMessage,omitempty"`
	TriggerType     string  `json:"triggerType"`
	RetryCount      int     `json:"retryCount"`
	MaxRetries      int     `json:"maxRetries"`
	CreatedAt       string  `json:"createdAt"`
	StartedAt       *string `json:"startedAt,omitempty"`
	CompletedAt     *string `json:"completedAt,omitempty"`
}

// DSListSyncJobsResponse is the sync-jobs list envelope.
type DSListSyncJobsResponse struct {
	Items []DSSyncJob `json:"items"`
	Total int         `json:"total"`
}

// DSSourceType is a document count grouped by source type.
type DSSourceType struct {
	SourceType    string `json:"sourceType"`
	DocumentCount int    `json:"documentCount"`
}

// DSTestConnectionResponse is the result of a config or connection test.
type DSTestConnectionResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// DSTriggerSyncResponse is the result of a manual sync trigger.
type DSTriggerSyncResponse struct {
	Success bool    `json:"success"`
	Message string  `json:"message"`
	JobID   *string `json:"jobId,omitempty"`
}

// DSCancelSyncJobResponse is the result of cancelling a sync job.
type DSCancelSyncJobResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// DSCreateIntegrationRequest is the create body. Credentials travel inside
// Config (client_id/client_secret/refresh_token) and are stripped + encrypted by
// the server before persistence.
type DSCreateIntegrationRequest struct {
	Name                string         `json:"name"`
	Description         *string        `json:"description,omitempty"`
	ProviderType        string         `json:"providerType"`
	SourceType          string         `json:"sourceType"`
	Config              map[string]any `json:"config"`
	SyncMode            *string        `json:"syncMode,omitempty"`
	SyncIntervalMinutes *int           `json:"syncIntervalMinutes,omitempty"`
	// CredentialID references a project-scoped saved credential instead of
	// carrying secret material in Config.
	CredentialID string `json:"credentialId,omitempty"`
	// OAuthAppID selects a named OAuth app; empty uses automatic resolution.
	OAuthAppID string `json:"oauthAppId,omitempty"`
}

// DSUpdateIntegrationRequest is the partial update body. Omitted fields are left
// unchanged by the server; Config is only sent when the form supplied it.
type DSUpdateIntegrationRequest struct {
	Name                *string        `json:"name,omitempty"`
	Description         *string        `json:"description,omitempty"`
	Config              map[string]any `json:"config,omitempty"`
	SyncMode            *string        `json:"syncMode,omitempty"`
	SyncIntervalMinutes *int           `json:"syncIntervalMinutes,omitempty"`
	// WritePolicy switches the source between shared and exclusive ownership of
	// the objects it owns.
	WritePolicy *string `json:"writePolicy,omitempty"`
	// WritePrincipals replaces the principal list when non-nil; an empty list
	// clears it. Nil leaves the stored list untouched.
	WritePrincipals *[]DSWritePrincipal `json:"writePrincipals,omitempty"`
	// CredentialID switches the source to another saved credential.
	CredentialID string `json:"credentialId,omitempty"`
	// OAuthAppID switches the source to another named OAuth app; nil leaves the
	// selection unchanged and an empty string clears it.
	OAuthAppID *string `json:"oauthAppId,omitempty"`
}

// DSTestConfigRequest tests an unsaved provider config.
type DSTestConfigRequest struct {
	ProviderType string         `json:"providerType"`
	Config       map[string]any `json:"config"`
	// CredentialID is the saved credential to test with, when the form selected
	// one instead of supplying inline credential fields.
	CredentialID string `json:"credentialId,omitempty"`
}

// DSSavedCredential is a project-scoped saved data-source credential. Only
// metadata travels: the server never returns the credential's secret fields.
type DSSavedCredential struct {
	ID           string `json:"id"`
	ProviderType string `json:"providerType"`
	Name         string `json:"name"`
	UsedByCount  int    `json:"usedByCount"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
}

// DSSavedCredentialRequest is the create body for a saved credential.
// Credentials holds the provider's write-only fields (e.g. access_token).
type DSSavedCredentialRequest struct {
	ProviderType string         `json:"providerType"`
	Name         string         `json:"name"`
	Credentials  map[string]any `json:"credentials"`
}

// DSSavedCredentialUpdateRequest is the update body. An empty Credentials map
// leaves the stored secret material unchanged.
type DSSavedCredentialUpdateRequest struct {
	Name        string         `json:"name"`
	Credentials map[string]any `json:"credentials,omitempty"`
}

// DSOAuthAuthorizeResponse is the provider authorization URL returned by the
// server's OAuth authorize endpoint (GET .../providers/:type/oauth/authorize).
type DSOAuthAuthorizeResponse struct {
	AuthorizeURL string `json:"authorizeUrl"`
}

// DSOAuthClientConfig is an org- or project-scoped OAuth client config. The
// client secret is write-only: the server never returns it, so this shape
// carries none. RedirectURI and JavascriptOrigin are the deployment's resolved
// callback/JS-origin values the settings UI shows for the Google Cloud Console
// setup steps.
type DSOAuthClientConfig struct {
	ProviderType     string   `json:"providerType"`
	ClientID         string   `json:"clientId"`
	RedirectURI      string   `json:"redirectUri,omitempty"`
	JavascriptOrigin string   `json:"javascriptOrigin,omitempty"`
	Scopes           []string `json:"scopes,omitempty"`
	Strategy         string   `json:"strategy,omitempty"`
	// Config carries non-secret provider settings (e.g. the Google Picker
	// developer key and app id). Credential material never lives here.
	Config     map[string]any `json:"config,omitempty"`
	Configured bool           `json:"configured"`
	CreatedAt  string         `json:"createdAt"`
	UpdatedAt  string         `json:"updatedAt"`
}

// DSSetOAuthClientRequest is the write shape for an org OAuth client config. On
// an update an empty ClientSecret preserves the stored secret.
type DSSetOAuthClientRequest struct {
	ClientID     string   `json:"clientId"`
	ClientSecret string   `json:"clientSecret,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	Strategy     string   `json:"strategy,omitempty"`
	// Config carries non-secret provider settings (e.g. the Google Picker
	// developer key and app id). Never secret material.
	Config map[string]any `json:"config,omitempty"`
}

// DSOAuthCredentialSource describes one scope's OAuth app for a provider. The
// client id is not a secret; the client secret is never returned.
type DSOAuthCredentialSource struct {
	Configured bool   `json:"configured"`
	ClientID   string `json:"clientId,omitempty"`
	UpdatedAt  string `json:"updatedAt,omitempty"`
}

// DSOAuthCredentialDescription is the member-readable credential card for one
// OAuth-capable provider: the apps at each scope and the scope that wins.
type DSOAuthCredentialDescription struct {
	ProviderType  string                  `json:"providerType"`
	Project       DSOAuthCredentialSource `json:"project"`
	Organization  DSOAuthCredentialSource `json:"organization"`
	Deployment    DSOAuthCredentialSource `json:"deployment"`
	ResolvedScope string                  `json:"resolvedScope"`
}

// ListDSCredentials lists the OAuth apps available to the active project across
// the project, organization, and deployment scopes (GET
// /api/data-source-integrations/credentials). Secrets are never returned.
func (m *MemoryClient) ListDSCredentials(ctx context.Context) ([]DSOAuthCredentialDescription, error) {
	var out struct {
		Items []DSOAuthCredentialDescription `json:"items"`
	}
	if err := m.doH(ctx, http.MethodGet, "/api/data-source-integrations/credentials", nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// ListSavedDSCredentials lists the project's saved credentials, optionally
// narrowed to one provider (GET
// /api/data-source-integrations/credentials/saved). The response is metadata
// only: names, usage counts, timestamps.
func (m *MemoryClient) ListSavedDSCredentials(ctx context.Context, providerType string) ([]DSSavedCredential, error) {
	path := "/api/data-source-integrations/credentials/saved"
	if providerType != "" {
		path += "?providerType=" + url.QueryEscape(providerType)
	}
	var out struct {
		Items []DSSavedCredential `json:"items"`
	}
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// CreateSavedDSCredential stores a new project-scoped credential (POST
// /api/data-source-integrations/credentials/saved). The secret fields are
// write-only.
func (m *MemoryClient) CreateSavedDSCredential(ctx context.Context, req *DSSavedCredentialRequest) (*DSSavedCredential, error) {
	var out DSSavedCredential
	if err := m.doH(ctx, http.MethodPost, "/api/data-source-integrations/credentials/saved", req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateSavedDSCredential renames a saved credential and optionally replaces its
// secret fields (PATCH /api/data-source-integrations/credentials/saved/:id). An
// omitted Credentials map keeps the stored secret.
func (m *MemoryClient) UpdateSavedDSCredential(ctx context.Context, id string, req *DSSavedCredentialUpdateRequest) (*DSSavedCredential, error) {
	var out DSSavedCredential
	path := "/api/data-source-integrations/credentials/saved/" + url.PathEscape(id)
	if err := m.doH(ctx, http.MethodPatch, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteSavedDSCredential removes a saved credential (DELETE
// /api/data-source-integrations/credentials/saved/:id). The server answers 409
// when a source still uses it.
func (m *MemoryClient) DeleteSavedDSCredential(ctx context.Context, id string) error {
	path := "/api/data-source-integrations/credentials/saved/" + url.PathEscape(id)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

// DSResource is a selectable sync target for a source (a Drive folder or a
// GitHub repository) returned by the provider's resource listing.
type DSResource struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
}

// ListDSProviderResources lists a provider's selectable sync targets from an
// unsaved config (POST /api/data-source-integrations/resources). credentialID
// names the saved credential to list with, when the form selected one; an
// inline credential inside config is never persisted. truncated mirrors the
// backend's X-Resources-Truncated header, the same convention as ListDSResources.
func (m *MemoryClient) ListDSProviderResources(ctx context.Context, providerType string, config map[string]any, credentialID string) ([]DSResource, bool, error) {
	var out []DSResource
	body := map[string]any{"providerType": providerType, "config": config}
	if credentialID != "" {
		body["credentialId"] = credentialID
	}
	hdr, err := m.doHResp(ctx, http.MethodPost, "/api/data-source-integrations/resources", body, m.documentHeaders(ctx), &out)
	if err != nil {
		return nil, false, err
	}
	return out, hdr.Get("X-Resources-Truncated") == "true", nil
}

// ListDSProviderRefs lists the refs (branches and tags) of the resource named in
// an unsaved config (POST /api/data-source-integrations/refs).
func (m *MemoryClient) ListDSProviderRefs(ctx context.Context, providerType string, config map[string]any, credentialID string) ([]DSResource, bool, error) {
	var out []DSResource
	body := map[string]any{"providerType": providerType, "config": config}
	if credentialID != "" {
		body["credentialId"] = credentialID
	}
	hdr, err := m.doHResp(ctx, http.MethodPost, "/api/data-source-integrations/refs", body, m.documentHeaders(ctx), &out)
	if err != nil {
		return nil, false, err
	}
	return out, hdr.Get("X-Resources-Truncated") == "true", nil
}

// ListDSProviders returns the available data-source providers.
func (m *MemoryClient) ListDSProviders(ctx context.Context) ([]DSProvider, error) {
	var out []DSProvider
	if err := m.doH(ctx, http.MethodGet, "/api/data-source-integrations/providers", nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// StartDSOAuth starts an OAuth connect for a provider: it builds the provider
// authorization URL (state + PKCE) server-side and returns it. config is the
// intended (non-secret) source config; scopes optionally overrides the default.
// A non-empty reconnectSourceID re-runs consent for that existing source, whose
// grant the callback replaces in place instead of creating another source.
func (m *MemoryClient) StartDSOAuth(ctx context.Context, providerType string, config map[string]any, scopes []string, oauthAppID, reconnectSourceID string) (*DSOAuthAuthorizeResponse, error) {
	path := "/api/data-source-integrations/providers/" + url.PathEscape(providerType) + "/oauth/authorize"
	var body any
	if len(config) > 0 || len(scopes) > 0 || oauthAppID != "" || reconnectSourceID != "" {
		payload := map[string]any{"config": config, "scopes": scopes}
		if oauthAppID != "" {
			payload["oauthAppId"] = oauthAppID
		}
		if reconnectSourceID != "" {
			payload["reconnectSourceId"] = reconnectSourceID
		}
		body = payload
	}
	var out DSOAuthAuthorizeResponse
	if err := m.doH(ctx, http.MethodGet, path, body, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListDSOAuthClients lists an org's configured OAuth clients (GET
// /api/orgs/:orgId/data-source-integrations/oauth-clients). Secrets are redacted.
func (m *MemoryClient) ListDSOAuthClients(ctx context.Context, orgID string) ([]DSOAuthClientConfig, error) {
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-clients"
	var out []DSOAuthClientConfig
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetDSOAuthClient returns an org's OAuth client for a provider. An unconfigured
// provider returns configured=false rather than an error.
func (m *MemoryClient) GetDSOAuthClient(ctx context.Context, orgID, providerType string) (*DSOAuthClientConfig, error) {
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-clients/" + url.PathEscape(providerType)
	var out DSOAuthClientConfig
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpsertDSOAuthClient creates or replaces an org's OAuth client for a provider
// (PUT; secret write-only).
func (m *MemoryClient) UpsertDSOAuthClient(ctx context.Context, orgID, providerType string, req *DSSetOAuthClientRequest) (*DSOAuthClientConfig, error) {
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-clients/" + url.PathEscape(providerType)
	var out DSOAuthClientConfig
	if err := m.doH(ctx, http.MethodPut, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteDSOAuthClient removes an org's OAuth client for a provider (DELETE).
func (m *MemoryClient) DeleteDSOAuthClient(ctx context.Context, orgID, providerType string) error {
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-clients/" + url.PathEscape(providerType)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

// ListProjectDSOAuthClients lists a project's configured OAuth clients (GET
// /api/projects/:projectId/data-source-integrations/oauth-clients). Secrets are
// redacted.
func (m *MemoryClient) ListProjectDSOAuthClients(ctx context.Context, projectID string) ([]DSOAuthClientConfig, error) {
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-clients"
	var out []DSOAuthClientConfig
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetProjectDSOAuthClient returns a project's OAuth client for a provider. An
// unconfigured provider returns configured=false rather than an error.
func (m *MemoryClient) GetProjectDSOAuthClient(ctx context.Context, projectID, providerType string) (*DSOAuthClientConfig, error) {
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-clients/" + url.PathEscape(providerType)
	var out DSOAuthClientConfig
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpsertProjectDSOAuthClient creates or replaces a project's OAuth client for a
// provider (PUT; secret write-only).
func (m *MemoryClient) UpsertProjectDSOAuthClient(ctx context.Context, projectID, providerType string, req *DSSetOAuthClientRequest) (*DSOAuthClientConfig, error) {
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-clients/" + url.PathEscape(providerType)
	var out DSOAuthClientConfig
	if err := m.doH(ctx, http.MethodPut, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteProjectDSOAuthClient removes a project's OAuth client for a provider
// (DELETE).
func (m *MemoryClient) DeleteProjectDSOAuthClient(ctx context.Context, projectID, providerType string) error {
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-clients/" + url.PathEscape(providerType)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

// ListDSResources lists a source's selectable sync resources (folders /
// repositories). Providers without a listing (e.g. github today) surface an
// error the UI renders as "selection unavailable". query is an optional name
// filter threaded to the backend as the `q` parameter; truncated mirrors the
// backend's X-Resources-Truncated header and is true only when the listing was
// capped.
func (m *MemoryClient) ListDSResources(ctx context.Context, id, query string) ([]DSResource, bool, error) {
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/resources"
	if query != "" {
		path += "?q=" + url.QueryEscape(query)
	}
	var out []DSResource
	hdr, err := m.doHResp(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out)
	if err != nil {
		return nil, false, err
	}
	return out, hdr.Get("X-Resources-Truncated") == "true", nil
}

// GetDSProviderSchema returns a provider's config schema.
func (m *MemoryClient) GetDSProviderSchema(ctx context.Context, providerType string) (*DSProviderSchema, error) {
	var out DSProviderSchema
	path := "/api/data-source-integrations/providers/" + url.PathEscape(providerType) + "/schema"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListDSSourceTypes returns document counts grouped by source type.
func (m *MemoryClient) ListDSSourceTypes(ctx context.Context) ([]DSSourceType, error) {
	var out []DSSourceType
	if err := m.doH(ctx, http.MethodGet, "/api/data-source-integrations/source-types", nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// TestDSConfig tests an unsaved provider config (POST
// /api/data-source-integrations/test-config).
func (m *MemoryClient) TestDSConfig(ctx context.Context, req *DSTestConfigRequest) (*DSTestConnectionResponse, error) {
	var out DSTestConnectionResponse
	if err := m.doH(ctx, http.MethodPost, "/api/data-source-integrations/test-config", req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TestDSConnection tests an existing source's stored credentials (POST
// /api/data-source-integrations/:id/test-connection).
func (m *MemoryClient) TestDSConnection(ctx context.Context, id string) (*DSTestConnectionResponse, error) {
	var out DSTestConnectionResponse
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/test-connection"
	if err := m.doH(ctx, http.MethodPost, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListDSIntegrations lists the project's data sources.
func (m *MemoryClient) ListDSIntegrations(ctx context.Context) ([]DSIntegration, error) {
	var out []DSIntegration
	if err := m.doH(ctx, http.MethodGet, "/api/data-source-integrations", nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetDSIntegration fetches one data source by id.
func (m *MemoryClient) GetDSIntegration(ctx context.Context, id string) (*DSIntegration, error) {
	var out DSIntegration
	if err := m.doH(ctx, http.MethodGet, "/api/data-source-integrations/"+url.PathEscape(id), nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateDSIntegration creates a data source.
func (m *MemoryClient) CreateDSIntegration(ctx context.Context, req *DSCreateIntegrationRequest) (*DSIntegration, error) {
	var out DSIntegration
	if err := m.doH(ctx, http.MethodPost, "/api/data-source-integrations", req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateDSIntegration applies a partial update to a data source (PATCH).
func (m *MemoryClient) UpdateDSIntegration(ctx context.Context, id string, req *DSUpdateIntegrationRequest) (*DSIntegration, error) {
	var out DSIntegration
	path := "/api/data-source-integrations/" + url.PathEscape(id)
	if err := m.doH(ctx, http.MethodPatch, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetDSPickerSession mints a short-lived provider resource-picker credential for
// a source (GET /api/data-source-integrations/:id/picker-session). The response
// carries an access token, so it must never be cached or logged.
func (m *MemoryClient) GetDSPickerSession(ctx context.Context, id string) (*DSPickerSession, error) {
	var out DSPickerSession
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/picker-session"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetDSSyncTargets replaces a source's sync targets with the picked folder ids
// (PUT /api/data-source-integrations/:id/sync-targets). The server resolves the
// authoritative names and shared-drive ids.
func (m *MemoryClient) SetDSSyncTargets(ctx context.Context, id string, folderIDs []string) (*DSIntegration, error) {
	var out DSIntegration
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/sync-targets"
	body := map[string]any{"folderIds": folderIDs}
	if err := m.doH(ctx, http.MethodPut, path, body, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SaveDSResource persists a chosen sync resource onto a source's config. It is a
// thin convenience wrapper over UpdateDSIntegration (PATCH
// /api/data-source-integrations/:id), which owns the config merge semantics.
func (m *MemoryClient) SaveDSResource(ctx context.Context, id string, cfg map[string]any) (*DSIntegration, error) {
	return m.UpdateDSIntegration(ctx, id, &DSUpdateIntegrationRequest{Config: cfg})
}

// DeleteDSIntegration deletes a data source.
func (m *MemoryClient) DeleteDSIntegration(ctx context.Context, id string) error {
	path := "/api/data-source-integrations/" + url.PathEscape(id)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

// TriggerDSSync admits a manual sync job for a source. When a job is already
// active the server returns it in the response rather than erroring.
func (m *MemoryClient) TriggerDSSync(ctx context.Context, id string) (*DSTriggerSyncResponse, error) {
	var out DSTriggerSyncResponse
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/sync"
	if err := m.doH(ctx, http.MethodPost, path, map[string]any{}, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListDSSyncJobs lists one page of a source's sync jobs (optionally filtered by
// status). limit/offset are only sent when set; otherwise the server's bounded
// default applies. The response Total is the source's full job count.
func (m *MemoryClient) ListDSSyncJobs(ctx context.Context, id, status string, limit, offset int) (*DSListSyncJobsResponse, error) {
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/sync-jobs"
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out DSListSyncJobsResponse
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetLatestDSSyncJob returns a source's most recent sync job, or nil when it has
// never synced (the server returns JSON null).
func (m *MemoryClient) GetLatestDSSyncJob(ctx context.Context, id string) (*DSSyncJob, error) {
	var out *DSSyncJob
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/sync-jobs/latest"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetDSSyncJob fetches one sync job of a source.
func (m *MemoryClient) GetDSSyncJob(ctx context.Context, id, jobID string) (*DSSyncJob, error) {
	var out DSSyncJob
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/sync-jobs/" + url.PathEscape(jobID)
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CancelDSSyncJob cancels an active sync job.
func (m *MemoryClient) CancelDSSyncJob(ctx context.Context, id, jobID string) (*DSCancelSyncJobResponse, error) {
	var out DSCancelSyncJobResponse
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/sync-jobs/" + url.PathEscape(jobID) + "/cancel"
	if err := m.doH(ctx, http.MethodPost, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- document version history ---

// DocumentVersion is one version of a document
// (GET /api/documents/:id/versions), ordered by version number.
type DocumentVersion struct {
	ID               string  `json:"id"`
	CanonicalID      string  `json:"canonicalId"`
	Version          int     `json:"version"`
	SupersedesID     *string `json:"supersedesId,omitempty"`
	SourceStatus     string  `json:"sourceStatus,omitempty"`
	SourceRevisionID *string `json:"sourceRevisionId,omitempty"`
	SourceDeletedAt  *string `json:"sourceDeletedAt,omitempty"`
	CreatedAt        string  `json:"createdAt"`
	// ExtractionJob counts + last extraction time (per-version extraction
	// provenance). Absent for versions the server has no extraction record for.
	ExtractionJobs   int     `json:"extractionJobs"`
	ObjectsCreated   int     `json:"objectsCreated"`
	LastExtractionAt *string `json:"lastExtractionAt,omitempty"`
}

// ListDocumentVersions returns a document's full version history.
func (m *MemoryClient) ListDocumentVersions(ctx context.Context, documentID string) ([]DocumentVersion, error) {
	var out struct {
		Versions []DocumentVersion `json:"versions"`
	}
	path := "/api/documents/" + url.PathEscape(documentID) + "/versions"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out.Versions, nil
}

// PreviewDSFilter validates an unsaved provider filter and returns the compiled
// query. Used by the Gmail connect form before starting OAuth.
func (m *MemoryClient) PreviewDSFilter(ctx context.Context, providerType string, config map[string]any) (string, error) {
	path := "/api/data-source-integrations/providers/" + url.PathEscape(providerType) + "/filter-preview"
	var out struct {
		Query string `json:"query"`
	}
	if err := m.doH(ctx, http.MethodPost, path, map[string]any{"providerType": providerType, "config": config}, m.documentHeaders(ctx), &out); err != nil {
		return "", err
	}
	return out.Query, nil
}

// DSScopeRequest is a partial source-scope change.
type DSScopeRequest struct {
	Filter               map[string]any `json:"filter,omitempty"`
	ObjectTypes          []string       `json:"objectTypes,omitempty"`
	MCPWriteToolsEnabled *bool          `json:"mcpWriteToolsEnabled,omitempty"`
	// Since and LabelIDs are the legacy per-source scope keys; they are part of
	// the scope contract and travel with it.
	Since    *string  `json:"since,omitempty"`
	LabelIDs []string `json:"labelIds,omitempty"`
}

// DSScopePreview is the API's scope preview/update result.
type DSScopePreview struct {
	CompiledQuery string         `json:"compiledQuery"`
	PreviewHash   string         `json:"previewHash"`
	BaseScopeHash string         `json:"baseScopeHash"`
	Changed       bool           `json:"changed"`
	Proposed      DSScopeRequest `json:"proposed"`
}

// PreviewDSScope validates a proposed source scope.
func (m *MemoryClient) PreviewDSScope(ctx context.Context, id string, req *DSScopeRequest) (*DSScopePreview, error) {
	var out DSScopePreview
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/scope/preview"
	if err := m.doH(ctx, http.MethodPost, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateDSScope applies a hash-guarded source scope change.
func (m *MemoryClient) UpdateDSScope(ctx context.Context, id string, req *DSScopeRequest, previewHash, baseScopeHash string) (*DSScopePreview, error) {
	body := map[string]any{
		"filter": req.Filter, "objectTypes": req.ObjectTypes,
		"previewHash": previewHash, "baseScopeHash": baseScopeHash,
	}
	if req.MCPWriteToolsEnabled != nil {
		body["mcpWriteToolsEnabled"] = *req.MCPWriteToolsEnabled
	}
	if req.Since != nil {
		body["since"] = *req.Since
	}
	if req.LabelIDs != nil {
		body["labelIds"] = req.LabelIDs
	}
	var out DSScopePreview
	path := "/api/data-source-integrations/" + url.PathEscape(id) + "/scope"
	if err := m.doH(ctx, http.MethodPatch, path, body, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DSOAuthProviderConfig is one provider's scope configuration inside a named
// vendor-level OAuth app.
type DSOAuthProviderConfig struct {
	Scopes   []string `json:"scopes,omitempty"`
	Strategy string   `json:"strategy,omitempty"`
}

// DSOAuthApp is a named, vendor-level OAuth app. The client secret is never
// returned; redirect URIs are the deployment's resolved callback values.
type DSOAuthApp struct {
	ID               string                           `json:"id"`
	Scope            string                           `json:"scope"`
	Vendor           string                           `json:"vendor"`
	VendorName       string                           `json:"vendorName"`
	Name             string                           `json:"name"`
	ClientID         string                           `json:"clientId"`
	RedirectURIs     map[string]string                `json:"redirectUris,omitempty"`
	JavascriptOrigin string                           `json:"javascriptOrigin,omitempty"`
	ProviderConfigs  map[string]DSOAuthProviderConfig `json:"providerConfigs,omitempty"`
	Config           map[string]any                   `json:"config,omitempty"`
	Configured       bool                             `json:"configured"`
	UsedBy           int                              `json:"usedBy"`
	CreatedAt        string                           `json:"createdAt"`
	UpdatedAt        string                           `json:"updatedAt"`
}

// DSCreateOAuthAppRequest is the write body for a named OAuth app.
type DSCreateOAuthAppRequest struct {
	Name            string                           `json:"name"`
	Vendor          string                           `json:"vendor"`
	ClientID        string                           `json:"clientId"`
	ClientSecret    string                           `json:"clientSecret"`
	ProviderConfigs map[string]DSOAuthProviderConfig `json:"providerConfigs,omitempty"`
	Config          map[string]any                   `json:"config,omitempty"`
}

// DSUpdateOAuthAppRequest is the partial-update body.
type DSUpdateOAuthAppRequest struct {
	Name            *string                          `json:"name,omitempty"`
	ClientID        *string                          `json:"clientId,omitempty"`
	ClientSecret    string                           `json:"clientSecret,omitempty"`
	ProviderConfigs map[string]DSOAuthProviderConfig `json:"providerConfigs,omitempty"`
	Config          map[string]any                   `json:"config,omitempty"`
}

func (m *MemoryClient) ListOrgDSOAuthApps(ctx context.Context, orgID string) ([]DSOAuthApp, error) {
	var out []DSOAuthApp
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-apps"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *MemoryClient) CreateOrgDSOAuthApp(ctx context.Context, orgID string, req *DSCreateOAuthAppRequest) (*DSOAuthApp, error) {
	var out DSOAuthApp
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-apps"
	if err := m.doH(ctx, http.MethodPost, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) GetOrgDSOAuthApp(ctx context.Context, orgID, appID string) (*DSOAuthApp, error) {
	var out DSOAuthApp
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-apps/" + url.PathEscape(appID)
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) UpdateOrgDSOAuthApp(ctx context.Context, orgID, appID string, req *DSUpdateOAuthAppRequest) (*DSOAuthApp, error) {
	var out DSOAuthApp
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-apps/" + url.PathEscape(appID)
	if err := m.doH(ctx, http.MethodPut, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) DeleteOrgDSOAuthApp(ctx context.Context, orgID, appID string) error {
	path := "/api/orgs/" + url.PathEscape(orgID) + "/data-source-integrations/oauth-apps/" + url.PathEscape(appID)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

func (m *MemoryClient) ListProjectDSOAuthApps(ctx context.Context, projectID string) ([]DSOAuthApp, error) {
	var out []DSOAuthApp
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-apps"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *MemoryClient) CreateProjectDSOAuthApp(ctx context.Context, projectID string, req *DSCreateOAuthAppRequest) (*DSOAuthApp, error) {
	var out DSOAuthApp
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-apps"
	if err := m.doH(ctx, http.MethodPost, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) GetProjectDSOAuthApp(ctx context.Context, projectID, appID string) (*DSOAuthApp, error) {
	var out DSOAuthApp
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-apps/" + url.PathEscape(appID)
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) UpdateProjectDSOAuthApp(ctx context.Context, projectID, appID string, req *DSUpdateOAuthAppRequest) (*DSOAuthApp, error) {
	var out DSOAuthApp
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-apps/" + url.PathEscape(appID)
	if err := m.doH(ctx, http.MethodPut, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) DeleteProjectDSOAuthApp(ctx context.Context, projectID, appID string) error {
	path := "/api/projects/" + url.PathEscape(projectID) + "/data-source-integrations/oauth-apps/" + url.PathEscape(appID)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

// --- org source Apps (GitHub App credentials) ---

// SourceApp is an org-scoped provider App credential
// (GET /api/orgs/:orgId/source-apps). The App's private key and webhook secret
// are sealed server-side and never returned, so this shape carries none.
type SourceApp struct {
	ID         string `json:"id"`
	OrgID      string `json:"orgId"`
	ProjectID  string `json:"projectId,omitempty"`
	Provider   string `json:"provider"`
	AppID      int64  `json:"appId"`
	Slug       string `json:"slug"`
	WebhookKey string `json:"webhookKey"`
	CreatedAt  string `json:"createdAt"`
	UpdatedAt  string `json:"updatedAt"`
}

// DSSourceAppRequest is the register body for an org source App.
type DSSourceAppRequest struct {
	Provider string `json:"provider"`
	// WebhookKey pins the delivery key before the App is registered (manifest wizard).
	WebhookKey string `json:"webhookKey,omitempty"`
	// Scope is "org" (org-wide, org admin) or "project" (project-owned, project
	// admin). The org route ignores it.
	Scope         string `json:"scope,omitempty"`
	AppID         int64  `json:"appId"`
	Slug          string `json:"slug"`
	PrivateKey    string `json:"privateKey"`
	WebhookSecret string `json:"webhookSecret"`
}

// DSSourceAppUpdateRequest is the PATCH body for an org source App. The provider
// and App id are absent: they are the binding identity and stay immutable. Blank
// secrets are omitted, so the server keeps the stored ciphertext.
type DSSourceAppUpdateRequest struct {
	Slug          string `json:"slug"`
	PrivateKey    string `json:"privateKey,omitempty"`
	WebhookSecret string `json:"webhookSecret,omitempty"`
}

// DSSourceTrigger is one source event → agent binding
// (GET /api/data-source-integrations/:id/triggers).
type DSSourceTrigger struct {
	ID          string         `json:"id"`
	ProjectID   string         `json:"projectId"`
	SourceID    string         `json:"sourceId"`
	EventType   string         `json:"eventType"`
	AgentID     string         `json:"agentId"`
	Queue       string         `json:"queue"`
	EventFilter map[string]any `json:"eventFilter,omitempty"`
	Enabled     bool           `json:"enabled"`
	CreatedAt   string         `json:"createdAt"`
	UpdatedAt   string         `json:"updatedAt"`

	// AgentName is the server-resolved display name of the bound runtime agent.
	// The picker lists agent definitions but the binding stores a kb.agents id,
	// so the name comes from the API rather than from the picker's list (#727).
	AgentName string `json:"agentName,omitempty"`
}

// DSSourceTriggerRequest is the create/PATCH body. Every field is omitted when
// empty, so a toggle sends only enabled and leaves the binding's other columns
// untouched (PATCH is partial on the server).
type DSSourceTriggerRequest struct {
	EventType   string         `json:"eventType,omitempty"`
	AgentID     string         `json:"agentId,omitempty"`
	Queue       string         `json:"queue,omitempty"`
	EventFilter map[string]any `json:"eventFilter,omitempty"`
	Invocation  map[string]any `json:"invocation,omitempty"`
	Enabled     *bool          `json:"enabled,omitempty"`
}

func (m *MemoryClient) ListOrgSourceApps(ctx context.Context, orgID string) ([]SourceApp, error) {
	var out []SourceApp
	path := "/api/orgs/" + url.PathEscape(orgID) + "/source-apps"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *MemoryClient) CreateOrgSourceApp(ctx context.Context, orgID string, req *DSSourceAppRequest) (*SourceApp, error) {
	var out SourceApp
	path := "/api/orgs/" + url.PathEscape(orgID) + "/source-apps"
	if err := m.doH(ctx, http.MethodPost, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) DeleteOrgSourceApp(ctx context.Context, orgID, appID string) error {
	path := "/api/orgs/" + url.PathEscape(orgID) + "/source-apps/" + url.PathEscape(appID)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

func (m *MemoryClient) UpdateOrgSourceApp(ctx context.Context, orgID, appID string, req *DSSourceAppUpdateRequest) (*SourceApp, error) {
	var out SourceApp
	path := "/api/orgs/" + url.PathEscape(orgID) + "/source-apps/" + url.PathEscape(appID)
	if err := m.doH(ctx, http.MethodPatch, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SourceWorkflowReviewer is one review lane on a source workflow.
type SourceWorkflowReviewer struct {
	Lane  string `json:"lane"`
	Agent string `json:"agent"`
}

type SourceWorkflowConfig struct {
	Reviewers []SourceWorkflowReviewer `json:"reviewers"`
}

type SourceWorkflow struct {
	ID       string               `json:"id,omitempty"`
	SourceID string               `json:"sourceId"`
	Config   SourceWorkflowConfig `json:"config"`
	Enabled  bool                 `json:"enabled"`
}

func (m *MemoryClient) GetSourceWorkflow(ctx context.Context, sourceID string) (*SourceWorkflow, error) {
	var out SourceWorkflow
	path := "/api/data-source-integrations/" + url.PathEscape(sourceID) + "/workflow"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) PutSourceWorkflow(ctx context.Context, sourceID string, cfg SourceWorkflowConfig) (*SourceWorkflow, error) {
	var out SourceWorkflow
	path := "/api/data-source-integrations/" + url.PathEscape(sourceID) + "/workflow"
	if err := m.doH(ctx, http.MethodPut, path, cfg, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- project-scoped source Apps (org-wide + project-owned) ---

// ListProjectSourceApps returns org-wide Apps plus Apps owned by the current
// project (X-Project-ID).
func (m *MemoryClient) ListProjectSourceApps(ctx context.Context) ([]SourceApp, error) {
	var out []SourceApp
	path := "/api/data-source-integrations/source-apps"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// BackfillSourceIssues imports all open issues for a github_app source as
// unassigned board items.
func (m *MemoryClient) BackfillSourceIssues(ctx context.Context, sourceID string) (int, error) {
	var out struct {
		Imported int `json:"imported"`
	}
	path := "/api/data-source-integrations/" + url.PathEscape(sourceID) + "/issues/backfill"
	if err := m.doH(ctx, http.MethodPost, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return 0, err
	}
	return out.Imported, nil
}

// CreateProjectSourceApp registers an App from the project surface. scope=org
// requires org admin; otherwise the App is project-owned and needs project admin.
func (m *MemoryClient) CreateProjectSourceApp(ctx context.Context, req *DSSourceAppRequest) (*SourceApp, error) {
	var out SourceApp
	path := "/api/data-source-integrations/source-apps"
	if err := m.doH(ctx, http.MethodPost, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) UpdateProjectSourceApp(ctx context.Context, appID string, req *DSSourceAppUpdateRequest) (*SourceApp, error) {
	var out SourceApp
	path := "/api/data-source-integrations/source-apps/" + url.PathEscape(appID)
	if err := m.doH(ctx, http.MethodPatch, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListInstallationRepositories returns the repositories the installation can see
// (setup wizard checkbox list).
func (m *MemoryClient) ListInstallationRepositories(ctx context.Context, appID, installationID string) ([]string, error) {
	var out []string
	path := "/api/data-source-integrations/source-apps/" + url.PathEscape(appID) +
		"/installation-repositories?installationId=" + url.QueryEscape(installationID)
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *MemoryClient) DeleteProjectSourceApp(ctx context.Context, appID string) error {
	path := "/api/data-source-integrations/source-apps/" + url.PathEscape(appID)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

func (m *MemoryClient) ListSourceTriggers(ctx context.Context, sourceID string) ([]DSSourceTrigger, error) {
	var out []DSSourceTrigger
	path := "/api/data-source-integrations/" + url.PathEscape(sourceID) + "/triggers"
	if err := m.doH(ctx, http.MethodGet, path, nil, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *MemoryClient) CreateSourceTrigger(ctx context.Context, sourceID string, req *DSSourceTriggerRequest) (*DSSourceTrigger, error) {
	var out DSSourceTrigger
	path := "/api/data-source-integrations/" + url.PathEscape(sourceID) + "/triggers"
	if err := m.doH(ctx, http.MethodPost, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) UpdateSourceTrigger(ctx context.Context, sourceID, triggerID string, req *DSSourceTriggerRequest) (*DSSourceTrigger, error) {
	var out DSSourceTrigger
	path := "/api/data-source-integrations/" + url.PathEscape(sourceID) + "/triggers/" + url.PathEscape(triggerID)
	if err := m.doH(ctx, http.MethodPatch, path, req, m.documentHeaders(ctx), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) DeleteSourceTrigger(ctx context.Context, sourceID, triggerID string) error {
	path := "/api/data-source-integrations/" + url.PathEscape(sourceID) + "/triggers/" + url.PathEscape(triggerID)
	return m.doH(ctx, http.MethodDelete, path, nil, m.documentHeaders(ctx), nil)
}

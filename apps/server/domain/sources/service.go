package sources

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Service handles business logic for data sources. It resolves providers from
// the Registry and never branches on a concrete provider.
type Service struct {
	repo      *Repository
	key       []byte // raw AES-256 key bytes (hex-decoded from config)
	providers *Registry
	log       *slog.Logger
	// githubAPIBase is the REST base used only for the setup wizard's
	// installation-repository listing.
	githubAPIBase string

	oauthCfg     config.SourceOAuthConfig
	oauthClients map[string]OAuthClient // deployment-default clients by provider
	oauthHTTP    *http.Client

	// orgOAuth resolves and manages org-scoped OAuth client configs. It defaults
	// to the repository and is overridable in tests.
	orgOAuth OrgOAuthClientStore

	// projectOAuth resolves and manages project-scoped OAuth client configs. It
	// defaults to the repository and is overridable in tests.
	projectOAuth ProjectOAuthClientStore

	// accountEmail resolves the authenticated Google account's email after an
	// OAuth exchange, so the source read can show which account it syncs. It is
	// best-effort metadata: nil (unit tests) simply skips the lookup.
	accountEmail func(ctx context.Context, accessToken string) (string, error)

	// publisher announces a committed park and clears the item when the source
	// stops being parked. It is optional: nil means "do not publish", which is
	// what the CLI, the dev MCP and every unit test get.
	publisher NotificationPublisher

	// graph persists typed source records. Optional: nil disables typed sync
	// (unit tests that exercise document-only paths).
	graph *graph.Service

	// objectTypes installs provider-declared schema packs. Optional.
	objectTypes ObjectTypeProvisioner

	// mcpServers owns per-account MCP server rows. Optional.
	mcpServers SourceMCPServerManager

	// agentRepo resolves runtime agents for source triggers. Optional; trigger
	// APIs fail closed without it.
	agentRepo *agents.Repository
}

// carriedConfigKeys are non-secret config keys owned by dedicated flows rather
// than the settings form. An update that does not submit them preserves the
// stored value instead of replacing it, so a name/interval save never clears a
// source's folder targets, granted scope, or account email.
var carriedConfigKeys = []string{"folders", oauthGrantedStrategyKey, oauthGrantedScopesKey, oauthAccountEmailKey}

// cloneConfig shallow-copies a config map so normalization cannot mutate the
// caller's map (which may be the persisted struct or a request body).
func cloneConfig(cfg map[string]any) map[string]any {
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		out[k] = v
	}
	return out
}

// ServiceOption customises a Service at construction (keeps the API setter-free).
type ServiceOption func(*Service)

// WithOAuthClients overrides the deployment-default OAuth clients by provider.
func WithOAuthClients(clients map[string]OAuthClient) ServiceOption {
	return func(s *Service) { s.oauthClients = clients }
}

// WithGraphService wires the graph writer used for typed source records.
func WithGraphService(g *graph.Service) ServiceOption {
	return func(s *Service) { s.graph = g }
}

// WithObjectTypeProvisioner wires schema-pack installation for typed providers.
func WithObjectTypeProvisioner(p ObjectTypeProvisioner) ServiceOption {
	return func(s *Service) { s.objectTypes = p }
}

// WithSourceMCPServers wires per-account MCP server provisioning.
func WithSourceMCPServers(m SourceMCPServerManager) ServiceOption {
	return func(s *Service) { s.mcpServers = m }
}

// WithOAuthHTTPClient overrides the HTTP client used for token exchange.
func WithOAuthHTTPClient(c *http.Client) ServiceOption {
	return func(s *Service) {
		if c != nil {
			s.oauthHTTP = c
		}
	}
}

// WithOrgOAuthClientStore overrides the org OAuth client store (defaults to the
// repository). Used by tests.
func WithOrgOAuthClientStore(store OrgOAuthClientStore) ServiceOption {
	return func(s *Service) {
		if store != nil {
			s.orgOAuth = store
		}
	}
}

// WithProjectOAuthClientStore overrides the project OAuth client store
// (defaults to the repository). Used by tests.
func WithProjectOAuthClientStore(store ProjectOAuthClientStore) ServiceOption {
	return func(s *Service) {
		if store != nil {
			s.projectOAuth = store
		}
	}
}

// WithAgentRepository supplies the runtime-agent resolver used by source
// trigger APIs.
func WithAgentRepository(repo *agents.Repository) ServiceOption {
	return func(s *Service) {
		if repo != nil {
			s.agentRepo = repo
		}
	}
}

// WithAccountEmailResolver overrides the post-connect account-email lookup. The
// production wiring supplies the Drive implementation; tests leave it nil so no
// network call is made.
func WithAccountEmailResolver(fn func(ctx context.Context, accessToken string) (string, error)) ServiceOption {
	return func(s *Service) { s.accountEmail = fn }
}

// NewService creates a new sources service. The credential-encryption key is
// derived from config.Config.LLMProvider.EncryptionKey — the same config-sourced
// key the provider domain uses — so provider credentials and source credentials
// share one operator-managed secret (LLM_ENCRYPTION_KEY). The provider registry
// is injected (fx supplies NewConfiguredRegistry); a nil registry falls back to
// the default set.
func NewService(repo *Repository, cfg *config.Config, log *slog.Logger, registry *Registry, opts ...ServiceOption) *Service {
	if registry == nil {
		registry = NewDefaultRegistry()
	}
	s := &Service{
		repo:         repo,
		providers:    registry,
		oauthClients: map[string]OAuthClient{},
		// oauthHTTP stays nil in production: a dynamic (self-registering) provider
		// must build its own SSRF-guarded client, and the static providers fall back
		// to http.DefaultClient for their fixed vendor endpoints. Tests inject a
		// client with WithOAuthHTTPClient to reach loopback fakes.
		oauthHTTP:     nil,
		log:           log.With(logger.Scope("sources.svc")),
		githubAPIBase: "https://api.github.com",
	}
	if repo != nil {
		s.orgOAuth = repo
		s.projectOAuth = repo
	}
	if cfg != nil {
		if base := strings.TrimRight(cfg.GitHubSource.APIBaseURL, "/"); base != "" {
			s.githubAPIBase = base
		}
		s.oauthCfg = cfg.SourceOAuth
		for provider, d := range cfg.SourceOAuth.OAuthClientsByProvider() {
			s.oauthClients[provider] = OAuthClient{ClientID: d.ClientID, ClientSecret: d.ClientSecret}
		}
	}
	if cfg != nil && cfg.LLMProvider.IsEncryptionConfigured() {
		if key, err := hex.DecodeString(cfg.LLMProvider.EncryptionKey); err == nil {
			s.key = key
		} else {
			s.log.Error("invalid credential encryption key", logger.Error(err))
		}
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Registry exposes the provider registry (wiring/inspection).
func (s *Service) Registry() *Registry { return s.providers }

// ---- Provider catalog + schema ----

// ListProviders returns the registered data-source providers' catalog entries.
// The catalog advertises each provider's auth method(s) so the connect UI can be
// provider-agnostic (design D5).
func (s *Service) ListProviders(ctx context.Context) []Provider {
	ps := s.providers.List()
	out := make([]Provider, len(ps))
	for i, p := range ps {
		entry := p.Catalog()
		methods := p.AuthMethods()
		entry.AuthMethods = make([]string, len(methods))
		for j, m := range methods {
			entry.AuthMethods[j] = string(m)
		}
		if ss, ok := p.(ScopeStrategies); ok {
			strategies := ss.Strategies()
			entry.Strategies = make([]string, len(strategies))
			for j, s := range strategies {
				entry.Strategies[j] = string(s)
			}
		}
		out[i] = entry
	}
	return out
}

// GetProviderSchema returns the config schema for a provider type.
func (s *Service) GetProviderSchema(ctx context.Context, providerType string) (*ProviderSchema, error) {
	p, ok := s.providers.Get(providerType)
	if !ok {
		return nil, apperror.ErrNotFound
	}
	schema := p.ConfigSchema()
	// Credential fields are form fields too: merge them into the schema as
	// write-only properties so the connect form renders one schema-driven
	// surface for every provider. Only the shape travels here; values never do.
	for _, f := range p.CredentialFields() {
		if schema.Properties == nil {
			schema.Properties = map[string]any{}
		}
		if _, exists := schema.Properties[f.Key]; exists {
			continue
		}
		typ := f.Type
		if typ == "" {
			typ = "string"
		}
		prop := map[string]any{"type": typ, "writeOnly": true}
		if f.Label != "" {
			prop["label"] = f.Label
		}
		if f.Description != "" {
			prop["description"] = f.Description
		}
		schema.Properties[f.Key] = prop
		if f.Required {
			schema.Required = append(schema.Required, f.Key)
		}
	}
	return &schema, nil
}

// ListSourceTypes returns document counts grouped by source type for a project.
func (s *Service) ListSourceTypes(ctx context.Context, projectID uuid.UUID) ([]SourceType, error) {
	return s.repo.ListSourceTypes(ctx, projectID)
}

// ---- Connection testing ----

// TestConfig tests an unsaved provider config, building a connector from the
// credentials carried in the request config or from a referenced saved
// credential. It never persists anything.
func (s *Service) TestConfig(ctx context.Context, projectID uuid.UUID, req *TestConfigRequest) (*TestConnectionResponse, error) {
	p, ok := s.providers.Get(req.ProviderType)
	if !ok {
		return nil, apperror.NewValidation("unsupported providerType: " + req.ProviderType)
	}
	if err := p.ValidateConfig(req.Config); err != nil {
		return nil, err
	}
	creds, err := s.credentialsForRequest(ctx, projectID, p, req.Config, req.SavedCredentialID)
	if err != nil {
		return nil, err
	}
	return s.testProviderConnection(ctx, p, creds, req.Config, unsavedCredentials, ConnectorDeps{})
}

// ListProviderResources lists a provider's selectable sync targets (repositories,
// folders) from an unsaved config. It never persists the config or credentials,
// and it does not require the full sync config: only credentials are needed.
func (s *Service) ListProviderResources(ctx context.Context, projectID uuid.UUID, req *ProviderListRequest) ([]Resource, bool, error) {
	p, creds, err := s.unsavedProviderCredentials(ctx, projectID, req)
	if err != nil {
		return nil, false, err
	}
	// The connect form filters suggestions client-side, so no name query is
	// needed here; truncated is still reported for providers that cap.
	resources, truncated, err := p.ListResources(ctx, creds, req.Config, "", ConnectorDeps{})
	if err != nil {
		return nil, false, providerListError("list resources failed", err)
	}
	if resources == nil {
		resources = []Resource{}
	}
	return resources, truncated, nil
}

// ListProviderRefs lists the refs of the resource named in an unsaved config (a
// GitHub repository's branches and tags). Providers without ref support return a
// validation error. truncated reports that the provider returned only a page.
func (s *Service) ListProviderRefs(ctx context.Context, projectID uuid.UUID, req *ProviderListRequest) ([]Resource, bool, error) {
	p, creds, err := s.unsavedProviderCredentials(ctx, projectID, req)
	if err != nil {
		return nil, false, err
	}
	lister, ok := p.(ResourceRefLister)
	if !ok {
		return nil, false, apperror.NewValidation("provider " + req.ProviderType + " does not support ref listing")
	}
	refs, truncated, err := lister.ListRefs(ctx, creds, req.Config)
	if err != nil {
		return nil, false, providerListError("list refs failed", err)
	}
	if refs == nil {
		refs = []Resource{}
	}
	return refs, truncated, nil
}

// providerListError turns a provider listing failure into a validation error
// with a stable prefix. An error that already carries a user-facing apperror
// message (an invalid repository, for example) passes through unchanged so the
// message is not double-prefixed.
func providerListError(prefix string, err error) error {
	if _, ok := errors.AsType[*apperror.Error](err); ok {
		return err
	}
	return apperror.NewValidation(prefix + ": " + err.Error())
}

// unsavedProviderCredentials resolves a provider and its credentials from an
// unsaved config, without validating the rest of the config. Credentials come
// from a referenced saved credential when one is supplied.
func (s *Service) unsavedProviderCredentials(ctx context.Context, projectID uuid.UUID, req *ProviderListRequest) (SourceProvider, Credentials, error) {
	p, ok := s.providers.Get(req.ProviderType)
	if !ok {
		return nil, nil, apperror.NewValidation("unsupported providerType: " + req.ProviderType)
	}
	creds, err := s.credentialsForRequest(ctx, projectID, p, req.Config, req.SavedCredentialID)
	if err != nil {
		return nil, nil, err
	}
	return p, creds, nil
}

// TestConnection tests an existing source's connection by decrypting its stored
// credentials and performing a bounded provider call.
func (s *Service) TestConnection(ctx context.Context, projectID, id uuid.UUID) (*TestConnectionResponse, error) {
	src, err := s.repo.GetByIDWithCredentials(ctx, id, projectID)
	if err != nil {
		return nil, err
	}
	p, ok := s.providers.Get(src.Provider)
	if !ok {
		return &TestConnectionResponse{Success: false, Message: "unknown provider: " + src.Provider}, nil
	}
	creds, err := s.credentialsForSource(ctx, src)
	if err != nil {
		return &TestConnectionResponse{Success: false, Message: err.Error()}, nil
	}
	return s.testProviderConnection(ctx, p, creds, src.Config, storedCredentials, s.credentialDeps(projectID, src.ID))
}

// credentialContext says where the credential under test came from. It decides
// the remediation wording when the provider rejects the grant outright.
type credentialContext int

const (
	// storedCredentials: the grant belongs to a saved source, so the fix is to
	// reconnect that source.
	storedCredentials credentialContext = iota
	// unsavedCredentials: TestConfig on a form the user is still editing. There is
	// no source yet, so "reconnect the source" would name a control that does not
	// exist on the screen.
	unsavedCredentials
)

// connectionFailureMessage picks the remediation for a rejected credential. The
// provider cannot tell the two cases apart; the caller can.
func connectionFailureMessage(cc credentialContext, err error) string {
	if cc == unsavedCredentials {
		switch {
		case errors.Is(err, errDriveGrantRejected):
			return driveUnsavedGrantRequired
		case errors.Is(err, errDriveClientRejected):
			// The connect form cannot fix this either: the server's OAuth client
			// is the broken part, so saying "sign in again" would send the user
			// through consent that must fail the same way (#2407).
			return driveUnsavedClientRejected
		}
	}
	return err.Error()
}

func (s *Service) testProviderConnection(ctx context.Context, p SourceProvider, creds Credentials, cfg map[string]any, cc credentialContext, deps ConnectorDeps) (*TestConnectionResponse, error) {
	connector, err := p.NewConnector(ctx, creds, deps)
	if err != nil {
		return &TestConnectionResponse{Success: false, Message: "failed to initialize connector: " + err.Error()}, nil
	}
	if err := connector.TestConnection(ctx, cfg); err != nil {
		return &TestConnectionResponse{Success: false, Message: connectionFailureMessage(cc, err)}, nil
	}
	return &TestConnectionResponse{Success: true, Message: "connection successful"}, nil
}

// ListResources lists the selectable sync targets for an existing source (a
// Drive folder, a GitHub repository) by decrypting its stored credentials and
// asking its provider. query is an optional name filter passed through to the
// provider; truncated reports that the provider capped its listing. Backs the
// post-consent resource-selection step.
func (s *Service) ListResources(ctx context.Context, projectID, id uuid.UUID, query string) ([]Resource, bool, error) {
	src, err := s.repo.GetByIDWithCredentials(ctx, id, projectID)
	if err != nil {
		return nil, false, err
	}
	p, ok := s.providers.Get(src.Provider)
	if !ok {
		return nil, false, apperror.NewValidation("unsupported providerType: " + src.Provider)
	}
	creds, err := s.credentialsForSource(ctx, src)
	if err != nil {
		return nil, false, err
	}
	resources, truncated, err := p.ListResources(ctx, creds, src.Config, query, s.credentialDeps(projectID, src.ID))
	if err != nil {
		// providerListError passes an *apperror.Error through untouched, so a
		// provider's actionable error (a dead Drive grant → "reconnect the
		// source") reaches the UI intact. Re-wrapping it here flattened that copy
		// into "list resources failed: oauth2: invalid_grant …" (#2149).
		return nil, false, providerListError("list resources failed", err)
	}
	if resources == nil {
		resources = []Resource{}
	}
	return resources, truncated, nil
}

// ---- CRUD ----

// List returns all sources for a project.
func (s *Service) List(ctx context.Context, projectID uuid.UUID) ([]*Integration, error) {
	srcs, err := s.repo.List(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]*Integration, len(srcs))
	needsAppNames := false
	ids := make([]uuid.UUID, 0, len(srcs))
	for _, src := range srcs {
		ids = append(ids, src.ID)
	}
	principals, err := s.repo.ListWritePrincipals(ctx, projectID, ids)
	if err != nil {
		return nil, err
	}
	for i, src := range srcs {
		out[i] = s.toIntegration(src)
		out[i].WritePrincipals = writePrincipalsFromGraph(principals[src.ID])
		if src.OAuthAppID != nil {
			needsAppNames = true
		}
	}
	if needsAppNames {
		names := s.oauthAppNames(ctx, projectID)
		for i, src := range srcs {
			if src.OAuthAppID != nil {
				out[i].OAuthAppName = names[*src.OAuthAppID]
			}
		}
	}
	return out, nil
}

// oauthAppNames loads the display names of every app a project can see in two
// queries (its project apps, then its org's apps), so listing N sources costs
// two lookups instead of up to two per source.
func (s *Service) oauthAppNames(ctx context.Context, projectID uuid.UUID) map[uuid.UUID]string {
	names := map[uuid.UUID]string{}
	if pst, ok := s.projectAppStore(); ok {
		if rows, err := pst.ListProjectOAuthClientConfigs(ctx, projectID); err == nil {
			for _, row := range rows {
				names[row.ID] = row.Name
			}
		}
	}
	if ost, ok := s.orgAppStore(); ok {
		if orgID, err := s.orgStore().ResolveOrgID(ctx, projectID); err == nil {
			if rows, lerr := ost.ListOAuthClientConfigs(ctx, orgID); lerr == nil {
				for _, row := range rows {
					if _, seen := names[row.ID]; !seen {
						names[row.ID] = row.Name
					}
				}
			}
		}
	}
	return names
}

// Create validates the request, encrypts the supplied credentials, strips the
// credential keys from the persisted config, and stores the source.
func (s *Service) Create(ctx context.Context, projectID uuid.UUID, req *CreateIntegrationRequest) (*Integration, error) {
	p, ok := s.providers.Get(req.ProviderType)
	if !ok {
		return nil, apperror.NewValidation("unsupported providerType: " + req.ProviderType)
	}
	// Normalize before validating/persisting so a legacy shape submitted by a
	// caller converges on the canonical contract instead of being stored as-is.
	cfg := cloneConfig(req.Config)
	if normalizer, ok := p.(ConfigNormalizer); ok {
		normalizer.NormalizeConfig(cfg)
	}
	if !req.AllowIncompleteConfig {
		if err := p.ValidateConfig(cfg); err != nil {
			return nil, err
		}
	}
	var credentialID *uuid.UUID
	var blob []byte
	if req.SavedCredentialID != nil && strings.TrimSpace(*req.SavedCredentialID) != "" {
		id, err := parseCredentialID(*req.SavedCredentialID)
		if err != nil {
			return nil, err
		}
		cred, err := s.repo.GetCredentialByID(ctx, id, projectID)
		if err != nil {
			return nil, err
		}
		if cred.Provider != req.ProviderType {
			return nil, apperror.NewValidation(fmt.Sprintf("saved credential provider %q does not match source provider %q", cred.Provider, req.ProviderType))
		}
		credentialID = &id
	} else {
		creds, err := p.ExtractCredentials(cfg)
		if err != nil {
			return nil, err
		}
		blob, err = s.encryptCredentials(creds)
		if err != nil {
			return nil, err
		}
	}

	// Resolve the sync mode before the interval: the policy decides whether this
	// source carries an interval at all, so a manual source created through a
	// form that also posts an interval is stored without one.
	mode, err := defaultSyncMode(p, req.SyncMode)
	if err != nil {
		return nil, err
	}
	interval, err := applyScheduledInterval(p, mode, req.SyncIntervalMinutes)
	if err != nil {
		return nil, err
	}
	// Write policy is per source and defaults to shared, so an integration that
	// does not ask for exclusive ownership keeps the pre-#1701 behaviour (#1701).
	writePolicy, err := NormalizeWritePolicy(req.WritePolicy)
	if err != nil {
		return nil, err
	}
	if writePolicy == "" {
		writePolicy = WritePolicyShared
	}
	// Write principals are only consulted under the exclusive policy, but they
	// are validated and stored either way so switching the policy later does not
	// require re-entering them (#1701).
	normalizedPrincipals, err := NormalizeWritePrincipals(req.WritePrincipals)
	if err != nil {
		return nil, err
	}
	graphPrincipals, err := graphWritePrincipals(normalizedPrincipals)
	if err != nil {
		return nil, err
	}
	oauthAppID, err := s.validateSourceApp(ctx, projectID, req.ProviderType, req.OAuthAppID)
	if err != nil {
		return nil, err
	}
	// Only an OAuth completion may pin the app its client resolution used. A
	// credentials (PAT) create never reads oauth_app_id, so binding it would
	// make the app undeletable and the refusal would name a source that does
	// not use OAuth (#554).
	if oauthAppID == nil && req.oauthCompletion {
		oauthAppID = s.implicitSourceAppID(ctx, projectID, req.ProviderType)
	}

	// Typed providers declare their own schema pack; install it before the
	// source row exists so a failed install cannot leave a source that syncs
	// objects no schema knows about.
	if err := s.ensureObjectTypes(ctx, projectID, p); err != nil {
		return nil, apperror.NewInternal("install source schema pack", err)
	}

	now := s.now()
	src := &Source{
		ID:                   uuid.New(),
		ProjectID:            projectID,
		Provider:             req.ProviderType,
		DisplayName:          req.Name,
		Config:               stripCredentialKeys(cfg, p.CredentialKeys()),
		EncryptedCredentials: blob,
		CredentialID:         credentialID,
		OAuthAppID:           oauthAppID,
		SyncPolicy:           mode,
		SyncIntervalMinutes:  interval,
		WritePolicy:          writePolicy,
		Cursor:               map[string]any{},
		Status:               "active",
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if req.ProviderType == ProviderTypeGitHubApp {
		if err := s.bindGitHubAppSource(ctx, projectID, src, cfg); err != nil {
			return nil, err
		}
	}

	if _, ok := p.(SourceToolProvider); ok {
		slug := s.deriveMcpSlug(ctx, src)
		src.McpSlug = &slug
	}

	// Bind the creating credential to the new source (slice 2 of #2376, issue
	// #253). A source created after migration 00266 carries no wildcard grant,
	// so the creator must hold an exact grant to push as the source it just
	// created — without it the very next POST /api/graph/changesets as this
	// source is refused. Any credential kind that carries a stable id — api_key
	// and mcp_link — gets that exact grant, so a source created by an MCP link
	// is writable by that link. A session carries no stable id, so it gets none
	// here: its source is pushed by the system sync worker (exempt from the
	// grant check), except for a manual-sync source, which no credential can
	// push until the grant-management surface (task 1.2) ships — see #253.
	//
	// The row records the granting actor. A grant minted by a resolved user is
	// ('user', <user_profiles.id>), so it stays distinguishable from the 00266
	// backfill ('system'/NULL) in the audit read. An ownerless caller — an
	// ephemeral sandbox token that carries a credential but no user profile —
	// must not record a 'user' actor that names nobody (issue #280): it falls
	// back to the principal actually responsible, the system, with a NULL id.
	var grant *graph.SourceGrant
	if kind, credID, ok := auth.CredentialFromContext(ctx); ok && credID != nil && kind != auth.CredentialNone {
		grantedByType := graph.ActorSystem
		var grantedByID *uuid.UUID
		if userID := creatorUserID(ctx); userID != nil {
			grantedByType = graph.ActorUser
			grantedByID = userID
		}
		grant = &graph.SourceGrant{
			ProjectID:      projectID,
			SourceID:       src.ID,
			CredentialKind: kind,
			CredentialID:   credID,
			GrantedByType:  grantedByType,
			GrantedByID:    grantedByID,
		}
	}

	created, err := s.repo.CreateWithGrant(ctx, src, grant, graphPrincipals)
	if err != nil {
		return nil, err
	}
	if err := s.provisionSourceMCP(ctx, created); err != nil {
		_ = s.repo.Delete(ctx, created.ID, created.ProjectID)
		return nil, apperror.NewInternal("provision source MCP server", err)
	}

	out := s.toIntegration(created)
	out.WritePrincipals = normalizedPrincipals
	return out, nil
}

// creatorUserID resolves the authenticated user who is creating the source, for
// the grant's granting-actor record. A user id that is not a UUID (which should
// not happen — user_profiles.id is a UUID primary key) leaves the id NULL
// rather than failing the create.
func creatorUserID(ctx context.Context) *uuid.UUID {
	user := auth.UserFromContext(ctx)
	if user == nil || user.ID == "" {
		return nil
	}
	id, err := uuid.Parse(user.ID)
	if err != nil {
		return nil
	}
	return &id
}

// Get returns a single source scoped by project (cross-project → not-found).
func (s *Service) Get(ctx context.Context, projectID, id uuid.UUID) (*Integration, error) {
	src, err := s.repo.GetByID(ctx, id, projectID)
	if err != nil {
		return nil, err
	}
	out := s.toIntegration(src)
	if err := s.attachWritePrincipals(ctx, projectID, out, src.ID); err != nil {
		return nil, err
	}
	s.fillOAuthAppName(ctx, projectID, out, src.OAuthAppID)
	// Report the effective scope strategy so the UI can explain an empty
	// resource listing caused by a scope that cannot list (drive.file without
	// the Google Picker) instead of re-deriving the resolution itself.
	if p, ok := s.providers.Get(src.Provider); ok {
		if _, oauth := p.OAuth(); oauth {
			out.OAuthStrategy = s.effectiveOAuthStrategy(ctx, projectID, src.Provider, src.OAuthAppID)
			if g, ok := src.Config[oauthGrantedStrategyKey].(string); ok {
				out.OAuthGrantedStrategy = g
			}
		}
		s.resolveLegacyTargetNames(ctx, projectID, src, out, p)
	}
	return out, nil
}

// resolveLegacyTargetNames fills in the display name of a legacy single-target
// resource (Drive's `folder_id`) so the UI never renders a bare opaque id where
// a name exists. Sources connected before canonical `folders` targets were
// introduced persist only the id; the first folder-picker save migrates them.
//
// The lookup is best-effort and bounded: a provider that cannot resolve the
// name, a credential error, or a timeout leaves the response untouched, and the
// existing chip label (derived from the id) stays in place. The resolved name is
// annotation-only — it is not persisted, so a read never mutates the source.
func (s *Service) resolveLegacyTargetNames(ctx context.Context, projectID uuid.UUID, src *Source, out *Integration, p SourceProvider) {
	if src == nil || out == nil || out.Config == nil {
		return
	}
	if _, ok := out.Config["folders"]; ok {
		return
	}
	folderID := configString(out.Config, "folder_id")
	if folderID == "" {
		return
	}
	resolver, ok := p.(ResourceTargetResolver)
	if !ok {
		return
	}
	withCreds, err := s.repo.GetByIDWithCredentials(ctx, src.ID, projectID)
	if err != nil {
		return
	}
	creds, err := s.credentialsForSource(ctx, withCreds)
	if err != nil {
		return
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	refs, err := resolver.ResolveResourceTargets(lookupCtx, creds, []string{folderID})
	if err != nil || len(refs) != 1 {
		return
	}
	entry := map[string]any{"folder_id": refs[0].ID, "name": refs[0].Name}
	if driveID := refs[0].DriveID; driveID != "" {
		entry["drive_id"] = driveID
	}
	cfg := cloneConfig(out.Config)
	cfg["folders"] = []any{entry}
	out.Config = cfg
}

// Update applies a partial update. When the request config carries credential
// keys, they are re-encrypted and replace the stored blob; otherwise the stored
// credentials are preserved.
func (s *Service) Update(ctx context.Context, projectID, id uuid.UUID, req *UpdateIntegrationRequest) (*Integration, error) {
	existing, err := s.repo.GetByIDWithCredentials(ctx, id, projectID)
	if err != nil {
		return nil, err
	}
	if p, ok := s.providers.Get(existing.Provider); ok {
		if err := s.ensureObjectTypes(ctx, projectID, p); err != nil {
			return nil, apperror.NewInternal("install source schema pack", err)
		}
	}

	if req.Name != nil {
		existing.DisplayName = *req.Name
	}
	if req.WritePolicy != nil {
		policy, err := NormalizeWritePolicy(req.WritePolicy)
		if err != nil {
			return nil, err
		}
		if policy == "" {
			return nil, apperror.NewValidation("writePolicy must be shared or exclusive")
		}
		existing.WritePolicy = policy
	}
	// Validate a replacement principal list before any write, so a bad entry
	// fails the request without a half-applied edit (#1701).
	var replacementPrincipals *[]graph.SourceWritePrincipal
	if req.WritePrincipals != nil {
		normalized, nerr := NormalizeWritePrincipals(*req.WritePrincipals)
		if nerr != nil {
			return nil, nerr
		}
		rows, nerr := graphWritePrincipals(normalized)
		if nerr != nil {
			return nil, nerr
		}
		replacementPrincipals = &rows
	}
	if req.SyncMode != nil && *req.SyncMode != "" {
		mode, err := NormalizeSyncMode(*req.SyncMode)
		if err != nil {
			return nil, err
		}
		if p, ok := s.providers.Get(existing.Provider); ok {
			if err := rejectScheduledForTriggerOnly(p, mode); err != nil {
				return nil, err
			}
		}
		existing.SyncPolicy = mode
	}
	// The policy owns the interval. A source switched back to manual keeps no
	// interval — leaving one behind is what let a "manual" source keep syncing on
	// the scheduler sweep — and a scheduled source never ends up without one. A
	// scheduled source whose interval is already set keeps it through an edit that
	// does not mention the interval.
	switch {
	case existing.SyncPolicy != SyncPolicyScheduled:
		existing.SyncIntervalMinutes = nil
	case req.SyncIntervalMinutes != nil, existing.SyncIntervalMinutes == nil:
		// The provider lookup only supplies bounds; a source whose provider is no
		// longer registered still gets a cadence, because the sweep needs one.
		interval := req.SyncIntervalMinutes
		if p, ok := s.providers.Get(existing.Provider); ok {
			resolved, err := applyScheduledInterval(p, existing.SyncPolicy, interval)
			if err != nil {
				return nil, err
			}
			existing.SyncIntervalMinutes = resolved
		} else if interval == nil {
			def := defaultSyncIntervalMinutes
			existing.SyncIntervalMinutes = &def
		} else {
			existing.SyncIntervalMinutes = interval
		}
	}
	// `status` is a lifecycle decision, so an explicit enable/disable is applied
	// as its own transition after the fields write (#2437). A settings save that
	// says nothing about `enabled` leaves the column alone, which is what stops
	// its snapshot from silently un-parking a source a failing sync parked between
	// the read at the top of this method and the write below.
	var statusChange *string
	if req.Enabled != nil {
		status := SourceStatusDisabled
		if *req.Enabled {
			status = SourceStatusActive
		}
		statusChange = &status
	}
	savedRefActive := false
	if req.SavedCredentialID != nil {
		raw := strings.TrimSpace(*req.SavedCredentialID)
		if raw == "" {
			// Clear the reference; the source returns to its inline blob.
			existing.CredentialID = nil
		} else {
			id, err := parseCredentialID(raw)
			if err != nil {
				return nil, err
			}
			cred, err := s.repo.GetCredentialByID(ctx, id, projectID)
			if err != nil {
				return nil, err
			}
			if cred.Provider != existing.Provider {
				return nil, apperror.NewValidation(fmt.Sprintf("saved credential provider %q does not match source provider %q", cred.Provider, existing.Provider))
			}
			existing.CredentialID = &id
			// A referenced source keeps no inline copy of the secret.
			existing.EncryptedCredentials = nil
			savedRefActive = true
		}
	}
	if req.OAuthAppID != nil {
		appID, aerr := s.validateSourceApp(ctx, projectID, existing.Provider, req.OAuthAppID)
		if aerr != nil {
			return nil, aerr
		}
		oldID := uuid.Nil
		if existing.OAuthAppID != nil {
			oldID = *existing.OAuthAppID
		}
		newID := uuid.Nil
		if appID != nil {
			newID = *appID
		}
		if oldID != newID && (existing.CredentialID != nil || len(existing.EncryptedCredentials) > 0) {
			// The stored grant belongs to the old client. Park the source so the
			// scheduler cannot use it until the user reconnects; StartOAuth pins
			// the new app id on the source.
			status := SourceStatusNeedsReconnect
			statusChange = &status
		}
		existing.OAuthAppID = appID
	}
	if req.Config != nil {
		p, ok := s.providers.Get(existing.Provider)
		if !ok {
			return nil, apperror.NewValidation("unsupported providerType: " + existing.Provider)
		}
		// Normalize both sides so a legacy stored shape and a canonical
		// submission compare and persist in one form.
		cfg := cloneConfig(req.Config)
		if normalizer, ok := p.(ConfigNormalizer); ok {
			normalizer.NormalizeConfig(cfg)
		}
		if existing.Provider == ProviderTypeGitHubApp {
			if v, ok := cfg["app_id"]; ok && existing.AppID != nil && strings.TrimSpace(fmt.Sprint(v)) != existing.AppID.String() {
				return nil, apperror.NewValidation("the App cannot be changed on an existing source; create a new source")
			}
			if v, ok := cfg["installation_id"]; ok && existing.ExternalAccountID != nil {
				normalized, nerr := normalizeInstallationID(v)
				if nerr != nil {
					return nil, apperror.NewValidation("github_app: " + nerr.Error())
				}
				if normalized != *existing.ExternalAccountID {
					return nil, apperror.NewValidation("the installation cannot be changed on an existing source; create a new source")
				}
			}
			if existing.AppID != nil {
				cfg["app_id"] = existing.AppID.String()
			}
			if existing.ExternalAccountID != nil {
				cfg["installation_id"] = *existing.ExternalAccountID
			}
		}
		if _, typed := p.(TypedObjectProvider); typed {
			for _, key := range []string{"filter", "object_types", "mcp_write_tools_enabled", "query", "label_ids", "since"} {
				if _, present := cfg[key]; present {
					return nil, apperror.NewValidation("sync scope must be changed through the scope endpoint (PATCH /api/data-source-integrations/:id/scope), not the generic config update")
				}
			}
		}
		stored := cloneConfig(existing.Config)
		if normalizer, ok := p.(ConfigNormalizer); ok {
			normalizer.NormalizeConfig(stored)
		}
		// Preserve the keys the forms do not manage. The picker and the connect
		// flow own the folder targets; the OAuth callback owns the granted
		// strategy and account email. A settings save must not drop them.
		for _, key := range carriedConfigKeys {
			if _, submitted := cfg[key]; submitted {
				continue
			}
			if v, ok := stored[key]; ok {
				cfg[key] = v
			}
		}
		// A settings save on a source that has not chosen its sync target yet must
		// still work (name/interval edits). Validation is relaxed only when the
		// source was already incomplete: a complete source can never be made
		// incomplete by an update.
		if verr := p.ValidateConfig(cfg); verr != nil {
			if storedErr := p.ValidateConfig(stored); storedErr == nil {
				return nil, verr
			}
		}
		if !savedRefActive && hasCredentialKeys(cfg, p.CredentialKeys()) {
			creds, err := p.ExtractCredentials(cfg)
			if err != nil {
				return nil, err
			}
			blob, err := s.encryptCredentials(creds)
			if err != nil {
				return nil, err
			}
			existing.EncryptedCredentials = blob
		}
		existing.Config = stripCredentialKeys(cfg, p.CredentialKeys())
	}

	// Clearing a saved-credential reference leaves the source with no usable
	// credential unless the same request supplied replacement inline fields.
	// Reject that end state instead of persisting a source that cannot sync.
	if existing.CredentialID == nil && len(existing.EncryptedCredentials) == 0 {
		return nil, apperror.NewValidation("clearing a saved credential requires supplying replacement credential fields")
	}

	// The snapshot write and a principal replacement are one unit: an update that
	// stored the exclusive policy but not the list the request named would lock
	// out the very people the edit was adding (#1701).
	updated, err := s.repo.UpdateWithWritePrincipals(ctx, existing, replacementPrincipals)
	if err != nil {
		return nil, err
	}
	if statusChange != nil {
		if err := s.repo.UpdateStatus(ctx, updated.ID, updated.ProjectID, *statusChange); err != nil {
			return nil, err
		}
	}
	if provider, ok := s.providers.Get(updated.Provider); ok {
		if _, toolProvider := provider.(SourceToolProvider); toolProvider {
			if updated.McpSlug == nil {
				slug := s.deriveMcpSlug(ctx, updated)
				updated.McpSlug = &slug
				if _, uerr := s.repo.Update(ctx, updated); uerr != nil {
					return nil, uerr
				}
			}
			if perr := s.provisionSourceMCP(ctx, updated); perr != nil {
				return nil, apperror.NewInternal("provision source MCP server", perr)
			}
		}
	}

	// An update that leaves the source not parked has nothing left to act on: an
	// explicit enable retries the credential, an explicit disable stops the
	// source, and a settings save preserves the status another writer chose.
	// Re-read rather than trusting `updated`: the edit does not own `status`, so a
	// park that landed during the write is the truth the response and the
	// notification must reflect. Resolving is idempotent.
	current, gErr := s.repo.GetByID(ctx, updated.ID, updated.ProjectID)
	if gErr != nil {
		s.log.Warn("failed to check source status after update",
			"source_id", updated.ID.String(),
			"error", gErr)
		out := s.toIntegration(updated)
		if err := s.attachWritePrincipals(ctx, projectID, out, updated.ID); err != nil {
			return nil, err
		}
		return out, nil
	}
	if current.Status != SourceStatusNeedsReconnect {
		s.resolveSourceNotification(ctx, updated.ProjectID, updated.ID)
	}
	out := s.toIntegration(current)
	if err := s.attachWritePrincipals(ctx, projectID, out, current.ID); err != nil {
		return nil, err
	}
	return out, nil
}

// Delete removes a source scoped by project.
func (s *Service) Delete(ctx context.Context, projectID, id uuid.UUID) error {
	if err := s.deleteSourceMCP(ctx, projectID, id); err != nil {
		return err
	}
	if err := s.repo.Delete(ctx, id, projectID); err != nil {
		return err
	}
	if s.mcpServers != nil {
		if remaining, rerr := s.repo.List(ctx, projectID); rerr == nil && len(remaining) == 0 {
			if derr := s.mcpServers.DeleteSourceAdminServer(ctx, projectID.String()); derr != nil {
				s.log.Warn("failed to delete source-admin MCP server", "project_id", projectID, "error", derr)
			}
		}
	}
	// A deleted source must not leave an actionable item behind: the member can
	// no longer fix it, so the item is resolved rather than left pointing at a
	// row that is gone.
	s.resolveSourceNotification(ctx, projectID, id)
	return nil
}

// ---- Credential helpers ----

// persistRotatedCredentials writes a rotated credential set back to a saved
// source. Only the encrypted column moves: the row's config and status may have
// changed since the caller read it.
func (s *Service) persistRotatedCredentials(ctx context.Context, projectID, id uuid.UUID, creds Credentials) error {
	blob, err := s.encryptCredentials(creds)
	if err != nil {
		return fmt.Errorf("encrypt rotated credentials: %w", err)
	}
	if err := s.repo.UpdateCredentials(ctx, id, projectID, blob); err != nil {
		return fmt.Errorf("persist rotated credentials: %w", err)
	}
	return nil
}

// credentialDeps returns the connector deps for work against a saved source:
// a rotation is persisted, and a failure is logged rather than propagated (the
// access token the refresh just obtained is valid). A zero source id — an
// unsaved form — yields no write path, so nothing is written.
func (s *Service) credentialDeps(projectID, id uuid.UUID) ConnectorDeps {
	if id == uuid.Nil {
		return ConnectorDeps{}
	}
	return ConnectorDeps{PersistCredentials: func(ctx context.Context, creds Credentials) error {
		if err := s.persistRotatedCredentials(ctx, projectID, id, creds); err != nil {
			s.log.Warn("failed to persist rotated credentials", "source_id", id, "error", err)
			return err
		}
		return nil
	}}
}

// encryptCredentials encrypts a provider credential map into a single
// self-contained blob using the config-sourced key.
func (s *Service) encryptCredentials(creds Credentials) ([]byte, error) {
	if len(s.key) == 0 {
		return nil, apperror.NewInternal("credential encryption is not configured (LLM_ENCRYPTION_KEY missing)", nil)
	}
	blob, err := encryptCredentialMap(s.key, creds)
	if err != nil {
		return nil, apperror.NewInternal("encrypt credentials", err)
	}
	return blob, nil
}

// decryptCredentials reverses encryptCredentials.
func (s *Service) decryptCredentials(blob []byte) (Credentials, error) {
	if len(s.key) == 0 {
		return nil, apperror.NewInternal("credential encryption is not configured (LLM_ENCRYPTION_KEY missing)", nil)
	}
	creds, err := decryptCredentialMap(s.key, blob)
	if err != nil {
		return nil, err
	}
	return creds, nil
}

func (s *Service) now() time.Time {
	return time.Now().UTC()
}

// hasCredentialKeys reports whether any of keys is present in the config.
func hasCredentialKeys(cfg map[string]any, keys []string) bool {
	for _, k := range keys {
		if _, ok := cfg[k]; ok {
			return true
		}
	}
	return false
}

// stripCredentialKeys returns a copy of cfg with the given credential keys
// removed so no plaintext secret is ever stored in the config jsonb column.
func stripCredentialKeys(cfg map[string]any, keys []string) map[string]any {
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		if slices.Contains(keys, k) {
			continue
		}
		out[k] = v
	}
	return out
}

// defaultSyncIntervalMinutes is the interval a provider without sync-cadence
// bounds gets when a source is switched to scheduled mode without an explicit
// interval. Without it, "scheduled" with a blank interval field would be a
// silent no-op — the mirror image of a manual source that still syncs.
const defaultSyncIntervalMinutes = 60

// applySyncIntervalBounds applies a provider's sync-cadence bounds (when it
// declares them via SyncIntervalBoundsProvider) to a requested interval. A nil
// interval becomes the provider default; a below-minimum interval is rejected.
// Providers without the interface are unchanged: nil stays nil and a set value
// passes through.
func applySyncIntervalBounds(p SourceProvider, interval *int) (*int, error) {
	bp, ok := p.(SyncIntervalBoundsProvider)
	if !ok {
		return interval, nil
	}
	minMin, defMin := bp.SyncIntervalBounds()
	if interval == nil {
		return &defMin, nil
	}
	if *interval < minMin {
		return nil, apperror.NewValidation(fmt.Sprintf("syncIntervalMinutes must be at least %d minutes for %s", minMin, p.Catalog().Type))
	}
	return interval, nil
}

// NormalizeSyncMode maps a requested sync mode onto the canonical policy. The
// public API documented `recurring` for interval-driven syncs before the policy
// gated the scheduler, so it stays accepted as an alias for `scheduled`.
// Anything else is rejected rather than stored: an unrecognised policy is inert
// (only `scheduled` is admitted by the sweep), which would be a silent no-op.
func NormalizeSyncMode(mode string) (string, error) {
	switch strings.TrimSpace(mode) {
	case "":
		return "", nil
	case SyncPolicyManual:
		return SyncPolicyManual, nil
	case SyncPolicyScheduled, "recurring":
		return SyncPolicyScheduled, nil
	default:
		return "", apperror.NewValidation("syncMode must be manual or scheduled")
	}
}

// NormalizeWritePolicy validates a requested kb.sources.write_policy. An empty
// request is "unspecified" and returns "", which the create path resolves to the
// shared default; the update path rejects it because an update must name the
// policy it wants.
func NormalizeWritePolicy(policy *string) (string, error) {
	if policy == nil {
		return "", nil
	}
	switch strings.TrimSpace(*policy) {
	case "":
		return "", nil
	case WritePolicyShared:
		return WritePolicyShared, nil
	case WritePolicyExclusive:
		return WritePolicyExclusive, nil
	default:
		return "", apperror.NewValidation("writePolicy must be shared or exclusive")
	}
}

// WritePrincipal is one additional writer allowed on a source's objects under
// the exclusive write policy (#1701). Kind is user, agent, role or project:
// user/agent name one principal, role names every member holding a project
// role, and project is the explicit "every member and agent" case.
type WritePrincipal struct {
	Kind        string  `json:"kind"`
	PrincipalID *string `json:"principalId,omitempty"`
	Role        string  `json:"role,omitempty"`
}

// maxWritePrincipals bounds the list so one edit cannot grow an unbounded
// principal table or a request that is slow to authorize.
const maxWritePrincipals = 100

// NormalizeWritePrincipals validates and canonicalizes a requested principal
// list. Duplicates collapse; an unknown kind, a missing principal id or an
// unknown role is refused rather than stored and silently ignored at write time.
func NormalizeWritePrincipals(in []WritePrincipal) ([]WritePrincipal, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxWritePrincipals {
		return nil, apperror.NewValidation(fmt.Sprintf("writePrincipals must not exceed %d entries", maxWritePrincipals))
	}
	seen := make(map[string]bool, len(in))
	out := make([]WritePrincipal, 0, len(in))
	for i, p := range in {
		kind := strings.ToLower(strings.TrimSpace(p.Kind))
		switch kind {
		case graph.SourcePrincipalUser, graph.SourcePrincipalAgent:
			raw := ""
			if p.PrincipalID != nil {
				raw = strings.TrimSpace(*p.PrincipalID)
			}
			id, err := uuid.Parse(raw)
			if err != nil {
				return nil, apperror.NewValidation(fmt.Sprintf("writePrincipals[%d]: principalId must be a UUID", i))
			}
			idStr := id.String()
			normalized := WritePrincipal{Kind: kind, PrincipalID: &idStr}
			key := kind + ":" + idStr
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, normalized)
		case graph.SourcePrincipalRole:
			role := strings.TrimSpace(p.Role)
			switch role {
			case "project_admin", "project_user", "project_viewer":
			default:
				return nil, apperror.NewValidation(fmt.Sprintf("writePrincipals[%d]: role must be project_admin, project_user or project_viewer", i))
			}
			key := kind + ":" + role
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, WritePrincipal{Kind: kind, Role: role})
		case graph.SourcePrincipalProject:
			if seen[kind] {
				continue
			}
			seen[kind] = true
			out = append(out, WritePrincipal{Kind: kind})
		default:
			return nil, apperror.NewValidation(fmt.Sprintf("writePrincipals[%d]: kind must be user, agent, role or project", i))
		}
	}
	return out, nil
}

// graphWritePrincipals converts a normalized list to the persisted row shape.
func graphWritePrincipals(in []WritePrincipal) ([]graph.SourceWritePrincipal, error) {
	out := make([]graph.SourceWritePrincipal, 0, len(in))
	for _, p := range in {
		row := graph.SourceWritePrincipal{Kind: p.Kind, Capability: graph.SourceCapabilityWrite}
		if p.PrincipalID != nil && *p.PrincipalID != "" {
			id, err := uuid.Parse(*p.PrincipalID)
			if err != nil {
				return nil, apperror.NewValidation("writePrincipals: principalId must be a UUID")
			}
			row.PrincipalID = &id
		}
		if p.Role != "" {
			role := p.Role
			row.Role = &role
		}
		out = append(out, row)
	}
	return out, nil
}

// writePrincipalsFromGraph converts persisted rows back to the API shape.
func writePrincipalsFromGraph(in []graph.SourceWritePrincipal) []WritePrincipal {
	if len(in) == 0 {
		return nil
	}
	out := make([]WritePrincipal, 0, len(in))
	for _, p := range in {
		w := WritePrincipal{Kind: p.Kind}
		if p.PrincipalID != nil {
			id := p.PrincipalID.String()
			w.PrincipalID = &id
		}
		if p.Role != nil {
			w.Role = *p.Role
		}
		out = append(out, w)
	}
	return out
}

// defaultSyncMode resolves the policy for a new source. An explicit mode always
// wins — the connect form's Manual selection must not be overridden by a provider
// default. Without an explicit mode, a provider that declares sync-cadence
// bounds is one that expects to be polled (Gmail, the web crawler), so its
// sources start scheduled; every other provider starts manual and syncs only
// when triggered.
func defaultSyncMode(p SourceProvider, requested *string) (string, error) {
	if requested != nil && *requested != "" {
		mode, err := NormalizeSyncMode(*requested)
		if err != nil {
			return "", err
		}
		if err := rejectScheduledForTriggerOnly(p, mode); err != nil {
			return "", err
		}
		return mode, nil
	}
	if _, ok := p.(SyncIntervalBoundsProvider); ok {
		return SyncPolicyScheduled, nil
	}
	return SyncPolicyManual, nil
}

// rejectScheduledForTriggerOnly refuses a scheduled mode on a provider that has
// no document sync. Without this an explicit syncMode=scheduled would persist an
// interval the scheduler honours, while the source never writes last_synced_at,
// so every sweep would enqueue a job that must fail.
func rejectScheduledForTriggerOnly(p SourceProvider, mode string) error {
	if mode != SyncPolicyScheduled {
		return nil
	}
	if tp, ok := p.(TriggerOnlyProvider); !ok || !tp.TriggerOnly() {
		return nil
	}
	return apperror.NewValidation(p.Catalog().Type + " is event-driven and does not sync; syncMode must be manual")
}

// applyScheduledInterval resolves the interval to persist for a source in the
// given sync mode. Mode is authoritative in both directions: a manual source
// carries no interval, so nothing can schedule it behind the operator's back; a
// scheduled source always carries one, falling back to the provider default
// (or defaultSyncIntervalMinutes when the provider declares no bounds).
func applyScheduledInterval(p SourceProvider, mode string, interval *int) (*int, error) {
	if mode != SyncPolicyScheduled {
		return nil, nil
	}
	resolved, err := applySyncIntervalBounds(p, interval)
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		def := defaultSyncIntervalMinutes
		resolved = &def
	}
	return resolved, nil
}

// publicConfig returns the source's config with credential keys removed, ready
// to serialise on an Integration. The persisted config is already stripped at
// write time, but this re-strips defensively in case a provider changed its
// credential key set since the source was stored. Unknown providers fall back to
// the raw stored config (already stripped at write time).
func (s *Service) publicConfig(src *Source) map[string]any {
	if src.Config == nil {
		return nil
	}
	if p, ok := s.providers.Get(src.Provider); ok {
		return stripCredentialKeys(src.Config, p.CredentialKeys())
	}
	return src.Config
}

// fillOAuthAppName adds the display name of the source's OAuth app. The name is
// not stored on the source; it is resolved from the app row so a rename is
// reflected immediately.
func (s *Service) fillOAuthAppName(ctx context.Context, projectID uuid.UUID, out *Integration, appID *uuid.UUID) {
	if out == nil || appID == nil {
		return
	}
	if pst, ok := s.projectAppStore(); ok {
		if row, err := pst.GetProjectOAuthClientConfigByID(ctx, projectID, *appID); err == nil {
			out.OAuthAppName = row.Name
			return
		}
	}
	if ost, ok := s.orgAppStore(); ok {
		if orgID, err := s.orgStore().ResolveOrgID(ctx, projectID); err == nil {
			if row, gerr := ost.GetOAuthClientConfigByID(ctx, orgID, *appID); gerr == nil {
				out.OAuthAppName = row.Name
			}
		}
	}
}

// attachWritePrincipals fills the response's principal list. A read failure
// fails the response deliberately: the settings form replaces the stored list,
// so rendering an empty one ("owner only") would revoke every grant on the next
// save.
func (s *Service) attachWritePrincipals(ctx context.Context, projectID uuid.UUID, out *Integration, sourceID uuid.UUID) error {
	if out == nil {
		return nil
	}
	principals, err := s.repo.ListWritePrincipals(ctx, projectID, []uuid.UUID{sourceID})
	if err != nil {
		return apperror.NewInternal("load source write principals", err)
	}
	out.WritePrincipals = writePrincipalsFromGraph(principals[sourceID])
	return nil
}

// toIntegration maps a persisted source to the SDK integration shape. It never
// includes credential material, and derives the source type from the provider
// catalog so it stays provider-agnostic.
func (s *Service) toIntegration(src *Source) *Integration {
	sourceType := src.Provider
	if p, ok := s.providers.Get(src.Provider); ok {
		sourceType = p.Catalog().SourceType
	}
	var credentialID *string
	if src.CredentialID != nil {
		id := src.CredentialID.String()
		credentialID = &id
	}
	var oauthAppID *string
	if src.OAuthAppID != nil {
		id := src.OAuthAppID.String()
		oauthAppID = &id
	}
	return &Integration{
		ID:                  src.ID.String(),
		ProjectID:           src.ProjectID.String(),
		Name:                src.DisplayName,
		ProviderType:        src.Provider,
		SourceType:          sourceType,
		SyncMode:            src.SyncPolicy,
		SyncIntervalMinutes: src.SyncIntervalMinutes,
		WritePolicy:         src.WritePolicy,
		McpSlug:             src.McpSlug,
		Config:              s.publicConfig(src),
		LastSyncedAt:        src.LastSyncedAt,
		Status:              src.Status,
		ErrorMessage:        src.LastError,
		ErrorCount:          src.ErrorCount,
		CredentialID:        credentialID,
		OAuthAppID:          oauthAppID,
		CreatedAt:           src.CreatedAt,
		UpdatedAt:           src.UpdatedAt,
	}
}

// PreviewFilter validates an unsaved provider filter and returns its compiled
// query. Providers without a filter preview return a validation error.
func (s *Service) PreviewFilter(ctx context.Context, providerType string, cfg map[string]any) (string, error) {
	p, ok := s.providers.Get(providerType)
	if !ok {
		return "", apperror.NewValidation("unsupported providerType: " + providerType)
	}
	preview, ok := p.(FilterPreviewProvider)
	if !ok {
		return "", apperror.NewValidation("provider does not support filter preview: " + providerType)
	}
	return preview.FilterPreview(cfg)
}

// WireAgentRepository attaches the runtime-agent resolver used by trigger APIs.
// It is invoked only when FEATURE_AGENTS is on (see SourceEventsModule), so the
// sources module itself does not require the agents domain.
func WireAgentRepository(svc *Service, repo *agents.Repository) {
	if svc != nil && repo != nil {
		svc.agentRepo = repo
	}
}

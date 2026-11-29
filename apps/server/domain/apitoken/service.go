package apitoken

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/encryption"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

const (
	// TokenPrefix for Memory API tokens
	TokenPrefix = "emt_"
	// TokenRandomBytes is the number of random bytes in a token
	TokenRandomBytes = 32
)

// Service handles business logic for API tokens
type Service struct {
	db   bun.IDB
	repo *Repository
	enc  *encryption.Service
	log  *slog.Logger
}

// NewService creates a new API token service
func NewService(db bun.IDB, repo *Repository, enc *encryption.Service, log *slog.Logger) *Service {
	return &Service{
		db:   db,
		repo: repo,
		enc:  enc,
		log:  log.With(logger.Scope("apitoken.svc")),
	}
}

// generateToken creates a new API token
// Format: emt_<32-byte-hex> = 4 + 64 = 68 characters
func generateToken() (string, error) {
	bytes := make([]byte, TokenRandomBytes)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return TokenPrefix + hex.EncodeToString(bytes), nil
}

// hashToken creates a SHA-256 hash of a token
func hashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

// getTokenPrefix extracts the first 12 characters of a token
func getTokenPrefix(token string) string {
	if len(token) < 12 {
		return token
	}
	return token[:12]
}

// viewerReadOnlyScopes lists the scopes a project_viewer may *request* on a
// token. data:read is retired from user-facing minting, so the fine-grained
// read scopes it covered for a project token are listed explicitly — a viewer
// can still mint a token that reaches every read-only REST surface (documents,
// chunks, search, graph, extraction, tasks, notifications and activity), but
// nothing wider.
var viewerReadOnlyScopes = map[string]bool{
	"documents:read":     true,
	"search":             true,
	"search:read":        true,
	"graph:read":         true,
	"graph:search:read":  true,
	"journal:read":       true,
	"schema:read":        true,
	"agents:read":        true,
	"projects:read":      true,
	"chunks:read":        true,
	"extraction:read":    true,
	"tasks:read":         true,
	"user-activity:read": true,
	"notifications:read": true,
	// The device marker is reserved to CreateDeviceToken, whose hardcoded
	// ceiling is read-only. Allowing it here lets a project_viewer provision
	// their phone without granting anything beyond that ceiling.
	"device:api": true,
}

// viewerLegacyReadScopes are the read-only *stored* scopes a viewer may still
// carry through a path they do not freely compose: the internal device
// credential (deviceAPIScopes hardcodes data:read) and a token minted before
// the umbrellas were retired, whose scopes Regenerate copies verbatim. Both are
// read-only, so admitting them here cannot widen a viewer's access, and neither
// is reachable from a user-facing create or update: those validate against
// UserMintableScopes first and reject data:read before this ceiling is
// consulted.
var viewerLegacyReadScopes = map[string]bool{
	"data:read": true,
}

// viewerStoredReadScopes is viewerReadOnlyScopes plus viewerLegacyReadScopes,
// for the two paths that see a *stored* or *hardcoded* read set (the internal
// mint in create() and regenerate()).
var viewerStoredReadScopes = func() map[string]bool {
	out := make(map[string]bool, len(viewerReadOnlyScopes)+len(viewerLegacyReadScopes))
	for scope := range viewerReadOnlyScopes {
		out[scope] = true
	}
	for scope := range viewerLegacyReadScopes {
		out[scope] = true
	}
	return out
}()

// viewerReadOnlyScopeList is the denial message: the sorted keys of
// viewerReadOnlyScopes minus the internal device marker. Derived rather than
// hand-listed so the message cannot drift from the ceiling it describes.
var viewerReadOnlyScopeList = func() string {
	names := make([]string, 0, len(viewerReadOnlyScopes))
	for scope := range viewerReadOnlyScopes {
		if scope == deviceAPIScope {
			continue
		}
		names = append(names, scope)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}()

// validateTokenScopes returns an error naming the first requested scope that is
// absent from allowed. allowed is ValidApiTokenScopes for internal mint paths
// and UserMintableScopes for every user-facing create/update surface.
func validateTokenScopes(scopes, allowed []string) error {
	for _, scope := range scopes {
		valid := false
		for _, validScope := range allowed {
			if scope == validScope {
				valid = true
				break
			}
		}
		if !valid {
			return apperror.ErrBadRequest.WithMessage("invalid scope: " + scope)
		}
	}
	return nil
}

// platformScopes are the platform-tier scopes whose minting requires the
// platform authority (an active superadmin_full). Bare "admin" is folded into
// "admin:all" + platform per #1041 E1:
// it is no longer mintable by an unprivileged caller; only a superadmin_full may
// grant either.
var platformScopes = map[string]bool{
	"admin":     true,
	"admin:all": true,
}

// errPlatformScopeDenied is returned when a caller attempts to grant a
// platform-tier scope (admin or admin:all) without superadmin_full privileges.
// The code is intentionally the legacy "admin-all-scope-denied" — the gateway
// consumers match that string (apps/web-ui/gateway/api_tokens_handlers_test.go)
// — rather than a renamed code that would break the client contract.
var errPlatformScopeDenied = apperror.New(403, "admin-all-scope-denied",
	"admin and admin:all scopes require superadmin_full privileges")

// errProjectAdminScopeDenied is returned when a caller attempts to grant the
// project:admin scope without a project-bound token minted by a project admin
// (or the owning org's org_admin). Account-level tokens (no project binding)
// may never carry it.
var errProjectAdminScopeDenied = apperror.New(403, "project-admin-scope-denied",
	"project:admin requires a project-bound token minted by a project admin")

// scopesContainPlatformScope reports whether scopes includes a platform-tier
// scope (bare admin or admin:all).
func scopesContainPlatformScope(scopes []string) bool {
	for _, sc := range scopes {
		if platformScopes[sc] {
			return true
		}
	}
	return false
}

// checkPlatformScopeGrant rejects platform-tier scopes (admin / admin:all)
// unless the caller is a superadmin_full. Bare admin and admin:all share the
// same platform authority: admin:all is the umbrella (it implies admin via
// ScopeImplies), so a caller who may not grant admin:all may not grant bare
// admin either (#1041 E1).
func (s *Service) checkPlatformScopeGrant(ctx context.Context, userID string, scopes []string) error {
	if !scopesContainPlatformScope(scopes) {
		return nil
	}
	allowed, err := s.repo.CanGrantAdminAll(ctx, userID)
	if err != nil {
		return err
	}
	if !allowed {
		return errPlatformScopeDenied
	}
	return nil
}

// scopesContainProjectAdmin reports whether scopes includes the project:admin
// umbrella scope.
func scopesContainProjectAdmin(scopes []string) bool {
	for _, sc := range scopes {
		if sc == "project:admin" {
			return true
		}
	}
	return false
}

// checkProjectAdminScopeGrant rejects the project:admin scope unless it is
// minted on a project-bound token by a project admin (or the owning org's
// org_admin). Account-level tokens (projectID == "") may never carry it.
func (s *Service) checkProjectAdminScopeGrant(ctx context.Context, projectID, userID string, scopes []string) error {
	if !scopesContainProjectAdmin(scopes) {
		return nil
	}
	if projectID == "" {
		return errProjectAdminScopeDenied
	}
	allowed, err := s.repo.CanGrantProjectAdmin(ctx, projectID, userID)
	if err != nil {
		return err
	}
	if !allowed {
		return errProjectAdminScopeDenied
	}
	return nil
}

// agentCallScope is the reserved marker scope minted only by the internal
// per-agent MCP share lifecycle. It mirrors mcp.AgentCallScope but is declared
// here to avoid importing domain/mcp (which imports this package).
const agentCallScope = "mcp:agent-call"

// shareAgentChatScope is the reserved marker scope minted only by the internal
// public agent-share link lifecycle (domain/agents share service). It is
// deliberately absent from user-facing token creation.
const shareAgentChatScope = "share:agent-chat"

// deviceAPIScope is the reserved marker scope minted only by the internal
// scoped per-device credential lifecycle (Service.CreateDeviceToken). It is
// deliberately absent from user-facing token creation. Its presence marks a
// token as device-class so the gateway (surface allowlist) and the server
// (exact-set ceiling + surface guard) can constrain it.
const deviceAPIScope = "device:api"

// deviceAPIScopes is the hardcoded scope set minted on every device credential.
// It is the authoritative ceiling: the reserved device:api marker plus the
// read-only agents/data families, strictly below project_viewer. No caller may
// attach or widen this set — CreateDeviceToken hardcodes it and the server
// enforces the exact set at validation time (rejectDeviceTokenOutsideSurface).
var deviceAPIScopes = []string{deviceAPIScope, "agents:read", "data:read"}

// webhookTriggerScope is the reserved marker scope minted only by the internal
// gateway→memory webhook trigger credential lifecycle (Service.CreateWebhookTriggerToken).
// It is deliberately absent from user-facing token creation. Its presence marks
// a token as webhook-trigger-class so the server (exact-set ceiling + surface
// guard) can constrain it to the trigger route and its query loopback.
const webhookTriggerScope = "webhook:trigger"

// webhookTriggerScopes is the hardcoded scope set minted on every webhook
// trigger credential. It is the authoritative ceiling: the reserved
// webhook:trigger marker plus agents:read/agents:write (the trigger route's own
// agents:write gate) and the data:read read family the review agent's in-process
// loopback needs (search-knowledge → /query, which is chat:use, and search via
// data:read). No caller may attach or widen this set — CreateWebhookTriggerToken
// hardcodes it and the server enforces the exact set at validation time.
var webhookTriggerScopes = []string{webhookTriggerScope, "agents:read", "agents:write", "data:read"}

// shareChatScopes is the scope set minted on a public agent-share link key: only
// the share:agent-chat marker, and nothing else. It must never carry a
// project-scoped scope (e.g. projects:read) — project/org context is resolved
// server-side from the binding, and a leaked share key must not be able to list
// the owner's projects or members.
var shareChatScopes = []string{shareAgentChatScope}

// ephemeralScopes is the hardcoded scope set minted on every ephemeral sandbox
// token (Service.CreateEphemeral). It is the ceiling for the sandbox container's
// MEMORY_ACCOUNT_API_KEY: the coarse read/write families plus the fine-grained
// graph/schema/branches/search/journal/skills/documents scopes the agent runner
// needs. It deliberately carries NO platform scope (admin / admin:all): those
// require an active superadmin_full (see checkPlatformScopeGrant) and the
// ephemeral mint runs on behalf of ordinary project members, who must never
// obtain platform authority through the sandbox path (#1041 E1).
var ephemeralScopes = []string{
	// Coarse-grained (legacy) — kept for backwards compat with route middleware
	"data:read", "data:write", "schema:read", "schema:write",
	"agents:read", "agents:write", "projects:read", "projects:write",
	// Fine-grained MCP scopes — agent runners need full graph + schema + branches
	"graph:read", "graph:write",
	"schema:migrate",
	"branches:read", "branches:write",
	"search",
	"journal:read", "journal:write",
	"skills:read", "skills:write",
	"documents:read", "documents:write",
}

// ephemeralReadOnlyScopes is the scope set minted for a credential-denying run
// (an agent profile with noWriteCredentials). Such a run keeps the token it
// needs to read through the API — the plan-mode investigation path — but must
// not be able to mutate state or start another run from its sandbox: a bash
// step can curl the API with MEMORY_ACCOUNT_API_KEY, so the tool bans alone are
// not a capability boundary (issue #1402).
//
// It is a strict subset of ephemeralScopes with every write family,
// schema:migrate and the branch/graph write half removed. No platform or
// reserved marker scope is present (nor may it ever be: CreateEphemeralReadOnly
// takes no scopes parameter, so no caller can widen it).
var ephemeralReadOnlyScopes = []string{
	"data:read",
	"schema:read",
	"agents:read",
	"projects:read",
	"graph:read",
	"branches:read",
	"search",
	"journal:read",
	"skills:read",
	"documents:read",
}

// Create creates a user-facing API token. It rejects the reserved agent-share
// marker scope; the internal per-agent share mint path uses
// CreateAgentShareToken instead.
func (s *Service) Create(ctx context.Context, projectID, userID, name string, scopes []string) (*CreateApiTokenResponseDTO, error) {
	return s.create(ctx, projectID, &userID, name, scopes, false, false, false, false, false, nil)
}

// CreateAgentShareToken mints a token that may carry the reserved
// mcp:agent-call marker. It must only be called by the per-agent MCP share
// lifecycle (domain/mcp/agent_mcp_share.go); all user-facing paths call Create.
func (s *Service) CreateAgentShareToken(ctx context.Context, projectID, userID, name string, scopes []string) (*CreateApiTokenResponseDTO, error) {
	return s.create(ctx, projectID, &userID, name, scopes, true, false, false, false, true, nil)
}

// CreateAgentShareTokenWithExpiry is CreateAgentShareToken with an optional
// token expiry. It backs the per-endpoint labeled keys, whose optional
// expiresAt maps straight onto core.api_tokens.expires_at.
func (s *Service) CreateAgentShareTokenWithExpiry(ctx context.Context, projectID, userID, name string, scopes []string, expiresAt *time.Time) (*CreateApiTokenResponseDTO, error) {
	return s.create(ctx, projectID, &userID, name, scopes, true, false, false, false, true, expiresAt)
}

// CreateAgentChatShareToken mints a public agent-share link key carrying the
// reserved share:agent-chat marker. The token is project-scoped but has
// user_id = NULL so it can never resolve as the owner for user-scoped
// endpoints. It must only be called by the agent-share link lifecycle
// (domain/agents); all user-facing paths call Create.
func (s *Service) CreateAgentChatShareToken(ctx context.Context, projectID, name string, expiresAt *time.Time) (*CreateApiTokenResponseDTO, error) {
	return s.create(ctx, projectID, nil, name, shareChatScopes, false, true, false, false, false, expiresAt)
}

// CreateDeviceToken mints a scoped per-device credential carrying the reserved
// device:api marker and the hardcoded read-only device scope set. The token is
// project-scoped and owned by the provisioning user (ownerUserID) so the device
// can read that user's private conversations; name and expiresAt carry the
// device's self-reported identity and the operator-configured lifetime. The
// scope set is hardcoded — there is no scopes parameter — so no caller can widen
// it. It must only be called by the device-provisioning lifecycle (the gateway's
// session-authenticated setup flow); all user-facing paths call Create.
func (s *Service) CreateDeviceToken(ctx context.Context, projectID, ownerUserID, name string, expiresAt *time.Time) (*CreateApiTokenResponseDTO, error) {
	owner := ownerUserID
	return s.create(ctx, projectID, &owner, name, deviceAPIScopes, false, false, true, false, true, expiresAt)
}

// CreateWebhookTriggerToken mints a scoped per-integration webhook trigger
// credential carrying the reserved webhook:trigger marker and the hardcoded
// webhook ceiling. The token is project-scoped with user_id = NULL (an
// integration is not a user); name carries the integration identity and
// expiresAt the operator-configured lifetime. The scope set is hardcoded — there
// is no scopes parameter — so no caller can widen it. It must only be called by
// the webhook-trigger credential lifecycle (operator/admin mint); all
// user-facing paths call Create and reject the marker.
func (s *Service) CreateWebhookTriggerToken(ctx context.Context, projectID, name string, expiresAt *time.Time) (*CreateApiTokenResponseDTO, error) {
	return s.create(ctx, projectID, nil, name, webhookTriggerScopes, false, false, false, true, true, expiresAt)
}

// rejectReservedScopes returns an error when scopes carries a reserved marker
// scope that the caller is not allowed to mint. allowAgentCall gates
// mcp:agent-call; allowShareChat gates share:agent-chat; allowDeviceAPI gates
// device:api; allowWebhookTrigger gates webhook:trigger.
func rejectReservedScopes(scopes []string, allowAgentCall, allowShareChat, allowDeviceAPI, allowWebhookTrigger bool) error {
	for _, scope := range scopes {
		if scope == agentCallScope && !allowAgentCall {
			return apperror.NewBadRequest("scope " + agentCallScope + " is reserved for agent MCP shares")
		}
		if scope == shareAgentChatScope && !allowShareChat {
			return apperror.NewBadRequest("scope " + shareAgentChatScope + " is reserved for public agent-share links")
		}
		if scope == deviceAPIScope && !allowDeviceAPI {
			return apperror.NewBadRequest("scope " + deviceAPIScope + " is reserved for scoped device credentials")
		}
		if scope == webhookTriggerScope && !allowWebhookTrigger {
			return apperror.NewBadRequest("scope " + webhookTriggerScope + " is reserved for webhook trigger integrations")
		}
	}
	return nil
}

// create is the shared implementation behind Create, CreateAgentShareToken,
// CreateAgentChatShareToken, CreateDeviceToken and CreateWebhookTriggerToken.
// allowAgentCallScope gates the reserved mcp:agent-call marker; allowShareChatScope
// gates share:agent-chat; allowDeviceAPIScope gates device:api; allowWebhookTrigger
// gates webhook:trigger; expiresAt, when non-nil, is persisted as the token's
// expiry. userID is nil for non-user tokens (share keys, webhook credentials):
// such tokens get user_id = NULL and skip the user-scoped checks. Device
// credentials pass the provisioning user so they inherit that user's private
// conversation access.
func (s *Service) create(ctx context.Context, projectID string, userID *string, name string, scopes []string, allowAgentCallScope, allowShareChatScope, allowDeviceAPIScope, allowWebhookTrigger, allowLegacyScopes bool, expiresAt *time.Time) (*CreateApiTokenResponseDTO, error) {
	if err := rejectReservedScopes(scopes, allowAgentCallScope, allowShareChatScope, allowDeviceAPIScope, allowWebhookTrigger); err != nil {
		return nil, err
	}
	// Validate scopes. User-facing paths (allowLegacyScopes=false) may not
	// request the retired data:read/data:write umbrellas; internal mint paths
	// keep the full validity list so their hardcoded ceilings still mint.
	allowed := ValidApiTokenScopes
	if !allowLegacyScopes {
		allowed = UserMintableScopes
	}
	if err := validateTokenScopes(scopes, allowed); err != nil {
		return nil, err
	}

	uid := ""
	if userID != nil {
		uid = *userID
	}

	// admin / admin:all require superadmin_full privileges
	if err := s.checkPlatformScopeGrant(ctx, uid, scopes); err != nil {
		return nil, err
	}

	// project:admin requires a project-bound token minted by a project admin
	if err := s.checkProjectAdminScopeGrant(ctx, projectID, uid, scopes); err != nil {
		return nil, err
	}

	// Viewers may only create read-only tokens. Internal mint paths pass
	// allowLegacyScopes=true and carry a hardcoded ceiling that may include the
	// retired data:read umbrella (deviceAPIScopes), so they are checked against
	// the stored read set; user-facing paths are checked against the mintable
	// one.
	if uid != "" && projectID != "" {
		role, err := s.repo.GetUserProjectRole(ctx, projectID, uid)
		if err != nil {
			return nil, err
		}
		if role == "project_viewer" {
			ceiling := viewerReadOnlyScopes
			if allowLegacyScopes {
				ceiling = viewerStoredReadScopes
			}
			for _, scope := range scopes {
				if !ceiling[scope] {
					return nil, apperror.New(403, "viewer-write-scope-denied",
						"project_viewer may only request read-only scopes ("+viewerReadOnlyScopeList+")")
				}
			}
		}
	}

	// Check for duplicate name (matches DB unique index on user_id + name).
	// Skipped for non-user tokens (user_id IS NULL has no name uniqueness).
	if userID != nil {
		existing, err := s.repo.FindByUserAndProjectAndName(ctx, uid, projectID, name)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			return nil, apperror.New(409, "token_name_exists", "A token named \""+name+"\" already exists for this project")
		}
	}

	// Generate token
	rawToken, err := generateToken()
	if err != nil {
		return nil, apperror.ErrInternal.WithInternal(err)
	}

	// Encrypt the raw token for later retrieval
	var tokenEncrypted *string
	if s.enc != nil && s.enc.IsConfigured() {
		encrypted, encErr := s.enc.EncryptJSON(ctx, rawToken)
		if encErr != nil {
			s.log.Warn("failed to encrypt token for storage, token will not be retrievable later",
				slog.String("error", encErr.Error()))
		} else {
			tokenEncrypted = &encrypted
		}
	}

	// Create token record
	token := &ApiToken{
		ProjectID:      &projectID,
		UserID:         userID,
		Name:           name,
		TokenHash:      hashToken(rawToken),
		TokenPrefix:    getTokenPrefix(rawToken),
		TokenEncrypted: tokenEncrypted,
		Scopes:         scopes,
		ExpiresAt:      expiresAt,
	}

	if err := s.repo.Create(ctx, token); err != nil {
		return nil, err
	}

	s.log.Info("created API token",
		slog.String("name", name),
		slog.String("tokenPrefix", token.TokenPrefix),
		slog.String("projectID", projectID))

	return &CreateApiTokenResponseDTO{
		ApiTokenDTO: token.ToDTO(),
		Token:       rawToken, // Only returned at creation time
	}, nil
}

// GetUserProjectRole returns the role of a user in a project ("" if not a member).
func (s *Service) GetUserProjectRole(ctx context.Context, projectID, userID string) (string, error) {
	return s.repo.GetUserProjectRole(ctx, projectID, userID)
}

// ListByProject returns all tokens for a project, marking the caller's own
// tokens via OwnedByCaller.
func (s *Service) ListByProject(ctx context.Context, projectID, callerUserID string) (*ApiTokenListResponseDTO, error) {
	tokens, err := s.repo.ListByProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	dtos := make([]ApiTokenDTO, len(tokens))
	for i, t := range tokens {
		dtos[i] = t.ToDTO()
		dtos[i].OwnedByCaller = t.UserID != nil && *t.UserID == callerUserID
	}

	return &ApiTokenListResponseDTO{
		Tokens: dtos,
		Total:  len(dtos),
	}, nil
}

// GetByID returns a token by ID, including the decrypted token value if available
func (s *Service) GetByID(ctx context.Context, tokenID, projectID string) (*GetApiTokenResponseDTO, error) {
	token, err := s.repo.GetByID(ctx, tokenID, projectID)
	if err != nil {
		return nil, err
	}
	if token == nil {
		return nil, nil
	}

	dto := &GetApiTokenResponseDTO{
		ApiTokenDTO: token.ToDTO(),
	}

	// Decrypt the token if available
	if token.TokenEncrypted != nil && *token.TokenEncrypted != "" && s.enc != nil && s.enc.IsConfigured() {
		decrypted, decErr := s.enc.Decrypt(ctx, *token.TokenEncrypted)
		if decErr != nil {
			s.log.Warn("failed to decrypt stored token",
				slog.String("tokenID", tokenID),
				slog.String("error", decErr.Error()))
		} else if val, ok := decrypted["value"]; ok {
			if tokenStr, ok := val.(string); ok {
				dto.Token = tokenStr
			}
		}
	}

	return dto, nil
}

// Revoke revokes a token
func (s *Service) Revoke(ctx context.Context, tokenID, projectID, userID string) error {
	// Check if token exists
	token, err := s.repo.GetByID(ctx, tokenID, projectID)
	if err != nil {
		return err
	}
	if token == nil {
		return apperror.ErrNotFound.WithMessage("Token not found")
	}

	// Check if already revoked
	if token.RevokedAt != nil {
		return apperror.New(409, "token_already_revoked", "Token is already revoked")
	}

	// Revoke
	revoked, err := s.repo.Revoke(ctx, tokenID, projectID)
	if err != nil {
		return err
	}
	if !revoked {
		return apperror.ErrNotFound.WithMessage("Token not found")
	}

	s.log.Info("revoked API token",
		slog.String("name", token.Name),
		slog.String("tokenPrefix", token.TokenPrefix),
		slog.String("userID", userID))

	return nil
}

// CreateAccountToken creates a new account-level (non-project-bound) API token
func (s *Service) CreateAccountToken(ctx context.Context, userID, name string, scopes []string) (*CreateApiTokenResponseDTO, error) {
	if err := rejectReservedScopes(scopes, false, false, false, false); err != nil {
		return nil, err
	}
	// Validate scopes against the user-mintable subset.
	if err := validateTokenScopes(scopes, UserMintableScopes); err != nil {
		return nil, err
	}

	// admin / admin:all require superadmin_full privileges
	if err := s.checkPlatformScopeGrant(ctx, userID, scopes); err != nil {
		return nil, err
	}

	// project:admin may not be minted on an account-level (unbound) token
	if err := s.checkProjectAdminScopeGrant(ctx, "", userID, scopes); err != nil {
		return nil, err
	}

	// Check for duplicate name (among active account tokens for this user)
	existing, err := s.repo.FindByUserAndName(ctx, userID, name)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, apperror.New(409, "token_name_exists", "An account token named \""+name+"\" already exists")
	}

	// Generate token
	rawToken, err := generateToken()
	if err != nil {
		return nil, apperror.ErrInternal.WithInternal(err)
	}

	// Encrypt the raw token for later retrieval
	var tokenEncrypted *string
	if s.enc != nil && s.enc.IsConfigured() {
		encrypted, encErr := s.enc.EncryptJSON(ctx, rawToken)
		if encErr != nil {
			s.log.Warn("failed to encrypt token for storage, token will not be retrievable later",
				slog.String("error", encErr.Error()))
		} else {
			tokenEncrypted = &encrypted
		}
	}

	// Create token record with project_id = NULL
	token := &ApiToken{
		ProjectID:      nil, // account-level: no project binding
		UserID:         &userID,
		Name:           name,
		TokenHash:      hashToken(rawToken),
		TokenPrefix:    getTokenPrefix(rawToken),
		TokenEncrypted: tokenEncrypted,
		Scopes:         scopes,
	}

	if err := s.repo.CreateAccountToken(ctx, token); err != nil {
		return nil, err
	}

	s.log.Info("created account API token",
		slog.String("name", name),
		slog.String("tokenPrefix", token.TokenPrefix),
		slog.String("userID", userID))

	return &CreateApiTokenResponseDTO{
		ApiTokenDTO: token.ToDTO(),
		Token:       rawToken,
	}, nil
}

// ListAccountTokens returns all account-level tokens for a user
func (s *Service) ListAccountTokens(ctx context.Context, userID string) (*ApiTokenListResponseDTO, error) {
	tokens, err := s.repo.ListByUser(ctx, userID)
	if err != nil {
		return nil, err
	}

	dtos := make([]ApiTokenDTO, len(tokens))
	for i, t := range tokens {
		dtos[i] = t.ToDTO()
	}

	return &ApiTokenListResponseDTO{
		Tokens: dtos,
		Total:  len(dtos),
	}, nil
}

// GetAccountToken returns an account-level token by ID, owned by the user
func (s *Service) GetAccountToken(ctx context.Context, tokenID, userID string) (*GetApiTokenResponseDTO, error) {
	token, err := s.repo.GetByIDAndUser(ctx, tokenID, userID)
	if err != nil {
		return nil, err
	}
	if token == nil {
		return nil, nil
	}

	dto := &GetApiTokenResponseDTO{
		ApiTokenDTO: token.ToDTO(),
	}

	// Decrypt the token if available
	if token.TokenEncrypted != nil && *token.TokenEncrypted != "" && s.enc != nil && s.enc.IsConfigured() {
		decrypted, decErr := s.enc.Decrypt(ctx, *token.TokenEncrypted)
		if decErr != nil {
			s.log.Warn("failed to decrypt stored token",
				slog.String("tokenID", tokenID),
				slog.String("error", decErr.Error()))
		} else if val, ok := decrypted["value"]; ok {
			if tokenStr, ok := val.(string); ok {
				dto.Token = tokenStr
			}
		}
	}

	return dto, nil
}

// CreateEphemeral mints a short-lived project-scoped emt_* token for use inside
// sandbox containers. The token is bound to the given project and expires after
// ttl from now. If userID is non-empty the token acts on behalf of that user
// (enabling org-level queries such as listing all projects). The caller must
// call RevokeEphemeral when the sandbox is torn down to ensure early revocation.
//
// Returns (tokenID, rawToken, error). rawToken must be injected into the container
// as MEMORY_ACCOUNT_API_KEY; it is never stored in plaintext.
func (s *Service) CreateEphemeral(ctx context.Context, projectID, orgID, userID string, ttl time.Duration) (tokenID, rawToken string, err error) {
	return s.createEphemeral(ctx, projectID, orgID, userID, ttl, ephemeralScopes)
}

// CreateEphemeralReadOnly mints the credential a credential-denying agent run
// (a profile with noWriteCredentials) uses inside its sandbox. It differs from
// CreateEphemeral only in the scope set: the read-only set above, with no
// state-mutating or run-starting scope. The caller is the executor, which
// substitutes it for any broader caller token before the sandbox is
// provisioned, so a bash/curl step cannot escalate the denied write.
//
// There is deliberately no scopes parameter: the ceiling is hardcoded so no
// caller can mint a "read-only" token wider than the set this method promises.
func (s *Service) CreateEphemeralReadOnly(ctx context.Context, projectID, orgID, userID string, ttl time.Duration) (tokenID, rawToken string, err error) {
	return s.createEphemeral(ctx, projectID, orgID, userID, ttl, ephemeralReadOnlyScopes)
}

func (s *Service) createEphemeral(ctx context.Context, projectID, orgID, userID string, ttl time.Duration, scopes []string) (tokenID, rawToken string, err error) {
	// Generate a new emt_* token
	raw, genErr := generateToken()
	if genErr != nil {
		return "", "", apperror.ErrInternal.WithInternal(genErr)
	}

	// Ephemeral tokens are minted on behalf of the calling user. Storing the real
	// user ID allows the token to perform org-level queries (e.g. list all projects)
	// just like a regular API token. ProjectID is intentionally left nil so the
	// token is not restricted to a single project — the Python script may need to
	// operate across multiple projects. Security is enforced through scopes and the
	// user's own org membership.
	expiresAt := time.Now().Add(ttl)
	var uid *string
	if userID != "" {
		uid = &userID
	}
	token := &ApiToken{
		ProjectID:   nil, // org-level (not project-restricted) for cross-project operations
		UserID:      uid,
		Name:        fmt.Sprintf("ephemeral-sandbox-%d", time.Now().UnixMilli()),
		TokenHash:   hashToken(raw),
		TokenPrefix: getTokenPrefix(raw),
		Scopes:      append([]string(nil), scopes...),
		ExpiresAt:   &expiresAt,
	}

	if err := s.repo.Create(ctx, token); err != nil {
		return "", "", fmt.Errorf("CreateEphemeral: %w", err)
	}

	s.log.Info("created ephemeral sandbox token",
		slog.String("token_id", token.ID),
		slog.String("project_id", projectID),
		slog.Time("expires_at", expiresAt),
	)

	return token.ID, raw, nil
}

// RevokeEphemeral immediately revokes an ephemeral token by ID.
// Non-fatal: logs a warning on failure but does not return an error so teardown
// cannot be blocked.
func (s *Service) RevokeEphemeral(ctx context.Context, tokenID string) {
	if tokenID == "" {
		return
	}
	if _, err := s.repo.RevokeByID(ctx, tokenID); err != nil {
		s.log.Warn("failed to revoke ephemeral sandbox token",
			slog.String("token_id", tokenID),
			slog.String("error", err.Error()),
		)
	} else {
		s.log.Info("revoked ephemeral sandbox token", slog.String("token_id", tokenID))
	}
}

// UpdateScopes updates the scopes of a non-revoked project token.
func (s *Service) UpdateScopes(ctx context.Context, tokenID, projectID, userID string, scopes []string) (*ApiTokenDTO, error) {
	if err := rejectReservedScopes(scopes, false, false, false, false); err != nil {
		return nil, err
	}
	// Validate scopes against the user-mintable subset.
	if err := validateTokenScopes(scopes, UserMintableScopes); err != nil {
		return nil, err
	}

	// admin / admin:all require superadmin_full privileges
	if err := s.checkPlatformScopeGrant(ctx, userID, scopes); err != nil {
		return nil, err
	}

	// project:admin requires a project-bound token minted by a project admin
	if err := s.checkProjectAdminScopeGrant(ctx, projectID, userID, scopes); err != nil {
		return nil, err
	}

	// Viewers may only set read-only scopes
	if userID != "" && projectID != "" {
		role, err := s.repo.GetUserProjectRole(ctx, projectID, userID)
		if err != nil {
			return nil, err
		}
		if role == "project_viewer" {
			for _, scope := range scopes {
				if !viewerReadOnlyScopes[scope] {
					return nil, apperror.New(403, "viewer-write-scope-denied",
						"project_viewer may only request read-only scopes ("+viewerReadOnlyScopeList+")")
				}
			}
		}
	}

	updated, err := s.repo.UpdateScopes(ctx, tokenID, projectID, scopes)
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, apperror.ErrNotFound.WithMessage("Token not found or already revoked")
	}

	token, err := s.repo.GetByID(ctx, tokenID, projectID)
	if err != nil {
		return nil, err
	}
	if token == nil {
		return nil, apperror.ErrNotFound.WithMessage("Token not found")
	}

	dto := token.ToDTO()
	s.log.Info("updated API token scopes",
		slog.String("tokenID", tokenID),
		slog.String("projectID", projectID))
	return &dto, nil
}

// UpdateAccountTokenScopes updates the scopes of a non-revoked account-level token.
func (s *Service) UpdateAccountTokenScopes(ctx context.Context, tokenID, userID string, scopes []string) (*ApiTokenDTO, error) {
	if err := rejectReservedScopes(scopes, false, false, false, false); err != nil {
		return nil, err
	}
	// Validate scopes against the user-mintable subset.
	if err := validateTokenScopes(scopes, UserMintableScopes); err != nil {
		return nil, err
	}

	// admin / admin:all require superadmin_full privileges
	if err := s.checkPlatformScopeGrant(ctx, userID, scopes); err != nil {
		return nil, err
	}

	// project:admin may not be minted on an account-level (unbound) token
	if err := s.checkProjectAdminScopeGrant(ctx, "", userID, scopes); err != nil {
		return nil, err
	}

	updated, err := s.repo.UpdateScopesByUser(ctx, tokenID, userID, scopes)
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, apperror.ErrNotFound.WithMessage("Token not found or already revoked")
	}

	token, err := s.repo.GetByIDAndUser(ctx, tokenID, userID)
	if err != nil {
		return nil, err
	}
	if token == nil {
		return nil, apperror.ErrNotFound.WithMessage("Token not found")
	}

	dto := token.ToDTO()
	s.log.Info("updated account token scopes",
		slog.String("tokenID", tokenID),
		slog.String("userID", userID))
	return &dto, nil
}

// Regenerate atomically revokes a project token and creates a new one with the same name and scopes.
// Returns the new token (with plaintext value). If the insert fails, the revoke is rolled back.
func (s *Service) Regenerate(ctx context.Context, tokenID, projectID, userID string) (*CreateApiTokenResponseDTO, error) {
	return s.regenerate(ctx, tokenID, projectID, userID, nil)
}

// RegenerateWith is Regenerate plus an after-hook invoked inside the same
// transaction after the replacement token row is inserted. The MCP share
// rotation uses it to update the instance's token_id atomically with the new
// token, so a failure cannot leave an orphan active token.
func (s *Service) RegenerateWith(ctx context.Context, tokenID, projectID, userID string, after func(ctx context.Context, tx bun.Tx, newTokenID string) error) (*CreateApiTokenResponseDTO, error) {
	return s.regenerate(ctx, tokenID, projectID, userID, after)
}

func (s *Service) regenerate(ctx context.Context, tokenID, projectID, userID string, after func(context.Context, bun.Tx, string) error) (*CreateApiTokenResponseDTO, error) {
	// Fetch existing token to get name + scopes
	existing, err := s.repo.GetByID(ctx, tokenID, projectID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, apperror.ErrNotFound.WithMessage("Token not found")
	}
	if existing.RevokedAt != nil {
		return nil, apperror.New(409, "token_already_revoked", "Token is already revoked")
	}

	// Viewer scope restriction. This inspects the token's *stored* scopes, which
	// may include a retired read umbrella minted before the umbrellas were
	// retired (or a device credential's hardcoded set), so it admits the stored
	// read set rather than the mintable one — otherwise rotating a viewer's
	// read-only legacy token would be impossible and the only remaining path
	// would be create-replacement.
	if userID != "" && projectID != "" {
		role, err := s.repo.GetUserProjectRole(ctx, projectID, userID)
		if err != nil {
			return nil, err
		}
		if role == "project_viewer" {
			for _, scope := range existing.Scopes {
				if !viewerStoredReadScopes[scope] {
					return nil, apperror.New(403, "viewer-write-scope-denied",
						"project_viewer may only regenerate tokens with read-only scopes")
				}
			}
		}
	}

	// Re-validate scopes through the platform gate: a token that carries a
	// platform scope (admin / admin:all) may have been minted when the caller
	// held superadmin_full, but the caller must still hold it to regenerate.
	// Without this re-check a revoked grant would let a caller copy a scope it
	// can no longer mint (#1041 E1).
	if err := s.checkPlatformScopeGrant(ctx, userID, existing.Scopes); err != nil {
		return nil, err
	}

	// Re-validate the project:admin umbrella through the same mint gate: a token
	// carrying project:admin must only be regenerated by a caller who is still a
	// project_admin of the project (or an org_admin of its owning org). Without
	// this re-check any project member could copy an existing project:admin
	// token it can no longer mint — the project-tier counterpart of the #1041 E1
	// platform re-check above.
	if err := s.checkProjectAdminScopeGrant(ctx, projectID, userID, existing.Scopes); err != nil {
		return nil, err
	}

	// Generate new token material before the transaction
	rawToken, err := generateToken()
	if err != nil {
		return nil, apperror.ErrInternal.WithInternal(err)
	}

	var tokenEncrypted *string
	if s.enc != nil && s.enc.IsConfigured() {
		encrypted, encErr := s.enc.EncryptJSON(ctx, rawToken)
		if encErr != nil {
			s.log.Warn("failed to encrypt regenerated token for storage",
				slog.String("error", encErr.Error()))
		} else {
			tokenEncrypted = &encrypted
		}
	}

	newToken := &ApiToken{
		ProjectID:      &projectID,
		UserID:         existing.UserID,
		Name:           existing.Name,
		TokenHash:      hashToken(rawToken),
		TokenPrefix:    getTokenPrefix(rawToken),
		TokenEncrypted: tokenEncrypted,
		Scopes:         existing.Scopes,
	}

	// Atomic: revoke old, insert new
	if err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		result, err := tx.NewUpdate().
			Model((*ApiToken)(nil)).
			Set("revoked_at = NOW()").
			Where("id = ?", tokenID).
			Where("project_id = ?", projectID).
			Where("revoked_at IS NULL").
			Exec(ctx)
		if err != nil {
			return apperror.ErrDatabase.WithInternal(err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return apperror.ErrDatabase.WithInternal(err)
		}
		if rows == 0 {
			return apperror.ErrNotFound.WithMessage("Token not found or already revoked")
		}

		if _, err := tx.NewInsert().Model(newToken).Exec(ctx); err != nil {
			return apperror.ErrDatabase.WithInternal(err)
		}
		if after != nil {
			if err := after(ctx, tx, newToken.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	s.log.Info("regenerated project API token",
		slog.String("name", existing.Name),
		slog.String("oldID", tokenID),
		slog.String("newID", newToken.ID),
		slog.String("projectID", projectID))

	return &CreateApiTokenResponseDTO{
		ApiTokenDTO: newToken.ToDTO(),
		Token:       rawToken,
	}, nil
}

// RegenerateAccountToken atomically revokes an account-level token and creates a new one
// with the same name and scopes. Returns the new token (with plaintext value).
func (s *Service) RegenerateAccountToken(ctx context.Context, tokenID, userID string) (*CreateApiTokenResponseDTO, error) {
	// Fetch existing token
	existing, err := s.repo.GetByIDAndUser(ctx, tokenID, userID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		// Token not found as account-level — check if it's a project-scoped token owned by this user.
		// If so, delegate transparently so the caller doesn't need to know the project ID.
		projectToken, lookupErr := s.repo.GetByIDForUser(ctx, tokenID, userID)
		if lookupErr == nil && projectToken != nil && projectToken.ProjectID != nil {
			return s.Regenerate(ctx, tokenID, *projectToken.ProjectID, userID)
		}
		return nil, apperror.ErrNotFound.WithMessage("Token not found")
	}
	if existing.RevokedAt != nil {
		return nil, apperror.New(409, "token_already_revoked", "Token is already revoked")
	}

	// Re-validate scopes through the platform gate (see regenerate): a caller
	// must still hold superadmin_full to regenerate a token carrying admin or
	// admin:all, so a revoked grant cannot copy a now-unmintable scope.
	if err := s.checkPlatformScopeGrant(ctx, userID, existing.Scopes); err != nil {
		return nil, err
	}

	// An account-level token must never carry project:admin (see
	// CreateAccountToken); the empty projectID makes this fail closed if one ever
	// did, mirroring the platform re-check above.
	if err := s.checkProjectAdminScopeGrant(ctx, "", userID, existing.Scopes); err != nil {
		return nil, err
	}

	// Generate new token material
	rawToken, err := generateToken()
	if err != nil {
		return nil, apperror.ErrInternal.WithInternal(err)
	}

	var tokenEncrypted *string
	if s.enc != nil && s.enc.IsConfigured() {
		encrypted, encErr := s.enc.EncryptJSON(ctx, rawToken)
		if encErr != nil {
			s.log.Warn("failed to encrypt regenerated account token for storage",
				slog.String("error", encErr.Error()))
		} else {
			tokenEncrypted = &encrypted
		}
	}

	newToken := &ApiToken{
		ProjectID:      nil,
		UserID:         &userID,
		Name:           existing.Name,
		TokenHash:      hashToken(rawToken),
		TokenPrefix:    getTokenPrefix(rawToken),
		TokenEncrypted: tokenEncrypted,
		Scopes:         existing.Scopes,
	}

	// Atomic: revoke old, insert new
	if err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		result, err := tx.NewUpdate().
			Model((*ApiToken)(nil)).
			Set("revoked_at = NOW()").
			Where("id = ?", tokenID).
			Where("user_id = ?", userID).
			Where("project_id IS NULL").
			Where("revoked_at IS NULL").
			Exec(ctx)
		if err != nil {
			return apperror.ErrDatabase.WithInternal(err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return apperror.ErrDatabase.WithInternal(err)
		}
		if rows == 0 {
			return apperror.ErrNotFound.WithMessage("Token not found or already revoked")
		}

		if _, err := tx.NewInsert().Model(newToken).Exec(ctx); err != nil {
			return apperror.ErrDatabase.WithInternal(err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	s.log.Info("regenerated account API token",
		slog.String("name", existing.Name),
		slog.String("oldID", tokenID),
		slog.String("newID", newToken.ID),
		slog.String("userID", userID))

	return &CreateApiTokenResponseDTO{
		ApiTokenDTO: newToken.ToDTO(),
		Token:       rawToken,
	}, nil
}

// RevokeAccountToken revokes an account-level token owned by the user
func (s *Service) RevokeAccountToken(ctx context.Context, tokenID, userID string) error {
	// Check if token exists
	token, err := s.repo.GetByIDAndUser(ctx, tokenID, userID)
	if err != nil {
		return err
	}
	if token == nil {
		return apperror.ErrNotFound.WithMessage("Token not found")
	}

	// Check if already revoked
	if token.RevokedAt != nil {
		return apperror.New(409, "token_already_revoked", "Token is already revoked")
	}

	revoked, err := s.repo.RevokeByUser(ctx, tokenID, userID)
	if err != nil {
		return err
	}
	if !revoked {
		return apperror.ErrNotFound.WithMessage("Token not found")
	}

	s.log.Info("revoked account API token",
		slog.String("name", token.Name),
		slog.String("tokenPrefix", token.TokenPrefix),
		slog.String("userID", userID))

	return nil
}

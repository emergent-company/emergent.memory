package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/uptrace/bun"
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// AuthUser represents an authenticated user
type AuthUser struct {
	// Internal UUID primary key from user_profiles.id
	ID string `json:"id"`

	// External auth provider ID (e.g., Zitadel subject) from user_profiles.zitadel_user_id
	Sub string `json:"sub"`

	// User's email address
	Email string `json:"email,omitempty"`

	// Granted scopes from token
	Scopes []string `json:"scopes,omitempty"`

	// Project ID from X-Project-ID header
	ProjectID string `json:"projectId,omitempty"`

	// Organization ID from X-Org-ID header
	OrgID string `json:"orgId,omitempty"`

	// API token project ID (if authenticated via API token)
	APITokenProjectID string `json:"apiTokenProjectId,omitempty"`

	// API token ID (if authenticated via API token)
	APITokenID string `json:"apiTokenId,omitempty"`
}

// ContextKey for storing auth user in context
type contextKey string

const (
	UserContextKey    contextKey = "auth_user"
	ProjectContextKey contextKey = "project_context"
)

// HasScope returns true if the user has the given scope (respecting scope expansion).
func (u *AuthUser) HasScope(scope string) bool {
	return expandScopes(u.Scopes)[scope]
}

// GetUser retrieves the authenticated user from the Echo context
func GetUser(c *echo.Context) *AuthUser {
	if user, ok := c.Get(string(UserContextKey)).(*AuthUser); ok {
		return user
	}
	return nil
}

// GetProjectID extracts and parses the project ID from the auth user context.
// Returns ErrUnauthorized if no user, or ErrBadRequest if no project ID.
func GetProjectID(c *echo.Context) (string, error) {
	user := GetUser(c)
	if user == nil {
		return "", apperror.ErrUnauthorized
	}

	// First check API token project ID (automatically set for API token auth)
	if user.APITokenProjectID != "" {
		return user.APITokenProjectID, nil
	}

	// Then check X-Project-ID header
	if user.ProjectID == "" {
		return "", apperror.ErrBadRequest.WithMessage("x-project-id header required")
	}

	return user.ProjectID, nil
}

// tokenIntrospector is the subset of ZitadelService used by token validation.
// It is an interface so both the introspection and userinfo paths can be faked
// in unit tests.
type tokenIntrospector interface {
	Introspect(ctx context.Context, token string) (*IntrospectionResult, error)
	GetUserInfo(ctx context.Context, accessToken string) (*UserInfoResult, error)
}

// userProfileEnsurer is the subset of UserProfileService used by authentication.
// It is an interface so the token-validation pipeline can be exercised with a
// fake profile store in unit tests.
type userProfileEnsurer interface {
	GetByID(ctx context.Context, id string) (*UserProfile, error)
	EnsureProfile(ctx context.Context, subjectID string, info *UserProfileInfo) (*UserProfile, bool, error)
}

// Middleware handles authentication for routes
type Middleware struct {
	db               bun.IDB
	cfg              *config.Config
	log              *slog.Logger
	userSvc          userProfileEnsurer
	zitadelSvc       tokenIntrospector
	autoProvisionSvc AutoProvisionService
	debugToken       string

	// roleLookup is a test seam for the project membership role query.
	// When nil, dbProjectRole is used.
	roleLookup projectRoleLookup

	// superadminLookup, projectOrgLookup and orgAdminLookup are test seams for
	// the entitlement-tier queries. When nil, the corresponding db* method is used.
	superadminLookup superadminRoleLookup
	projectOrgLookup projectOrgLookup
	orgAdminLookup   orgAdminLookup
	orgMemberLookup  orgMemberLookup

	// introspectCacheLookup is a test seam for the DB-backed introspection
	// cache read. When nil, getCachedIntrospection queries the database.
	introspectCacheLookup func(ctx context.Context, token string) (*TokenClaims, error)

	// tokenUsage records last_used_at for validated emt_* tokens (throttled,
	// non-blocking; see tokenUsageTracker). Nil-safe when unset.
	tokenUsage *tokenUsageTracker

	// activity records member last-seen / daily activity buckets (throttled,
	// non-blocking; see activityTracker). Nil-safe when unset.
	activity *activityTracker
}

// MiddlewareParams holds the dependencies for creating the auth middleware.
type MiddlewareParams struct {
	fx.In
	DB               bun.IDB
	Cfg              *config.Config
	Log              *slog.Logger
	UserSvc          *UserProfileService
	AutoProvisionSvc AutoProvisionService `optional:"true"`
}

// NewMiddleware creates a new auth middleware
func NewMiddleware(p MiddlewareParams) *Middleware {
	m := &Middleware{
		db:               p.DB,
		cfg:              p.Cfg,
		log:              p.Log.With(logger.Scope("auth")),
		userSvc:          p.UserSvc,
		zitadelSvc:       NewZitadelService(p.DB, p.Cfg, p.Log),
		autoProvisionSvc: p.AutoProvisionSvc,
		tokenUsage:       newTokenUsageTracker(p.DB, p.Log.With(logger.Scope("auth"))),
		activity:         newActivityTracker(p.DB, p.Log.With(logger.Scope("auth"))),
	}

	// Set up debug token for development
	if p.Cfg.Debug && p.Cfg.Zitadel.DebugToken != "" {
		m.debugToken = "Bearer " + p.Cfg.Zitadel.DebugToken
	}

	return m
}

// shareAgentChatScope is the reserved marker scope minted on public agent-share
// link keys. It is only valid under /api/share/agent (see RequireAuth).
const shareAgentChatScope = "share:agent-chat"

// agentCallScope is the reserved marker scope minted only on per-agent MCP
// endpoint credentials (domain/mcp.AgentCallScope). Declared here to avoid a
// dependency on domain/mcp; the two strings must stay in step.
const agentCallScope = "mcp:agent-call"

// hasScope reports whether scopes contains want.
func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

// hasShareChatScope reports whether scopes contains the share:agent-chat marker.
func hasShareChatScope(scopes []string) bool {
	for _, s := range scopes {
		if s == shareAgentChatScope {
			return true
		}
	}
	return false
}

// rejectShareTokenOutsideSurface returns a 403 error when the request path is
// outside /api/share/agent but the token carries the share:agent-chat marker.
// It is a pure function so it can be unit-tested independently of the auth
// pipeline.
func rejectShareTokenOutsideSurface(path string, scopes []string) error {
	if !hasShareChatScope(scopes) {
		return nil
	}
	if strings.HasPrefix(path, "/api/share/agent") {
		return nil
	}
	return apperror.NewForbidden("share:agent-chat credentials are only valid on share endpoints")
}

// deviceAPIScope is the reserved marker scope minted on scoped per-device
// credentials (mirrors domain/apitoken.deviceAPIScope; pkg/auth cannot import
// the domain package). Its presence classifies a token as device-class.
const deviceAPIScope = "device:api"

// deviceAPIScopes is the authoritative device ceiling: the marker plus the
// read-only agents/data umbrella scopes. It must match domain/apitoken's
// deviceAPIScopes exactly.
var deviceAPIScopes = []string{deviceAPIScope, "agents:read", "data:read"}

// hasDeviceAPIScope reports whether scopes contains the device:api marker.
func hasDeviceAPIScope(scopes []string) bool {
	for _, s := range scopes {
		if s == deviceAPIScope {
			return true
		}
	}
	return false
}

// deviceScopesMatchCeiling reports whether scopes is EXACTLY the device ceiling
// set (same members, same cardinality). It is the validate-time defence in
// depth: even a DB-tampered device token whose scope set was widened must be
// rejected, never trusted.
func deviceScopesMatchCeiling(scopes []string) bool {
	if len(scopes) != len(deviceAPIScopes) {
		return false
	}
	for _, want := range deviceAPIScopes {
		found := false
		for _, got := range scopes {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// deviceSurfaceAllowed reports whether a server request path/method is within
// the device surface: the voice/read paths the gateway relays on a device
// credential's behalf (agent picker, chat/session relay, conversation
// archive/unarchive/rename/delete, memory browsing, and the /api/auth/me
// introspection the gateway uses to recognise the token). It also admits the
// device's own
// capture writes: the chat-scoped run cancellation route (issue #81), which is
// owner-checked in the chat handler, the two remember paths the iOS share
// extension posts to (one project id, exact tails — see
// deviceProjectRememberPath), and the two work-item writes the iOS object card
// makes (issue #454, see deviceWorkItemWritePath). Everything else — token
// mint, members, org/project admin, other writes — is out.
func deviceSurfaceAllowed(method, path string) bool {
	switch method {
	case http.MethodGet:
		if path == "/api/auth/me" {
			return true
		}
		if strings.HasPrefix(path, "/api/projects/") && strings.Contains(path, "/agent-definitions") {
			return true
		}
		if path == "/api/chat/conversations" {
			return true
		}
		if strings.HasPrefix(path, "/api/chat/") {
			return true
		}
		if path == "/api/graph/objects/search" {
			return true
		}
		// The object card the iOS chat opens on a cited object (gateway
		// GET /api/objects/:id/card + /history): one object by id, its version
		// history, its edges (the "Referenced via" line), and the project's
		// compiled types (labels, icons, declared properties). All are reads
		// under data:read; the search above already returns whole objects, so
		// reading one by id widens nothing.
		if deviceGraphObjectReadPath(path) || deviceCompiledTypesPath(path) {
			return true
		}
		// Read-only session-support projections: the gateway's /api/sessions
		// merge needs runtime agents + their runs, board runs/work items (for
		// previews), and the tool-approval audit trail used by /api/session.
		// All are project-scoped reads gated by agents:read / data:read.
		if deviceSessionSupportPath(path) {
			return true
		}
		// The device-facing project config (gateway GET /api/project/config)
		// reads exactly one setting: voice enablement. It stays an exact path
		// match, never a /settings prefix — every other project setting
		// (budget, providers, credentials, editor/merge config) remains
		// off-surface.
		if deviceVoiceSettingPath(path) {
			return true
		}
		return false
	case http.MethodPost:
		if path == "/api/chat/stream" || path == "/api/search/unified" {
			return true
		}
		// Capture writes: the iOS share extension posts a shared link/note as
		// text, or a shared photo/PDF as a multipart file. Both are exact
		// shapes bound to exactly one project id; the token binding comes from
		// RequireProjectTokenScope, so a mismatch between the path project and
		// the credential's project is refused there, not here.
		if deviceProjectRememberPath(path) {
			return true
		}
		// The one device write beyond conversation/question lifecycle: stopping
		// a chat run the credential's user owns. The handler owns the ownership
		// check; this only bounds the route shape.
		if deviceChatRunCancelPath(path) {
			return true
		}
		// Moving a work item the reader is looking at in the iOS object card
		// (issue #454): exactly the status and reassign writes, by path shape.
		// Sibling work-item writes (approve, request-changes, retry, unblock,
		// cancel, comments) stay off-surface, as does every graph-object write.
		if deviceWorkItemWritePath(method, path) {
			return true
		}
		if deviceConversationLifecyclePath(path, "archive") ||
			deviceConversationLifecyclePath(path, "unarchive") {
			return true
		}
		return deviceProjectQuestionActionPath(path, "respond") ||
			deviceProjectQuestionActionPath(path, "cancel")
	case http.MethodPatch:
		// Renaming a conversation (issue #1723): the gateway's
		// PATCH /api/conversations/{id} relays exactly this memory shape. The
		// route is member-scoped (chat:use, which the device credential's
		// agents:read implies) and the repository enforces the owner-or-shared
		// predicate, so a device can only rename a conversation it created
		// (ownerless device conversations are project-shared) or one shared
		// with it.
		return deviceConversationItemPath(path)
	case http.MethodDelete:
		return deviceConversationItemPath(path)
	default:
		return false
	}
}

// deviceGraphObjectReadPath reports whether path is exactly one of the
// read-only single-object shapes the device object card reads:
// `/api/graph/objects/{uuid}`, `/api/graph/objects/{uuid}/history` or
// `/api/graph/objects/{uuid}/edges`. The id must parse as a UUID, so the
// sibling collection routes (`count`, `fts`, `tags`) and the per-object
// `contributions` / `similar` reads stay off the surface.
func deviceGraphObjectReadPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/graph/objects/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	if _, err := uuid.Parse(parts[0]); err != nil || len(parts[0]) != 36 {
		return false
	}
	switch {
	case len(parts) == 1:
		return true
	case len(parts) == 2:
		return parts[1] == "history" || parts[1] == "edges"
	default:
		return false
	}
}

// deviceCompiledTypesPath reports whether path is exactly
// `/api/schemas/projects/{projectId}/compiled-types`: the project's compiled
// object types, which the object card needs for type labels, icons and declared
// property titles. RequireProjectTokenScope binds the path project to the
// credential's project, so another project's schema is refused there.
func deviceCompiledTypesPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/schemas/projects/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] == "compiled-types"
}

// deviceSessionSupportPath reports whether path is one of the read-only
// project projections the gateway uses to assemble session summaries and
// pending approvals. Every shape is exact: one project id, then a fixed tail.
func deviceSessionSupportPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/projects/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || parts[0] == "" {
		return false
	}
	switch {
	case len(parts) == 2 && parts[1] == "agents":
		return true
	case len(parts) == 2 && parts[1] == "agent-approvals":
		return true
	case len(parts) == 2 && parts[1] == "work-items":
		return true
	case len(parts) == 3 && parts[1] == "work-items" && parts[2] == "runs":
		return true
	case len(parts) == 4 && parts[1] == "agents" && parts[2] != "" && parts[3] == "runs":
		return true
	default:
		return false
	}
}

// deviceProjectQuestionActionPath reports whether path is exactly
// `/api/projects/{projectId}/agent-questions/{questionId}/{action}` — the
// device's path to answer or cancel a pending tool approval surfaced in a
// resumed session. Every segment is non-empty and no deeper path matches.
func deviceProjectQuestionActionPath(path, action string) bool {
	rest, ok := strings.CutPrefix(path, "/api/projects/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	return len(parts) == 4 &&
		parts[0] != "" && parts[1] == "agent-questions" &&
		parts[2] != "" && parts[3] == action
}

// deviceWorkItemWritePath reports whether method/path is exactly one of the two
// work-item writes the iOS object card makes (issue #454):
//
//	POST /api/projects/{projectId}/work-items/{canonicalId}/status
//	POST /api/projects/{projectId}/work-items/{canonicalId}/reassign
//
// These are the only server routes the gateway's `POST /api/objects/:id/status`
// and `/assignee` handlers call for an object that has a work-item key. Every
// segment must be non-empty and the tail must be exactly `status` or `reassign`,
// so the sibling writes (approve, request-changes, retry, unblock, cancel,
// comments) and the deeper work-item reads stay off-surface. The project id is
// bound to the credential by RequireProjectTokenScope, and the work-item
// handlers keep their own project/ownership checks; this matcher only bounds
// the route shape.
func deviceWorkItemWritePath(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	rest, ok := strings.CutPrefix(path, "/api/projects/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	return len(parts) == 4 &&
		parts[0] != "" && parts[1] == "work-items" &&
		parts[2] != "" && (parts[3] == "status" || parts[3] == "reassign")
}

// deviceProjectRememberPath reports whether path is exactly
// `/api/projects/{projectId}/remember` or `/api/projects/{projectId}/remember/file`
// — the two capture routes the iOS share extension writes through. Every
// segment must be non-empty and nothing deeper matches, so the whole
// /api/projects/{id} surface (settings, members, integrations) stays off.
func deviceProjectRememberPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/projects/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	if len(parts) == 2 {
		return parts[0] != "" && parts[1] == "remember"
	}
	return len(parts) == 3 &&
		parts[0] != "" && parts[1] == "remember" && parts[2] == "file"
}

// deviceChatRunCancelPath reports whether path is exactly
// `/api/chat/runs/{runId}/cancel`: the literal collection segment `runs`, one
// non-empty run id, then `cancel`, and nothing deeper. The sibling
// `.../agent-runs/{runId}` read and `agents/{agent}/runs/{runId}/cancel` write
// stay off-surface.
func deviceChatRunCancelPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/chat/runs/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] == "cancel"
}

// deviceConversationLifecyclePath reports whether path is exactly
// `/api/chat/{id}/{action}` for the given action (archive or unarchive). The id
// is one non-empty path segment; extra segments or a nested id do not match.
func deviceConversationLifecyclePath(path, action string) bool {
	rest, ok := strings.CutPrefix(path, "/api/chat/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] == action
}

// deviceConversationItemPath reports whether path is exactly
// `/api/chat/{id}`: one non-empty conversation id, nothing deeper. It is the
// shape shared by the two per-conversation verbs the device surface admits —
// DELETE (delete) and PATCH (rename) — and deliberately does not match the
// sub-collection routes (`/api/chat/{id}/messages`, `.../history`).
func deviceConversationItemPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/chat/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	return rest != "" && !strings.Contains(rest, "/")
}

// deviceVoiceSettingPath reports whether path is exactly a project's voice
// enablement setting (`/api/projects/{id}/settings/voice/enabled`).
//
// This is the single project setting a device credential may read: the gateway's
// `/api/project/config` relays it so a device knows whether to offer voice. The
// match is exact on both the category and the key, so no sibling setting (and no
// deeper path under it) becomes device-readable by accident. Literals mirror the
// chat/voice domain constants because pkg/auth cannot import them.
func deviceVoiceSettingPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "/api/projects/")
	if !ok {
		return false
	}
	// modelref:allow — URL path segmentation, not a routed model name.
	parts := strings.Split(rest, "/")
	return len(parts) == 4 &&
		parts[0] != "" &&
		parts[1] == "settings" &&
		parts[2] == "voice" &&
		parts[3] == "enabled"
}

// rejectDeviceTokenOutsideSurface returns a 403 error when a device:api token
// is used outside the device surface. It is a pure function so it can be
// unit-tested independently of the auth pipeline.
func rejectDeviceTokenOutsideSurface(method, path string, scopes []string) error {
	if !hasDeviceAPIScope(scopes) {
		return nil
	}
	if deviceSurfaceAllowed(method, path) {
		return nil
	}
	return apperror.NewForbidden("device:api credentials are only valid on the device surface")
}

// webhookTriggerScope is the reserved marker scope minted on scoped webhook
// trigger credentials (mirrors domain/apitoken.webhookTriggerScope; pkg/auth
// cannot import the domain package). Its presence classifies a token as
// webhook-trigger-class.
const webhookTriggerScope = "webhook:trigger"

// webhookTriggerScopes is the authoritative webhook ceiling: the marker plus
// agents:read/agents:write (the trigger route's own agents:write gate) and the
// data:read read family the review agent's in-process loopback needs. It must
// match domain/apitoken's webhookTriggerScopes exactly.
var webhookTriggerScopes = []string{webhookTriggerScope, "agents:read", "agents:write", "data:read"}

// hasWebhookTriggerScope reports whether scopes contains the webhook:trigger marker.
func hasWebhookTriggerScope(scopes []string) bool {
	for _, s := range scopes {
		if s == webhookTriggerScope {
			return true
		}
	}
	return false
}

// webhookScopesMatchCeiling reports whether scopes is EXACTLY the webhook
// ceiling set (same members, same cardinality). It is the validate-time defence
// in depth: even a DB-tampered webhook credential whose scope set was widened
// must be rejected, never trusted.
func webhookScopesMatchCeiling(scopes []string) bool {
	if len(scopes) != len(webhookTriggerScopes) {
		return false
	}
	for _, want := range webhookTriggerScopes {
		found := false
		for _, got := range scopes {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// webhookTriggerRoute reports whether (method, path) is the agent-trigger route
// the webhook credential exists to call: POST /api/projects/:projectId/agents/:id/trigger.
func webhookTriggerRoute(method, path string) bool {
	return method == http.MethodPost &&
		strings.HasPrefix(path, "/api/projects/") &&
		strings.Contains(path, "/agents/") &&
		strings.HasSuffix(path, "/trigger")
}

// webhookQueryRoute reports whether (method, path) is the stateless query
// loopback the review agent's search-knowledge tool uses during a run
// (POST /api/projects/:projectId/query). It is read-only (chat:use) and part of
// the webhook surface so the forwarded credential can drive the agent's own
// in-process loopback.
func webhookQueryRoute(method, path string) bool {
	return method == http.MethodPost &&
		strings.HasPrefix(path, "/api/projects/") &&
		strings.HasSuffix(path, "/query")
}

// webhookSurfaceAllowed reports whether a server request path/method is within
// the webhook trigger surface: the trigger route plus the query loopback. Every
// other surface — token mint, members, org/project admin, chat, graph writes,
// skills — is out.
func webhookSurfaceAllowed(method, path string) bool {
	return webhookTriggerRoute(method, path) || webhookQueryRoute(method, path)
}

// rejectWebhookTokenOutsideSurface returns a 403 error when a webhook:trigger
// token is used outside the webhook trigger surface. It is a pure function so
// it can be unit-tested independently of the auth pipeline.
func rejectWebhookTokenOutsideSurface(method, path string, scopes []string) error {
	if !hasWebhookTriggerScope(scopes) {
		return nil
	}
	if webhookSurfaceAllowed(method, path) {
		return nil
	}
	return apperror.NewForbidden("webhook:trigger credentials are only valid on the webhook trigger surface")
}

// RequireAuth returns middleware that requires authentication
func (m *Middleware) RequireAuth() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			user, err := m.authenticate(c)
			if err != nil {
				m.log.Warn("authentication failed", logger.Error(err))
				return m.authError(c, err)
			}

			// Extract project context from headers
			user.ProjectID = c.Request().Header.Get("X-Project-ID")

			// If authenticated via API token, normalize the project ID so all handlers
			// can use user.ProjectID consistently without checking APITokenProjectID.
			if user.ProjectID == "" && user.APITokenProjectID != "" {
				user.ProjectID = user.APITokenProjectID
			}

			// Resolve the request organization from a validated source only
			// (issue #811, the #764 class). The raw X-Org-ID header is untrusted
			// input: it must never override the owning organization of the
			// declared project, and it is never a trusted org source on its own
			// (issue #812 Q10, issue #1162). Org context is route/project-derived
			// only — a bare client header (including a "membership-checked"
			// variant) is rejected as a trust source, so a spoofed header can
			// never grant an org-tier entitlement or pass an org-scoped decision.
			headerOrgID := c.Request().Header.Get("X-Org-ID")

			projectIDForOrg := user.ProjectID
			if projectIDForOrg == "" {
				projectIDForOrg = user.APITokenProjectID
			}
			// Last resort: use the :projectId URL path param (e.g.
			// /api/projects/:projectId/remember). This covers standalone mode
			// where neither header nor token carries a project ID. It is gated to
			// standalone because the path param is caller-supplied and must never
			// be treated as authorization truth — the org derived here is only a
			// scope hint; route-level authorization resolves the caller's org from
			// membership (issue #850).
			if projectIDForOrg == "" && m.cfg.Standalone.IsEnabled() {
				projectIDForOrg = c.Param("projectId")
			}

			var projectOrgID string
			if projectIDForOrg != "" && m.db != nil {
				_ = m.db.NewSelect().
					TableExpr("kb.projects").
					Column("organization_id").
					Where("id = ?", projectIDForOrg).
					Scan(c.Request().Context(), &projectOrgID)
			}

			if projectOrgID != "" {
				// Authoritative: the owning organization of the declared project.
				user.OrgID = projectOrgID
				// A header that conflicts with the project's owning org is a
				// forged/mismatched grant input. Reject it (403) so it can never
				// widen access — the same convention as RequireProjectTokenScope's
				// token-bound project mismatch.
				if headerOrgID != "" && headerOrgID != projectOrgID {
					return m.authError(c, apperror.NewForbidden("x-org-id header does not match the project's organization"))
				}
			} else {
				// No trusted project-derived org context. The raw X-Org-ID header
				// is NOT a trust source (issue #812 Q10, issue #1162), so the org
				// is left empty (fail closed) regardless of whether a database is
				// available; org-scoped routes derive the org from the :orgId path
				// parameter and verify membership server-side.
				user.OrgID = ""
			}

			// Record member activity for the member-activity indicators. Only
			// attribute a project when the middleware resolved it to an owning
			// organization, so a forged X-Project-ID cannot bump another
			// project's counters. Best-effort and throttled; never blocks.
			activityProjectID := ""
			if projectOrgID != "" {
				activityProjectID = projectIDForOrg
			}
			m.activity.touch(user.ID, user.OrgID, activityProjectID)

			// Store user in Echo context (for handler-layer access via GetUser(c))
			c.Set(string(UserContextKey), user)

			// Fail closed: a share:agent-chat token is only valid under
			// /api/share/agent. Reject it anywhere else (defense in depth — the
			// key also carries no other scopes) so a leaked share key cannot reach
			// project/member endpoints. Owner-management routes use normal user
			// tokens and are unaffected.
			if err := rejectShareTokenOutsideSurface(c.Request().URL.Path, user.Scopes); err != nil {
				return m.authError(c, err)
			}

			// Fail closed: a device:api token is only valid on the device
			// surface. Reject it anywhere else (defense in depth — the token's
			// exact-set ceiling already bounds its scopes, but the surface guard
			// keeps a device credential off token-mint, member, org and write
			// endpoints even when a route has no scope gate).
			if err := rejectDeviceTokenOutsideSurface(c.Request().Method, c.Request().URL.Path, user.Scopes); err != nil {
				return m.authError(c, err)
			}

			// Fail closed: a webhook:trigger token is only valid on the webhook
			// trigger surface (the trigger route plus its query loopback). Reject
			// it anywhere else (defense in depth — the token's exact-set ceiling
			// bounds its scopes, but the surface guard keeps a leaked webhook
			// credential off token-mint, member, org, chat and write endpoints
			// even when a route has no scope gate).
			if err := rejectWebhookTokenOutsideSurface(c.Request().Method, c.Request().URL.Path, user.Scopes); err != nil {
				return m.authError(c, err)
			}

			// Inject auth data into the request's context.Context so
			// downstream service layers can access user, project ID,
			// and org ID without an Echo dependency.
			enrichedCtx := InjectAuthContext(c.Request().Context(), user)

			// Also store the raw bearer/API token so internal loopback
			// HTTP calls (e.g. MCP search-knowledge → /query) can forward
			// the original credential.
			if rawToken := m.extractToken(c.Request()); rawToken != "" {
				enrichedCtx = ContextWithRawToken(enrichedCtx, rawToken)
			}

			c.SetRequest(c.Request().WithContext(enrichedCtx))

			return next(c)
		}
	}
}

// RequireProjectID returns middleware that requires X-Project-ID header
func (m *Middleware) RequireProjectID() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			user := GetUser(c)
			if user == nil {
				return apperror.ErrUnauthorized
			}

			if user.ProjectID == "" {
				return apperror.NewHTTPError(http.StatusBadRequest, map[string]any{
					"error": map[string]any{
						"code":    "bad_request",
						"message": "x-project-id header required",
					},
				})
			}

			return next(c)
		}
	}
}

// RequireProjectTokenScope returns middleware that enforces API token project
// binding. For emt_* API tokens it validates that the addressed project matches
// the token's bound project (rejecting a mismatch with 403). The addressed
// project is the :projectId URL param when present; header-scoped groups that
// carry no such param (e.g. /api/chat) fall back to user.ProjectID, which
// RequireAuth normalises from the X-Project-ID header.
//
// For non-API-token auth (OAuth/human sessions) this is a NO-OP pass-through:
// it is a token-binding check, NOT a membership check, and does not by itself
// authorize access to a project. Route groups that must authorize a human
// caller against a project must also apply RequireProjectMember (or assert
// real project/org membership in the handler — e.g.
// provider.assertCallerOwnsProject, skills.requireProjectMember). The name
// states the token-scope guard only, never a membership guarantee (issue #861).
func (m *Middleware) RequireProjectTokenScope() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			user := GetUser(c)
			if user == nil {
				return apperror.ErrUnauthorized
			}

			// Only enforce for API token auth (emt_* tokens)
			if user.APITokenProjectID == "" {
				return next(c)
			}

			// The addressed project is the :projectId path param when present.
			// Header-scoped groups (e.g. /api/chat) carry the project in
			// X-Project-ID; RequireAuth normalises it onto user.ProjectID, so fall
			// back to that only when the path param is empty.
			projectID := c.Param("projectId")
			if projectID == "" {
				projectID = user.ProjectID
			}
			if projectID == "" {
				return next(c)
			}

			if err := CheckProjectTokenScope(user, projectID); err != nil {
				return err
			}

			return next(c)
		}
	}
}

// CheckProjectTokenScope enforces the API-token project-binding rule that
// RequireProjectTokenScope applies: a project-bound emt_* token may only act on
// the project it was minted for. It is exported because two callers need the
// same rule and must refuse identically — the route middleware above, and a
// handler whose addressed project is carried in the request body rather than a
// :projectId path param (skills import, whose scope_id is JSON).
//
// For a non-API-token user (APITokenProjectID == "") it is a NO-OP pass-through
// (nil), because it is a token-binding check and never a membership check. It
// also passes when no project is addressed. A mismatch returns the exact 403
// payload the middleware returns; both callers share this function so the code,
// message and details cannot drift.
func CheckProjectTokenScope(user *AuthUser, projectID string) error {
	if user == nil {
		return apperror.ErrUnauthorized
	}
	if user.APITokenProjectID == "" || projectID == "" {
		return nil
	}
	if projectID != user.APITokenProjectID {
		return apperror.NewHTTPError(http.StatusForbidden, map[string]any{
			"error": map[string]any{
				"code":    "forbidden",
				"message": "API token is scoped to a different project",
				"details": map[string]any{
					"token_project_id":     user.APITokenProjectID,
					"requested_project_id": projectID,
				},
			},
		})
	}
	return nil
}

// RequireProjectMember returns middleware that enforces real project membership
// for every project-addressed caller except two bounded classes:
//
//   - Project-bound emt_* tokens (APITokenProjectID != ""): already bound to
//     their project by RequireProjectTokenScope, so they pass through. Their
//     owner need not be a member (an admin token may mint/act for a project the
//     owner does not belong to) — unchanged.
//   - Ownerless tokens (APITokenID != "" with user_id = NULL, e.g. server-minted
//     ephemeral sandbox credentials): no owning user exists to resolve
//     membership for, and they are unreachable through any user-facing mint
//     path, so they pass through — unchanged.
//
// Every other caller — OAuth/human sessions AND project-unbound account tokens
// (APITokenProjectID == "") that carry an owning user — must belong to the
// organization that owns the addressed project (issue #877). The owning
// organization is resolved server-side (kb.projects) and membership is checked
// against kb.organization_memberships, so a caller-supplied :projectId or
// X-Project-ID can never self-satisfy the check (the #849/#850 class). Fail
// closed:
//
//   - no authenticated user → 401
//   - addressed project does not exist → 404 (no existence oracle for a project
//     ID the caller cannot see)
//   - caller not a member of the project's owning org → 403
//
// The addressed project is the :projectId URL param when present; header-scoped
// groups that carry no such param (e.g. /api/chat) fall back to user.ProjectID
// (normalised from the X-Project-ID header by RequireAuth).
func (m *Middleware) RequireProjectMember() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			user := GetUser(c)
			if user == nil {
				return apperror.ErrUnauthorized
			}

			projectID := c.Param("projectId")
			if projectID == "" {
				// Header-scoped groups (e.g. /api/chat) carry the project in
				// X-Project-ID; RequireAuth normalises it onto user.ProjectID.
				projectID = user.ProjectID
			}

			if err := m.authorizeProjectMember(c, projectID); err != nil {
				return err
			}
			return next(c)
		}
	}
}

// authorizeProjectMember enforces membership for an explicitly-addressed
// projectID. Project-bound emt_* tokens and ownerless tokens pass through; every
// other caller must belong to the addressed project's owning organization. This
// is the shared core of RequireProjectMember (path-param/header sourced project)
// and AuthorizeProject (handler-level query/body sourced project).
func (m *Middleware) authorizeProjectMember(c *echo.Context, projectID string) error {
	user := GetUser(c)
	if user == nil {
		return apperror.ErrUnauthorized
	}

	// Project-bound emt_* tokens are already bound to their project by
	// RequireProjectTokenScope (or by AuthorizeProject's token-binding check);
	// their owner need not be a member.
	if user.APITokenProjectID != "" {
		return nil
	}

	// Ownerless tokens (user_id = NULL) are server-minted ephemeral credentials
	// with no owning user to resolve membership for; they are unreachable
	// through user-facing mint paths.
	if user.APITokenID != "" && user.ID == "" {
		return nil
	}

	// Session and account-token callers require a real user identity.
	if user.ID == "" {
		return apperror.ErrUnauthorized
	}

	if projectID == "" {
		return nil
	}

	orgID, err := m.lookupProjectOrg(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	if orgID == "" {
		return apperror.NewNotFound("project", projectID)
	}

	isMember, err := m.lookupOrgMember(c.Request().Context(), orgID, user.ID)
	if err != nil {
		return err
	}
	if !isMember {
		return apperror.NewForbidden("access to project denied")
	}
	return nil
}

// AuthorizeProject is the handler-level counterpart to the
// RequireProjectTokenScope → RequireProjectMember pair, for a project ID
// supplied via a source the pair does not inspect (a query parameter or body
// field — not the :projectId path param or the X-Project-ID header). The shared
// pair cannot see such a source, so a handler that reads project identity from
// one must call this before acting on it (issue #913's events group).
//
// The authoritative project is the token-bound project (APITokenProjectID) when
// present, else the X-Project-ID header (user.ProjectID). A supplied projectID
// that disagrees with the authoritative source fails closed (403). Session and
// account-token callers must then belong to the addressed project's owning org
// (403), with an unknown project reported as 404 (no existence oracle).
func (m *Middleware) AuthorizeProject(c *echo.Context, projectID string) error {
	user := GetUser(c)
	if user == nil {
		return apperror.ErrUnauthorized
	}

	// Token binding: a project-bound emt_* token may only address its own project.
	if user.APITokenProjectID != "" {
		if projectID != user.APITokenProjectID {
			return apperror.NewForbidden("API token is scoped to a different project")
		}
		return nil
	}

	// Session callers: the declared project (X-Project-ID) is authoritative; a
	// supplied project id that disagrees with it fails closed.
	if user.ProjectID != "" && user.ProjectID != projectID {
		return apperror.NewForbidden("project id does not match the authenticated project context")
	}

	return m.authorizeProjectMember(c, projectID)
}

// ScopeImplies is the single canonical umbrella-scope implication relation: it
// maps each umbrella scope (e.g. "data:read") to the fine-grained scopes it
// covers. When an actor holds an umbrella scope, they effectively hold every
// scope it implies. This is the ONLY place the relation is defined — package
// consumers (e.g. domain/mcp) must derive their view from it via ExpandScopes
// instead of maintaining a parallel implication table.
var ScopeImplies = map[string][]string{
	"data:read": {
		"documents:read",
		"chunks:read",
		"search:read",
		"graph:read",
		"graph:search:read",
		"extraction:read",
		"schema:read",
		"tasks:read",
		"user-activity:read",
		"notifications:read",
		// MCP fine-grained
		"search",
		"journal:read",
	},
	"data:write": {
		"documents:write",
		"documents:delete",
		"chunks:write",
		"graph:write",
		"ingest:write",
		"extraction:write",
		"tasks:write",
		"user-activity:write",
		"notifications:write",
		"schema:write",
		// MCP fine-grained
		"journal:write",
	},
	"schema:write": {
		// schema:write also grants migration access
		"schema:migrate",
	},
	"agents:read": {
		"chat:use",
		// MCP fine-grained
		"skills:read",
	},
	"agents:write": {
		"chat:admin",
		// MCP fine-grained
		"skills:write",
	},
	"projects:write": {
		"projects:read",
	},
	// MCP fine-grained umbrella scopes
	"graph:write": {
		"graph:read",
	},
	"branches:write": {
		"branches:read",
	},
	"journal:write": {
		"journal:read",
	},
	"skills:write": {
		"skills:read",
	},
	"documents:write": {
		"documents:read",
	},
	// project:admin is a project-scoped admin umbrella. It is deliberately a
	// FLAT, explicit list: expandScopes is one-level only, so every project
	// scope it covers must be listed here directly. It must NOT imply platform
	// or org scopes (admin/admin:all/admin:read/admin:write, mcp:admin,
	// org:* / project:invite:create / discovery:*), so a project admin can never
	// mint a token that reaches cross-tenant or org-administered surfaces.
	"project:admin": {
		"data:read", "data:write",
		"documents:read", "documents:write", "documents:delete",
		"chunks:read", "chunks:write",
		"search", "search:read",
		"graph:read", "graph:write", "graph:search:read",
		"extraction:read", "extraction:write",
		"ingest:write",
		"schema:read", "schema:write", "schema:migrate",
		"tasks:read", "tasks:write",
		"user-activity:read", "user-activity:write",
		"notifications:read", "notifications:write",
		"journal:read", "journal:write",
		"agents:read", "agents:write",
		"chat:use", "chat:admin",
		"skills:read", "skills:write",
		"projects:read", "projects:write",
		"branches:read", "branches:write",
	},
	"admin:all": {
		"admin", "admin:read", "admin:write",
		"agents:read", "agents:write",
		"branches:read", "branches:write",
		"chat:admin", "chat:use",
		"chunks:read", "chunks:write",
		"data:read", "data:write",
		"discovery:read", "discovery:write",
		"documents:delete", "documents:read", "documents:write", "email:read", "email:write", "sources:write",
		"extraction:read", "extraction:write",
		"graph:read", "graph:search:debug", "graph:search:read", "graph:write",
		"ingest:write",
		"journal:read", "journal:write",
		"mcp:admin",
		"notifications:read", "notifications:write",
		"org:invite:create", "org:project:create", "org:project:delete", "org:read",
		"project:invite:create", "project:read",
		"projects:read", "projects:write",
		"schema:migrate", "schema:read", "schema:write",
		"search", "search:debug", "search:read",
		"skills:read", "skills:write",
		"tasks:read", "tasks:write",
		"user-activity:read", "user-activity:write",
	},
}

// expandScopes returns the full set of scopes a user effectively has,
// including all scopes implied by umbrella scopes like "data:read".
func expandScopes(scopes []string) map[string]bool {
	result := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		result[s] = true
		for _, implied := range ScopeImplies[s] {
			result[implied] = true
		}
	}
	return result
}

// ExpandScopes returns the full set of scopes an actor effectively has,
// including every scope implied by an umbrella scope (see ScopeImplies).
// ExpandScopes is the single source of truth for umbrella-scope expansion;
// package consumers (e.g. domain/mcp) MUST derive their view from it instead
// of maintaining a parallel implication table.
func ExpandScopes(scopes []string) map[string]bool {
	return expandScopes(scopes)
}

// RequireAPITokenScopes returns middleware that requires specific scopes ONLY when the
// request is authenticated via an emt_* API token. For Zitadel/OAuth sessions the check
// is skipped, preserving backward compatibility.
// Use this on routes that should be accessible to account-level API tokens but only when
// the token explicitly carries the right scope (e.g. projects:read on GET /api/projects).
func (m *Middleware) RequireAPITokenScopes(scopes ...string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			user := GetUser(c)
			if user == nil {
				return apperror.ErrUnauthorized
			}

			// Only enforce for API token auth (emt_* tokens identified by APITokenID)
			if user.APITokenID == "" {
				return next(c)
			}

			// Build the effective scope set, expanding umbrella scopes.
			userScopes := expandScopes(user.Scopes)

			missing := []string{}
			for _, required := range scopes {
				if !userScopes[required] {
					missing = append(missing, required)
				}
			}

			if len(missing) > 0 {
				// Bounded device carve-out (issue #454): a device credential may
				// move a work item it is looking at in the iOS object card —
				// exactly the status and reassign write shapes, nothing else.
				//
				// This is deliberately a path shape and NOT a scope. The device
				// ceiling is an exact-set match (deviceScopesMatchCeiling), so
				// adding agents:write (or any scope) to it would invalidate
				// every device credential already paired to an installed app —
				// silently, fleet-wide, and only recoverable by re-pairing. The
				// token still does not carry agents:write: the route shape is
				// the grant, and RequireProjectTokenScope plus the handlers' own
				// project/ownership checks stay authoritative.
				//
				// The carve-out names the gate it exists for (the work-item
				// write group's agents:write), so it can never satisfy some
				// other scope requirement that happens to share a path.
				if hasDeviceAPIScope(user.Scopes) &&
					len(scopes) == 1 && scopes[0] == "agents:write" &&
					deviceWorkItemWritePath(c.Request().Method, c.Request().URL.Path) {
					return next(c)
				}
				return apperror.NewHTTPError(http.StatusForbidden, map[string]any{
					"error": map[string]any{
						"code":    "forbidden",
						"message": "Insufficient permissions",
						"details": map[string]any{
							"missing": missing,
						},
					},
				})
			}

			return next(c)
		}
	}
}

// RequireScopes returns middleware that requires specific scopes
func (m *Middleware) RequireScopes(scopes ...string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			user := GetUser(c)
			if user == nil {
				return apperror.ErrUnauthorized
			}

			// Build the effective scope set, expanding umbrella scopes.
			userScopes := expandScopes(user.Scopes)

			missing := []string{}
			for _, required := range scopes {
				if !userScopes[required] {
					missing = append(missing, required)
				}
			}

			if len(missing) > 0 {
				return apperror.NewHTTPError(http.StatusForbidden, map[string]any{
					"error": map[string]any{
						"code":    "forbidden",
						"message": "Insufficient permissions",
						"details": map[string]any{
							"missing": missing,
						},
					},
				})
			}

			return next(c)
		}
	}
}

// authenticate extracts and validates the token from the request
func (m *Middleware) authenticate(c *echo.Context) (*AuthUser, error) {
	if m.cfg.Standalone.IsEnabled() {
		if user := m.checkStandaloneAPIKey(c.Request()); user != nil {
			return user, nil
		}
		// Also accept the standalone API key presented as a Bearer token
		// (e.g. from the CLI which uses Authorization: Bearer for emt_* tokens).
		if token := m.extractToken(c.Request()); token != "" &&
			(token == m.cfg.Standalone.APIKey || (m.cfg.Standalone.APIKey2 != "" && token == m.cfg.Standalone.APIKey2)) {
			if user := m.checkStandaloneAPIKey(m.requestWithXAPIKey(c.Request(), token)); user != nil {
				return user, nil
			}
		}
	}

	token := m.extractToken(c.Request())
	if token == "" {
		return nil, apperror.ErrMissingToken
	}

	// The declared project (X-Project-ID) is used to derive role-based scopes
	// for OIDC sessions. It may be empty for account-level requests.
	return m.validateToken(c.Request().Context(), token, c.Request().Header.Get("X-Project-ID"))
}

// requestWithXAPIKey returns a shallow copy of r with X-API-Key set to key.
func (m *Middleware) requestWithXAPIKey(r *http.Request, key string) *http.Request {
	r2 := r.Clone(r.Context())
	r2.Header.Set("X-API-Key", key)
	return r2
}

// extractToken extracts the bearer token from request
func (m *Middleware) extractToken(r *http.Request) string {
	// Check Authorization header first
	auth := r.Header.Get("Authorization")
	if auth != "" {
		if strings.HasPrefix(auth, "Bearer ") {
			return strings.TrimPrefix(auth, "Bearer ")
		}
	}

	// Check X-API-Key header (accepted for emt_* API tokens; used by MCP clients like mcp-remote)
	if apiKey := r.Header.Get("X-API-Key"); apiKey != "" {
		return apiKey
	}

	// Fall back to query parameter (for SSE endpoints)
	if token := r.URL.Query().Get("token"); token != "" {
		return token
	}

	return ""
}

// errTokenInactive is returned by introspectToken when Zitadel authoritatively
// reports the token inactive. That is a genuine invalid token (401), not an
// infrastructure failure.
var errTokenInactive = errors.New("token is inactive")

// errIntrospectionDisabled means introspection is simply not configured; the
// caller should fall through to the userinfo path rather than treat it as an
// infrastructure failure.
var errIntrospectionDisabled = errors.New("introspection disabled")

// validateToken validates the token and returns the authenticated user.
// projectID is the request's declared project (X-Project-ID) and is used to
// derive role-based scopes for OIDC sessions; it may be empty.
//
// Error semantics (issue #1481): a validation path that fails because of an
// infrastructure problem (DB unavailable, introspection/userinfo transport
// error, Zitadel 5xx, open circuit breaker) must NOT be reported as
// `401 invalid_token` — that tells the client to discard a perfectly valid
// credential during a transient blip. Such failures accumulate into
// `infraErr` and, when no path authoritatively rejected the token, produce a
// retryable 503. A 401 is only returned when Zitadel explicitly reported the
// token inactive or the userinfo endpoint returned 401.
func (m *Middleware) validateToken(ctx context.Context, token, projectID string) (*AuthUser, error) {
	// 1. Check for API token (emt_ prefix)
	if strings.HasPrefix(token, "emt_") {
		return m.validateAPIToken(ctx, token)
	}

	// 2. Check for static test tokens (development only). The gate is an explicit
	// environment allowlist, not a standalone-ness check: test tokens are accepted
	// in local/dev (including the standalone e2e stack, which runs
	// STANDALONE_MODE=true with ENVIRONMENT=local) but rejected in production and
	// in every preview environment — standalone (STANDALONE_MODE) or Zitadel-auth
	// (PREVIEW_AUTH_MODE=zitadel) both set ENVIRONMENT=preview — because a public
	// preview would otherwise accept the published e2e-* constants and the e2e-
	// prefix and grant full scopes to anyone (issue #1833). DEBUG is an explicit
	// opt-in escape hatch.
	if m.cfg.Debug || (m.cfg.Environment != "production" && m.cfg.Environment != "preview") {
		if user := m.checkTestToken(ctx, token); user != nil {
			return user, nil
		}
	}

	// 2b. Standalone mode has no external OIDC provider: authentication is the
	// static API key (already checked in authenticate) plus emt_* API tokens.
	// Any other token is simply not valid for this deployment. Do NOT attempt
	// external introspection/userinfo — with no Zitadel configured that path
	// fails with a transport error, which the infra classification below would
	// report as a retryable 503 even though the token is permanently invalid
	// here. Fail closed with 401 instead; this is the documented "invalid token
	// returns 401" contract (issue #1481).
	if m.cfg.Standalone.IsEnabled() {
		return nil, apperror.ErrInvalidToken
	}

	// infraErr records the most recent non-authoritative (retryable) failure.
	// definitivelyBad is set only when a validation path authoritatively
	// reported the token itself as invalid/inactive.
	var (
		infraErr        error
		definitivelyBad bool
	)

	// 3. Check introspection cache
	cached, cacheErr := m.getCachedIntrospection(ctx, token)
	if cacheErr == nil && cached != nil {
		return m.finalizeOIDCUser(ctx, cached, projectID)
	}
	if cacheErr != nil && !errors.Is(cacheErr, sql.ErrNoRows) {
		// A cache miss (ErrNoRows) is normal; any other error is the DB being
		// unavailable — infrastructure, not a token verdict.
		infraErr = fmt.Errorf("introspection cache lookup: %w", cacheErr)
	}

	// 4. Zitadel introspection (if not disabled)
	if !m.cfg.Zitadel.DisableIntrospection {
		introspection, err := m.introspectToken(ctx, token)
		switch {
		case err == nil && introspection != nil:
			// Cache raw claims only; derived scopes are re-resolved per request.
			_ = m.cacheIntrospection(ctx, token, introspection)
			return m.finalizeOIDCUser(ctx, introspection, projectID)
		case errors.Is(err, errTokenInactive):
			// Authoritative: Zitadel says the token is not active. Return
			// immediately — do NOT fall through to userinfo, or a token Zitadel
			// has declared inactive could be laundered into a successful
			// authentication by a later path (fail closed on any authoritative
			// rejection).
			m.log.Debug("token rejected by introspection: inactive")
			return nil, apperror.ErrInvalidToken
		case errors.Is(err, errIntrospectionDisabled):
			// Not configured — benign, fall through to userinfo.
		default:
			// Transport/5xx/circuit-open: retryable infrastructure failure.
			infraErr = err
			m.log.Debug("introspection failed, trying userinfo", logger.Error(err))
		}
	}

	// 5. Userinfo endpoint as fallback (simpler, doesn't require introspection permissions).
	// The userinfo response carries no scopes; they are resolved by finalizeOIDCUser.
	userInfo, err := m.zitadelSvc.GetUserInfo(ctx, token)
	if err == nil && userInfo != nil && userInfo.Sub != "" {
		claims := &TokenClaims{
			Sub:        userInfo.Sub,
			Email:      userInfo.Email,
			ExpiresAt:  time.Now().Add(1 * time.Hour), // Default expiry
			GivenName:  userInfo.GivenName,
			FamilyName: userInfo.FamilyName,
			Name:       userInfo.Name,
			AuthSource: authSourceUserinfo,
		}
		// Cache raw identity claims only — never derived scopes.
		_ = m.cacheIntrospection(ctx, token, claims)
		return m.finalizeOIDCUser(ctx, claims, projectID)
	}
	if err != nil {
		if errors.Is(err, errUserInfoInvalidToken) {
			// Authoritative: userinfo returned 401.
			definitivelyBad = true
			m.log.Debug("token rejected by userinfo: invalid or expired")
		} else {
			infraErr = err
		}
	}

	// Final fallback: every configured validation path has been exhausted. If a
	// path authoritatively rejected the token, or no path failed for
	// infrastructure reasons, deny fail-closed with 401. Otherwise the token
	// could not be verified because of an outage — return 503 so the client
	// retries instead of discarding a valid credential.
	if definitivelyBad || infraErr == nil {
		m.log.Warn("token rejected: no configured validation path accepted it")
		return nil, apperror.ErrInvalidToken
	}

	m.log.Error("token validation unavailable due to infrastructure failure", logger.Error(infraErr))
	return nil, apperror.NewServiceUnavailable("Token validation temporarily unavailable", infraErr)
}

// finalizeOIDCUser ensures the user profile exists, then resolves the effective
// Memory scopes for the session. Resolution happens here (not in the cache) so
// that cached raw claims are re-derived on every request and role changes take
// effect immediately.
func (m *Middleware) finalizeOIDCUser(ctx context.Context, claims *TokenClaims, projectID string) (*AuthUser, error) {
	user, err := m.ensureUserProfile(ctx, claims)
	if err != nil {
		return nil, err
	}

	// Every OIDC path (introspection, cache, and the userinfo fallback) uses the
	// same standard fail-closed resolution: app-derived entitlements → app-owned
	// default → empty. The userinfo fallback carries no role claims, so it only
	// ever reaches the project-membership/default tiers.
	roles := m.trustedSuperadminRoles(claims.Issuer, claims.Roles)
	user.Scopes = m.resolveOIDCScopes(ctx, user.ID, projectID, claims.Scopes, roles)
	return user, nil
}

// oidcAuthSource records which validation path produced a set of claims, so the
// raw claims can be cached and rehydrated without re-resolving scopes.
type oidcAuthSource string

const (
	authSourceIntrospection oidcAuthSource = "introspection"
	authSourceUserinfo      oidcAuthSource = "userinfo"
)

// TokenClaims represents parsed token claims
type TokenClaims struct {
	Sub        string    // Subject (user ID)
	Email      string    // Email address
	Scopes     []string  // Token scopes
	ExpiresAt  time.Time // Token expiration
	GivenName  string    // First name from OIDC claims
	FamilyName string    // Last name from OIDC claims
	Name       string    // Display name from OIDC claims

	// Issuer is the token's `iss` claim, used to gate the standing Zitadel role
	// mapping on an exact issuer match (issue #812 Q6).
	Issuer string

	// Roles are the Zitadel project roles carried on the token. Used only for the
	// standing role-derived superadmin grant; never a fine-grained scope source.
	Roles []ZitadelProjectRole

	// AuthSource identifies the validation path that produced these claims.
	AuthSource oidcAuthSource
}

// validateAPIToken validates an API token (emt_* prefix)
func (m *Middleware) validateAPIToken(ctx context.Context, token string) (*AuthUser, error) {
	// Hash the token for lookup (SHA256 = 64 hex chars fits varchar(64))
	hash := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(hash[:])

	// Query the api_tokens table
	var result struct {
		ID        string   `bun:"id"`
		UserID    *string  `bun:"user_id"`    // nullable: nil for ephemeral sandbox tokens
		ProjectID *string  `bun:"project_id"` // nullable: nil for account-level tokens
		Scopes    []string `bun:"scopes,array"`
	}

	err := m.db.NewSelect().
		TableExpr("core.api_tokens").
		Column("id", "user_id", "project_id", "scopes").
		Where("token_hash = ?", tokenHash).
		Where("revoked_at IS NULL").
		Where("(expires_at IS NULL OR expires_at > NOW())").
		Scan(ctx, &result)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			m.log.Warn("API token not found or expired", slog.String("token_prefix", token[:min(8, len(token))]))
			return nil, apperror.ErrInvalidToken
		}
		// DB unavailable / pool closed: a retryable infrastructure failure, not
		// a bad token. Returning 401 here is the #1481 stale-401 seen for valid
		// project tokens during a restart.
		m.log.Error("API token DB lookup failed", logger.Error(err))
		return nil, apperror.NewServiceUnavailable("Token validation temporarily unavailable", err)
	}

	// Validate-time ceiling for device credentials: a device:api token whose
	// scope set is not EXACTLY the device ceiling is rejected fail-closed, even
	// if the row was tampered in the DB. A device credential can never carry a
	// write/admin/project-admin scope.
	if hasDeviceAPIScope(result.Scopes) && !deviceScopesMatchCeiling(result.Scopes) {
		m.log.Warn("device credential carries an out-of-ceiling scope set; rejecting",
			slog.String("token_id", result.ID))
		return nil, apperror.NewForbidden("device:api token scope set exceeds the device ceiling")
	}

	// Validate-time ceiling for webhook trigger credentials: a webhook:trigger
	// token whose scope set is not EXACTLY the webhook ceiling is rejected
	// fail-closed, even if the row was tampered in the DB. A webhook credential
	// can never carry a scope beyond its hardcoded ceiling.
	if hasWebhookTriggerScope(result.Scopes) && !webhookScopesMatchCeiling(result.Scopes) {
		m.log.Warn("webhook trigger credential carries an out-of-ceiling scope set; rejecting",
			slog.String("token_id", result.ID))
		return nil, apperror.NewForbidden("webhook:trigger token scope set exceeds the webhook ceiling")
	}

	// Resolve project ID: account-level tokens have a nil project_id
	projectID := ""
	if result.ProjectID != nil {
		projectID = *result.ProjectID
	}

	// Best-effort, non-blocking last_used_at touch for every successfully
	// validated emt_* token (device credentials, project/account tokens,
	// agent-share keys, sandbox tokens). Coalesced by a per-token throttle (see
	// tokenUsageTracker); never fails the request and never adds a synchronous
	// write to the hot auth path. Generalized from the #857 device-only touch.
	m.tokenUsage.touch(result.ID)

	// Ephemeral sandbox tokens have user_id = NULL (no real user owner).
	// For these tokens we construct an AuthUser directly without a profile lookup.
	if result.UserID == nil {
		return &AuthUser{
			ID:                "",
			Sub:               "",
			Scopes:            result.Scopes,
			APITokenProjectID: projectID,
			APITokenID:        result.ID,
		}, nil
	}

	// Get user profile
	user, err := m.userSvc.GetByID(ctx, *result.UserID)
	if err != nil {
		return nil, classifyProfileLookupError(err)
	}

	return &AuthUser{
		ID:                user.ID,
		Sub:               user.ZitadelUserID,
		Email:             user.Email,
		Scopes:            result.Scopes,
		APITokenProjectID: projectID,
		APITokenID:        result.ID,
	}, nil
}

// classifyProfileLookupError maps a user-profile lookup failure during API-token
// validation to the correct HTTP error class (issue #1481). A missing user is a
// genuine invalid token (401): the credential's owning subject no longer exists.
// Any other failure is the database/pool being unavailable — retryable
// infrastructure (503), never a credential verdict.
func classifyProfileLookupError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return apperror.ErrInvalidToken
	}
	return apperror.NewServiceUnavailable("Token validation temporarily unavailable", err)
}

// checkTestToken checks for static test tokens (development only)
// Test token mappings must match testutil.TestTokenConfigs for consistency.
func (m *Middleware) checkTestToken(ctx context.Context, token string) *AuthUser {
	// Test token patterns - keep in sync with testutil.TestTokenConfigs
	testTokens := map[string]struct {
		sub    string
		scopes []string
	}{
		// Simple tokens
		"no-scope":   {sub: "test-user-no-scope", scopes: []string{}},
		"with-scope": {sub: "test-user-with-scope", scopes: []string{"documents:read", "documents:write", "project:read"}},
		"read-only":  {sub: "test-user-read-only", scopes: []string{"documents:read", "project:read", "org:read", "chunks:read", "search:read", "graph:read"}},
		"graph-read": {sub: "test-user-graph-read", scopes: []string{"graph:read", "graph:search:read"}},
		"all-scopes": {sub: "test-user-all-scopes", scopes: GetAllScopes()},
		// E2E tokens - map to AdminUser fixture for predictable test user IDs
		"e2e-test-user":   {sub: "test-admin-user", scopes: GetAllScopes()},
		"e2e-query-token": {sub: "test-admin-user", scopes: GetAllScopes()},
	}

	// Check if token is in the known test tokens map
	if config, ok := testTokens[token]; ok {
		user, _, err := m.userSvc.EnsureProfile(ctx, config.sub, nil)
		if err != nil {
			m.log.Error("failed to ensure test user profile", logger.Error(err))
			return nil
		}

		return &AuthUser{
			ID:     user.ID,
			Sub:    config.sub,
			Scopes: config.scopes,
		}
	}

	// Check for dynamic e2e-* pattern (tokens not in the map above)
	// These create ad-hoc user profiles using the token as the subject ID
	if strings.HasPrefix(token, "e2e-") {
		user, _, err := m.userSvc.EnsureProfile(ctx, token, nil)
		if err != nil {
			m.log.Error("failed to ensure dynamic e2e user profile", logger.Error(err))
			return nil
		}

		return &AuthUser{
			ID:     user.ID,
			Sub:    token,
			Scopes: GetAllScopes(),
		}
	}

	return nil
}

func (m *Middleware) checkStandaloneAPIKey(r *http.Request) *AuthUser {
	if !m.cfg.Standalone.IsConfigured() {
		return nil
	}

	apiKey := r.Header.Get("X-API-Key")
	if apiKey == "" {
		return nil
	}

	// Determine which standalone identity matched the presented key.
	var zitadelID, email string
	switch {
	case apiKey == m.cfg.Standalone.APIKey:
		zitadelID = "standalone"
		email = m.cfg.Standalone.UserEmail
	case m.cfg.Standalone.APIKey2 != "" && apiKey == m.cfg.Standalone.APIKey2:
		zitadelID = "standalone-2"
		email = m.cfg.Standalone.UserEmail2
	default:
		return nil
	}

	// Look up the standalone user's actual UUID
	ctx := r.Context()
	var userID string

	if m.db == nil {
		// No database connection available — fall back to using the zitadel ID as ID
		return &AuthUser{
			ID:     zitadelID,
			Sub:    zitadelID,
			Email:  email,
			Scopes: GetAllScopes(),
		}
	}

	err := m.db.NewSelect().
		TableExpr("core.user_profiles").
		Column("id").
		Where("zitadel_user_id = ?", zitadelID).
		Scan(ctx, &userID)

	if err != nil {
		m.log.Error("failed to lookup standalone user", logger.Error(err))
		return nil
	}

	return &AuthUser{
		ID:     userID, // Use actual UUID from database
		Sub:    zitadelID,
		Email:  email,
		Scopes: GetAllScopes(),
	}
}

// ensureUserProfile ensures the user has a profile and returns AuthUser
func (m *Middleware) ensureUserProfile(ctx context.Context, claims *TokenClaims) (*AuthUser, error) {
	profile := &UserProfileInfo{
		Email:       claims.Email,
		FirstName:   claims.GivenName,
		LastName:    claims.FamilyName,
		DisplayName: claims.Name,
	}

	user, isNew, err := m.userSvc.EnsureProfile(ctx, claims.Sub, profile)
	if err != nil {
		return nil, apperror.ErrInternal.WithInternal(err)
	}

	// Auto-provision default org and project for brand-new users
	if isNew && m.autoProvisionSvc != nil {
		if provErr := m.autoProvisionSvc.ProvisionNewUser(ctx, user.ID, profile); provErr != nil {
			// Log but do not block authentication
			m.log.Error("auto-provision failed for new user",
				slog.String("userID", user.ID),
				logger.Error(provErr),
			)
		}
	}

	return &AuthUser{
		ID:     user.ID,
		Sub:    claims.Sub,
		Email:  claims.Email,
		Scopes: claims.Scopes,
	}, nil
}

// getCachedIntrospection retrieves cached introspection result
func (m *Middleware) getCachedIntrospection(ctx context.Context, token string) (*TokenClaims, error) {
	if m.introspectCacheLookup != nil {
		return m.introspectCacheLookup(ctx, token)
	}
	if m.db == nil {
		return nil, errors.New("auth: no database available for introspection cache")
	}

	hash := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(hash[:])

	var result struct {
		IntrospectionData map[string]any `bun:"introspection_data,type:jsonb"`
		ExpiresAt         time.Time      `bun:"expires_at"`
	}

	err := m.db.NewSelect().
		TableExpr("kb.auth_introspection_cache").
		Column("introspection_data", "expires_at").
		Where("token_hash = ?", tokenHash).
		Where("expires_at > NOW()").
		Scan(ctx, &result)

	if err != nil {
		return nil, err
	}

	// Rehydrate raw claims (never derived scopes).
	return claimsFromCacheData(result.IntrospectionData, result.ExpiresAt), nil
}

// claimsToCacheData serialises the raw claims persisted in the introspection
// cache. Derived scopes are never written: callers pass claims whose Scopes hold
// the raw OIDC scope list (introspection) or nothing (userinfo). The issuer and
// roles are raw identity claims (not derived grants), so they are safe to cache;
// the derived superadmin grant is re-resolved per request.
func claimsToCacheData(claims *TokenClaims) map[string]any {
	data := map[string]any{
		"sub":         claims.Sub,
		"email":       claims.Email,
		"scope":       strings.Join(claims.Scopes, " "),
		"given_name":  claims.GivenName,
		"family_name": claims.FamilyName,
		"name":        claims.Name,
		"iss":         claims.Issuer,
		"auth_source": string(claims.AuthSource),
	}
	if len(claims.Roles) > 0 {
		if raw, err := json.Marshal(claims.Roles); err == nil {
			data["roles"] = string(raw)
		}
	}
	return data
}

// claimsFromCacheData rehydrates TokenClaims from a cached entry.
//
// An entry with no auth_source predates this change. Pre-change, the userinfo
// path cached the full scope catalogue; replaying that as an "explicit Memory
// grant" would silently widen access right after a deploy. Legacy entries are
// therefore treated as identity-only introspection entries with NO scopes, which
// forces re-resolution (fail closed).
func claimsFromCacheData(data map[string]any, expiresAt time.Time) *TokenClaims {
	claims := &TokenClaims{ExpiresAt: expiresAt}
	if sub, ok := data["sub"].(string); ok {
		claims.Sub = sub
	}
	if email, ok := data["email"].(string); ok {
		claims.Email = email
	}
	if givenName, ok := data["given_name"].(string); ok {
		claims.GivenName = givenName
	}
	if familyName, ok := data["family_name"].(string); ok {
		claims.FamilyName = familyName
	}
	if name, ok := data["name"].(string); ok {
		claims.Name = name
	}

	src, _ := data["auth_source"].(string)
	if src == "" {
		claims.AuthSource = authSourceIntrospection
		return claims
	}
	claims.AuthSource = oidcAuthSource(src)
	if scope, ok := data["scope"].(string); ok {
		claims.Scopes = ParseScopes(scope)
	}
	if iss, ok := data["iss"].(string); ok {
		claims.Issuer = iss
	}
	if rawRoles, ok := data["roles"].(string); ok && rawRoles != "" {
		_ = json.Unmarshal([]byte(rawRoles), &claims.Roles)
	}
	return claims
}

// cacheIntrospection stores introspection result in cache
func (m *Middleware) cacheIntrospection(ctx context.Context, token string, claims *TokenClaims) error {
	if m.db == nil {
		return errors.New("auth: no database available for introspection cache")
	}

	hash := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(hash[:])

	// Calculate TTL (use token expiration or config TTL, whichever is sooner)
	ttl := m.cfg.Zitadel.IntrospectCacheTTL
	tokenTTL := time.Until(claims.ExpiresAt)
	if tokenTTL > 0 && tokenTTL < ttl {
		ttl = tokenTTL
	}

	expiresAt := time.Now().Add(ttl)

	raw, err := json.Marshal(claimsToCacheData(claims))
	if err != nil {
		return err
	}

	_, err = m.db.NewInsert().
		Model(&introspectionCacheEntry{
			TokenHash:         tokenHash,
			IntrospectionData: raw,
			ExpiresAt:         expiresAt,
		}).
		On("CONFLICT (token_hash) DO UPDATE").
		Set("introspection_data = EXCLUDED.introspection_data").
		Set("expires_at = EXCLUDED.expires_at").
		Exec(ctx)

	return err
}

// introspectToken calls Zitadel to introspect the token
func (m *Middleware) introspectToken(ctx context.Context, token string) (*TokenClaims, error) {
	result, err := m.zitadelSvc.Introspect(ctx, token)
	if err != nil {
		// Preserve the transport/5xx/circuit-open classification so the caller
		// can distinguish a retryable outage from an invalid token.
		return nil, err
	}

	// nil result means introspection is not configured (no client credentials,
	// or explicitly disabled). Not an infrastructure failure: fall through to
	// the userinfo path.
	if result == nil {
		return nil, errIntrospectionDisabled
	}

	// Inactive token — Zitadel authoritatively rejected it.
	if !result.Active {
		return nil, errTokenInactive
	}

	return &TokenClaims{
		Sub:        result.Sub,
		Email:      result.Email,
		Scopes:     ParseScopes(result.Scope),
		ExpiresAt:  time.Unix(result.Exp, 0),
		GivenName:  result.GivenName,
		FamilyName: result.FamilyName,
		Name:       result.Name,
		Issuer:     result.Issuer,
		Roles:      result.Roles,
		AuthSource: authSourceIntrospection,
	}, nil
}

// authError returns a formatted authentication error
func (m *Middleware) authError(c *echo.Context, err error) error {
	status, body := apperror.ToHTTPError(err)
	return c.JSON(status, body)
}

// GetAllScopes returns all available scopes (for test tokens)
func GetAllScopes() []string {
	return []string{
		"org:read",
		"org:project:create",
		"org:project:delete",
		"org:invite:create",
		"project:read",
		"project:invite:create",
		"documents:read",
		"documents:write",
		"documents:delete",
		"email:read",
		"email:write",
		"sources:write",
		"ingest:write",
		"search:read",
		"search:debug",
		"chunks:read",
		"chunks:write",
		"chat:use",
		"chat:admin",
		"graph:read",
		"graph:write",
		"graph:search:read",
		"graph:search:debug",
		"notifications:read",
		"notifications:write",
		"extraction:read",
		"extraction:write",
		"schema:read",
		"data:read",
		"data:write",
		"mcp:admin",
		"user-activity:read",
		"user-activity:write",
		"tasks:read",
		"tasks:write",
		"discovery:read",
		"discovery:write",
		"admin:read",
		"admin:write",
		"agents:read",
		"agents:write",
	}
}

// MustGetUser retrieves the authenticated user from the Echo context.
// It is safe to call without a nil-check on routes protected by the auth middleware
// (Middleware.RequireAuth / RequireProjectID).
// Panics if called on a route where auth middleware was not applied and the user is nil.
func MustGetUser(c *echo.Context) *AuthUser {
	user := GetUser(c)
	if user == nil {
		panic("auth: MustGetUser called on unauthenticated context — ensure RequireAuth/RequireProjectID middleware is applied")
	}
	return user
}

// GetProjectUUID extracts and UUID-parses the project ID from the authenticated user on the context.
func GetProjectUUID(c *echo.Context) (uuid.UUID, error) {
	projectID, err := GetProjectID(c)
	if err != nil {
		return uuid.UUID{}, err
	}
	return uuid.Parse(projectID)
}

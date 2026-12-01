package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeviceScopesMatchCeiling(t *testing.T) {
	cases := []struct {
		name   string
		scopes []string
		want   bool
	}{
		{"exact ceiling matches", []string{"device:api", "agents:read", "data:read"}, true},
		{"reordered ceiling matches", []string{"data:read", "device:api", "agents:read"}, true},
		{"marker only is below ceiling", []string{"device:api"}, false},
		{"missing marker", []string{"agents:read", "data:read"}, false},
		{"extra write scope rejected", []string{"device:api", "agents:read", "data:read", "data:write"}, false},
		{"tampered to admin rejected", []string{"device:api", "admin:all"}, false},
		{"empty rejected", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, deviceScopesMatchCeiling(tc.scopes))
		})
	}
}

// A device:api token must be rejected on every server path outside the device
// surface (voice/read relay + self-introspection). Mint, member, org and write
// surfaces are out even though the exact-set ceiling also bounds the scopes.
func TestRejectDeviceTokenOutsideSurface(t *testing.T) {
	deviceScopes := []string{"device:api", "agents:read", "data:read"}

	cases := []struct {
		name    string
		method  string
		path    string
		scopes  []string
		wantErr bool
	}{
		{"introspection allowed", "GET", "/api/auth/me", deviceScopes, false},
		{"agent definitions allowed", "GET", "/api/projects/p1/agent-definitions", deviceScopes, false},
		{"agent definition detail allowed", "GET", "/api/projects/p1/agent-definitions/a1", deviceScopes, false},
		{"chat stream allowed", "POST", "/api/chat/stream", deviceScopes, false},
		{"conversation list allowed", "GET", "/api/chat/conversations", deviceScopes, false},
		{"conversation history allowed", "GET", "/api/chat/c1/history", deviceScopes, false},
		{"question respond allowed", "POST", "/api/projects/p1/agent-questions/q1/respond", deviceScopes, false},
		{"question cancel allowed", "POST", "/api/projects/p1/agent-questions/q1/cancel", deviceScopes, false},
		{"question respond extra segment rejected", "POST", "/api/projects/p1/agent-questions/q1/respond/x", deviceScopes, true},
		{"question respond missing question rejected", "POST", "/api/projects/p1/agent-questions//respond", deviceScopes, true},
		{"scheduled agents allowed", "GET", "/api/projects/p1/agents", deviceScopes, false},
		{"scheduled runs allowed", "GET", "/api/projects/p1/agents/a1/runs", deviceScopes, false},
		{"tool approvals allowed", "GET", "/api/projects/p1/agent-approvals", deviceScopes, false},
		{"work items allowed", "GET", "/api/projects/p1/work-items", deviceScopes, false},
		{"board runs allowed", "GET", "/api/projects/p1/work-items/runs", deviceScopes, false},
		{"agent detail rejected", "GET", "/api/projects/p1/agents/a1", deviceScopes, true},
		{"agent pending events rejected", "GET", "/api/projects/p1/agents/a1/pending-events", deviceScopes, true},
		{"work item detail rejected", "GET", "/api/projects/p1/work-items/c1", deviceScopes, true},
		{"approval extra segment rejected", "GET", "/api/projects/p1/agent-approvals/x", deviceScopes, true},
		{"search allowed", "POST", "/api/search/unified", deviceScopes, false},
		{"graph objects search allowed", "GET", "/api/graph/objects/search", deviceScopes, false},

		// Object card reads (iOS chat): one object by UUID, its history and
		// edges, and the project's compiled types. Exact shapes only.
		{"graph object read allowed", "GET", "/api/graph/objects/11111111-1111-1111-1111-111111111111", deviceScopes, false},
		{"graph object history allowed", "GET", "/api/graph/objects/11111111-1111-1111-1111-111111111111/history", deviceScopes, false},
		{"graph object edges allowed", "GET", "/api/graph/objects/11111111-1111-1111-1111-111111111111/edges", deviceScopes, false},
		{"graph object non-uuid id rejected", "GET", "/api/graph/objects/count", deviceScopes, true},
		{"graph object fts rejected", "GET", "/api/graph/objects/fts", deviceScopes, true},
		{"graph object tags rejected", "GET", "/api/graph/objects/tags", deviceScopes, true},
		{"graph object braced uuid rejected", "GET", "/api/graph/objects/{11111111-1111-1111-1111-111111111111}", deviceScopes, true},
		{"graph object contributions rejected", "GET", "/api/graph/objects/11111111-1111-1111-1111-111111111111/contributions", deviceScopes, true},
		{"graph object similar rejected", "GET", "/api/graph/objects/11111111-1111-1111-1111-111111111111/similar", deviceScopes, true},
		{"graph object deeper path rejected", "GET", "/api/graph/objects/11111111-1111-1111-1111-111111111111/history/x", deviceScopes, true},
		{"graph object patch rejected", "PATCH", "/api/graph/objects/11111111-1111-1111-1111-111111111111", deviceScopes, true},
		{"graph object delete rejected", "DELETE", "/api/graph/objects/11111111-1111-1111-1111-111111111111", deviceScopes, true},
		{"compiled types allowed", "GET", "/api/schemas/projects/p1/compiled-types", deviceScopes, false},
		{"compiled types without project rejected", "GET", "/api/schemas/projects//compiled-types", deviceScopes, true},
		{"compiled types deeper path rejected", "GET", "/api/schemas/projects/p1/compiled-types/x", deviceScopes, true},
		{"other schema read rejected", "GET", "/api/schemas/projects/p1/installed", deviceScopes, true},
		{"voice enablement setting allowed", "GET", "/api/projects/p1/settings/voice/enabled", deviceScopes, false},

		{"chat run cancel allowed", "POST", "/api/chat/runs/r1/cancel", deviceScopes, false},
		{"chat run cancel extra segment rejected", "POST", "/api/chat/runs/r1/cancel/x", deviceScopes, true},
		{"chat run cancel missing run rejected", "POST", "/api/chat/runs//cancel", deviceScopes, true},
		{"chat run cancel wrong action rejected", "POST", "/api/chat/runs/r1/stop", deviceScopes, true},
		{"chat run cancel nested rejected", "POST", "/api/chat/runs/a/b/cancel", deviceScopes, true},
		{"chat run cancel wrong method rejected", "PUT", "/api/chat/runs/r1/cancel", deviceScopes, true},
		{"agent run read stays closed", "GET", "/api/projects/p1/agent-runs/r1", deviceScopes, true},
		{"agent-scoped cancel stays closed", "POST", "/api/projects/p1/agents/a1/runs/r1/cancel", deviceScopes, true},

		// Work-item writes from the iOS object card (issue #454): exactly the
		// status and reassign shapes, POST only, one project + one canonical id.
		{"work item status write allowed", "POST", "/api/projects/p1/work-items/c1/status", deviceScopes, false},
		{"work item reassign write allowed", "POST", "/api/projects/p1/work-items/c1/reassign", deviceScopes, false},
		{"work item status write without canonical id rejected", "POST", "/api/projects/p1/work-items//status", deviceScopes, true},
		{"work item status write without project rejected", "POST", "/api/projects//work-items/c1/status", deviceScopes, true},
		{"work item status write deeper path rejected", "POST", "/api/projects/p1/work-items/c1/status/x", deviceScopes, true},
		{"work item status write wrong method rejected", "GET", "/api/projects/p1/work-items/c1/status", deviceScopes, true},
		{"work item approve stays closed", "POST", "/api/projects/p1/work-items/c1/approve", deviceScopes, true},
		{"work item request-changes stays closed", "POST", "/api/projects/p1/work-items/c1/request-changes", deviceScopes, true},
		{"work item retry stays closed", "POST", "/api/projects/p1/work-items/c1/retry", deviceScopes, true},
		{"work item unblock stays closed", "POST", "/api/projects/p1/work-items/c1/unblock", deviceScopes, true},
		{"work item cancel stays closed", "POST", "/api/projects/p1/work-items/c1/cancel", deviceScopes, true},
		{"work item comments stay closed", "POST", "/api/projects/p1/work-items/c1/comments", deviceScopes, true},
		{"work item runs write stays closed", "POST", "/api/projects/p1/work-items/runs", deviceScopes, true},

		// Capture writes (iOS share extension): exactly two shapes, one project id.
		{"remember text allowed", "POST", "/api/projects/p1/remember", deviceScopes, false},
		{"remember file allowed", "POST", "/api/projects/p1/remember/file", deviceScopes, false},
		{"remember without project rejected", "POST", "/api/projects//remember", deviceScopes, true},
		{"remember deeper path rejected", "POST", "/api/projects/p1/remember/file/x", deviceScopes, true},
		{"remember trailing slash rejected", "POST", "/api/projects/p1/remember/", deviceScopes, true},
		{"remember wrong method rejected", "GET", "/api/projects/p1/remember", deviceScopes, true},
		{"remember sibling write rejected", "POST", "/api/projects/p1/forget", deviceScopes, true},

		{"conversation archive allowed", "POST", "/api/chat/c1/archive", deviceScopes, false},
		{"conversation unarchive allowed", "POST", "/api/chat/c1/unarchive", deviceScopes, false},
		{"conversation delete allowed", "DELETE", "/api/chat/c1", deviceScopes, false},
		{"conversation archive extra segment rejected", "POST", "/api/chat/c1/archive/extra", deviceScopes, true},
		{"conversation unarchive extra segment rejected", "POST", "/api/chat/c1/unarchive/extra", deviceScopes, true},
		{"conversation archive nested id rejected", "POST", "/api/chat/c1/nested/archive", deviceScopes, true},
		{"conversation archive missing id rejected", "POST", "/api/chat//archive", deviceScopes, true},
		{"conversation lifecycle unknown action rejected", "POST", "/api/chat/c1/delete", deviceScopes, true},
		{"conversation delete wrong method rejected", "POST", "/api/chat/c1", deviceScopes, true},
		{"conversation delete nested rejected", "DELETE", "/api/chat/c1/nested", deviceScopes, true},
		{"conversation message write rejected", "POST", "/api/chat/c1/messages", deviceScopes, true},
		{"conversation delete archive path rejected", "DELETE", "/api/chat/c1/archive", deviceScopes, true},

		// Rename (issue #1723): the iOS Chats list renames a conversation via
		// the gateway's PATCH /api/conversations/{id}, which relays exactly this
		// memory shape. One non-empty conversation id, PATCH only.
		{"conversation rename allowed", "PATCH", "/api/chat/c1", deviceScopes, false},
		{"conversation rename without id rejected", "PATCH", "/api/chat/", deviceScopes, true},
		{"conversation rename nested rejected", "PATCH", "/api/chat/c1/history", deviceScopes, true},
		{"conversation rename via put rejected", "PUT", "/api/chat/c1", deviceScopes, true},

		{"other voice setting rejected", "GET", "/api/projects/p1/settings/voice/goodbyeText", deviceScopes, true},
		{"non-voice setting rejected", "GET", "/api/projects/p1/settings/budget/limit", deviceScopes, true},
		{"voice setting write rejected", "PUT", "/api/projects/p1/settings/voice/enabled", deviceScopes, true},
		{"voice setting deeper path rejected", "GET", "/api/projects/p1/settings/voice/enabled/extra", deviceScopes, true},
		{"voice setting without project rejected", "GET", "/api/projects//settings/voice/enabled", deviceScopes, true},

		{"token mint rejected", "POST", "/api/projects/p1/tokens", deviceScopes, true},
		{"device token mint rejected", "POST", "/api/projects/p1/device-tokens", deviceScopes, true},
		{"members rejected", "GET", "/api/projects/p1/members", deviceScopes, true},
		{"orgs rejected", "GET", "/api/orgs", deviceScopes, true},
		{"projects list rejected", "GET", "/api/projects", deviceScopes, true},
		{"agent create rejected", "POST", "/api/projects/p1/agents", deviceScopes, true},
		{"chat conversation create rejected", "POST", "/api/chat/conversations", deviceScopes, true},
		{"graph object write rejected", "POST", "/api/graph/objects", deviceScopes, true},

		{"normal token unaffected", "POST", "/api/projects/p1/tokens", []string{"projects:read"}, false},
		{"normal user token on members unaffected", "GET", "/api/projects/p1/members", []string{"data:read"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := rejectDeviceTokenOutsideSurface(tc.method, tc.path, tc.scopes)
			if tc.wantErr {
				require.Error(t, err)
				assert.Equal(t, 403, apperrStatusAuth(err))
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestDeviceWorkItemWriteScopeCarveOut pins the one place a device credential
// gets past the agents:write gate: exactly the two work-item write shapes the
// iOS object card posts to (issue #454). The ceiling itself is unchanged — the
// token still carries no agents:write — and every sibling work-item write is
// still refused. Only the two exact path shapes are admitted.
func TestDeviceWorkItemWriteScopeCarveOut(t *testing.T) {
	deviceUser := &AuthUser{
		ID:                "u1",
		Scopes:            []string{"device:api", "agents:read", "data:read"},
		APITokenID:        "tok1",
		APITokenProjectID: "p1",
	}

	newEcho := func(user *AuthUser) *echo.Echo {
		m := &Middleware{}
		e := echo.New()
		e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c *echo.Context) error {
				c.Set(string(UserContextKey), user)
				return next(c)
			}
		})
		work := e.Group("/api/projects/:projectId/work-items")
		work.Use(m.RequireProjectTokenScope())
		work.Use(m.RequireAPITokenScopes("agents:write"))
		for _, action := range []string{
			"status", "reassign", "approve", "request-changes",
			"retry", "unblock", "cancel", "comments",
		} {
			path := "/:canonicalId/" + action
			work.POST(path, func(c *echo.Context) error {
				return c.NoContent(http.StatusNoContent)
			})
		}
		return e
	}

	cases := []struct {
		name       string
		user       *AuthUser
		path       string
		wantStatus int
	}{
		{"device status admitted", deviceUser, "/api/projects/p1/work-items/c1/status", http.StatusNoContent},
		{"device reassign admitted", deviceUser, "/api/projects/p1/work-items/c1/reassign", http.StatusNoContent},
		{"device approve refused", deviceUser, "/api/projects/p1/work-items/c1/approve", http.StatusForbidden},
		{"device request-changes refused", deviceUser, "/api/projects/p1/work-items/c1/request-changes", http.StatusForbidden},
		{"device retry refused", deviceUser, "/api/projects/p1/work-items/c1/retry", http.StatusForbidden},
		{"device unblock refused", deviceUser, "/api/projects/p1/work-items/c1/unblock", http.StatusForbidden},
		{"device cancel refused", deviceUser, "/api/projects/p1/work-items/c1/cancel", http.StatusForbidden},
		{"device comments refused", deviceUser, "/api/projects/p1/work-items/c1/comments", http.StatusForbidden},
		{"device foreign project status refused", deviceUser, "/api/projects/p2/work-items/c1/status", http.StatusForbidden},
		{"device foreign project reassign refused", deviceUser, "/api/projects/p2/work-items/c1/reassign", http.StatusForbidden},
		{
			"non-device token still refused",
			&AuthUser{ID: "u2", Scopes: []string{"data:read"}, APITokenID: "tok2", APITokenProjectID: "p1"},
			"/api/projects/p1/work-items/c1/status",
			http.StatusForbidden,
		},
		{
			"agents:write token unaffected",
			&AuthUser{ID: "u3", Scopes: []string{"agents:write"}, APITokenID: "tok3", APITokenProjectID: "p1"},
			"/api/projects/p1/work-items/c1/status",
			http.StatusNoContent,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEcho(tc.user)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			e.ServeHTTP(rec, req)
			assert.Equal(t, tc.wantStatus, rec.Code, "body=%s", rec.Body.String())
		})
	}
}

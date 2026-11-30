package agents

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/mcp"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// testResolveTypeScope derives the run scope through the executor seam with no
// tree reader installed. The existing derivation tests use it so they keep
// pinning the executor's own behaviour; expansion has its own tests below.
func testResolveTypeScope(t *testing.T, def *AgentDefinition) *mcp.TypeScope {
	t.Helper()
	return (&AgentExecutor{}).resolveTypeScope(t.Context(), "project-test", def)
}

// fakeTypeTreeReader stands in for *schemas.Repository at the one seam the
// executor uses. The tree walk itself is tested against a real database in
// domain/schemas, so this fake pins only the executor's plumbing: which names it
// sends, and that the expanded flat set is what reaches the tool layer.
type fakeTypeTreeReader struct {
	expanded     []string
	err          error
	gotProjectID string
	gotNames     []string
	calls        int
}

func (f *fakeTypeTreeReader) ExpandObjectTypeScope(_ context.Context, projectID string, names []string) ([]string, error) {
	f.calls++
	f.gotProjectID = projectID
	f.gotNames = append([]string(nil), names...)
	if f.err != nil {
		return nil, f.err
	}
	return f.expanded, nil
}

// TestResolveTypeScopeExpandsObjectTypes pins design D11's four branches at the
// executor seam: the definition's object allowlist is expanded through the tree
// reader before mcp.NewTypeScope, so the tool layer only ever sees flat exact
// names.
func TestResolveTypeScopeExpandsObjectTypes(t *testing.T) {
	cases := []struct {
		name      string
		allowlist []string
		expanded  []string
		allowed   []string
		denied    []string
	}{
		{
			name:      "a parent allows its children",
			allowlist: []string{"CreativeWork"},
			expanded:  []string{"CreativeWork", "Movie", "Novel"},
			allowed:   []string{"CreativeWork", "Movie", "Novel"},
			denied:    []string{"Person", "Organization", "Thing"},
		},
		{
			name:      "a sibling stays excluded",
			allowlist: []string{"Person"},
			expanded:  []string{"Person"},
			allowed:   []string{"Person"},
			denied:    []string{"Organization", "Thing"},
		},
		{
			name:      "ancestors are not implied",
			allowlist: []string{"Movie"},
			expanded:  []string{"Movie"},
			allowed:   []string{"Movie"},
			denied:    []string{"CreativeWork", "Thing"},
		},
		{
			name:      "an unknown name does not widen the scope",
			allowlist: []string{"Widget"},
			expanded:  []string{"Widget"},
			allowed:   []string{"Widget"},
			denied:    []string{"Thing", "Person"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeTypeTreeReader{expanded: tc.expanded}
			ae := &AgentExecutor{typeTree: reader}
			def := &AgentDefinition{ID: "agent-1", Config: map[string]any{
				objectTypesConfigKey: tc.allowlist,
			}}

			scope := ae.resolveTypeScope(t.Context(), "proj-42", def)
			require.NotNil(t, scope, "a non-empty allowlist must produce a restricted scope")

			for _, name := range tc.allowed {
				if !scope.AllowsObject(name) {
					t.Errorf("%q must be allowed by the derived scope (objectTypes %v)", name, tc.allowlist)
				}
			}
			for _, name := range tc.denied {
				if scope.AllowsObject(name) {
					t.Errorf("%q must be excluded by the derived scope (objectTypes %v)", name, tc.allowlist)
				}
			}
			if reader.calls != 1 {
				t.Fatalf("tree reader calls = %d, want 1", reader.calls)
			}
			if reader.gotProjectID != "proj-42" {
				t.Fatalf("tree reader project = %q, want proj-42", reader.gotProjectID)
			}
			if !reflect.DeepEqual(reader.gotNames, tc.allowlist) {
				t.Fatalf("tree reader names = %v, want %v", reader.gotNames, tc.allowlist)
			}
		})
	}
}

// TestResolveTypeScopeThreadsFlatExactNames is task 7.3's proof that the scope
// handed to the tool layer is a flat exact-name set: the executor passes the
// reader's names through unchanged (deduplicated and sorted by NewTypeScope) and
// the context carries exactly that scope. No tool can need the tree.
func TestResolveTypeScopeThreadsFlatExactNames(t *testing.T) {
	reader := &fakeTypeTreeReader{expanded: []string{"Novel", "CreativeWork", "Movie", "Movie"}}
	ae := &AgentExecutor{typeTree: reader}
	def := &AgentDefinition{ID: "agent-1", Config: map[string]any{
		objectTypesConfigKey:       []string{"CreativeWork"},
		relationshipTypesConfigKey: []string{"CITES"},
	}}

	scope := ae.resolveTypeScope(t.Context(), "proj-42", def)
	require.NotNil(t, scope)
	require.Equal(t, []string{"CreativeWork", "Movie", "Novel"}, scope.ObjectTypes(),
		"scope must be the flat, de-duplicated, sorted exact-name set")
	require.Equal(t, []string{"CITES"}, scope.RelationshipTypes(),
		"the relationship allowlist must not be expanded")

	ctx := mcp.ContextWithTypeScope(t.Context(), scope)
	threaded := mcp.TypeScopeFromContext(ctx)
	require.Equal(t, []string{"CreativeWork", "Movie", "Novel"}, threaded.ObjectTypes())
	if threaded.AllowsObject("Organization") {
		t.Fatal("an excluded sibling must not be reachable through the context scope")
	}
}

// TestResolveTypeScopeFailClosedOnTreeReadError pins the failure mode: an
// unreadable tree degrades to the declared exact names, never to an unrestricted
// scope. Widening on a read fault would be the same class of bug as the
// fail-open type gates.
func TestResolveTypeScopeFailClosedOnTreeReadError(t *testing.T) {
	reader := &fakeTypeTreeReader{err: errors.New("tree unavailable")}
	ae := &AgentExecutor{typeTree: reader}
	def := &AgentDefinition{ID: "agent-1", Config: map[string]any{
		objectTypesConfigKey: []string{"CreativeWork"},
	}}

	scope := ae.resolveTypeScope(t.Context(), "proj-42", def)
	require.NotNil(t, scope)
	require.Equal(t, []string{"CreativeWork"}, scope.ObjectTypes())
	if scope.AllowsObject("Movie") {
		t.Fatal("a descendant must not be allowed when the tree could not be read")
	}
	if scope.AllowsObject("Person") {
		t.Fatal("a read failure must never widen the scope to all types")
	}
}

// TestResolveTypeScopeWithoutTreeReaderKeepsExactNames pins the no-reader
// default (unit tests and a deployment without the schemas module): the
// allowlist keeps today's exact-name meaning.
func TestResolveTypeScopeWithoutTreeReaderKeepsExactNames(t *testing.T) {
	def := &AgentDefinition{ID: "agent-1", Config: map[string]any{
		objectTypesConfigKey: []string{"CreativeWork"},
	}}
	scope := testResolveTypeScope(t, def)
	require.Equal(t, []string{"CreativeWork"}, scope.ObjectTypes())
	if scope.AllowsObject("Movie") {
		t.Fatal("without a tree reader, a descendant must not be allowed")
	}
}

// TestResolveTypeScopeLegacyRootIsUnrestricted pins task 7.2's derivation half:
// a stored definition that still names the reserved root is treated as
// unrestricted on the object axis, and the expansion is skipped (the root is
// already "every type"). The definition read path surfaces the stored value, so
// the row is discoverable for migration.
func TestResolveTypeScopeLegacyRootIsUnrestricted(t *testing.T) {
	reader := &fakeTypeTreeReader{}
	ae := &AgentExecutor{typeTree: reader}
	def := &AgentDefinition{ID: "legacy-agent", Config: map[string]any{
		objectTypesConfigKey:       []string{"Thing", "Person"},
		relationshipTypesConfigKey: []string{"CITES"},
	}}

	scope := ae.resolveTypeScope(t.Context(), "proj-42", def)
	require.NotNil(t, scope)
	if !scope.AllowsObject("Person") || !scope.AllowsObject("Movie") || !scope.AllowsObject("Organization") {
		t.Fatal("a legacy root allowlist must leave the object axis unrestricted")
	}
	if scope.AllowsRelationship("AMENDS") || !scope.AllowsRelationship("CITES") {
		t.Fatal("the relationship axis must stay exactly as configured")
	}
	if reader.calls != 0 {
		t.Fatalf("tree reader calls = %d, want 0 (the root needs no expansion)", reader.calls)
	}

	// The stored value is what the definition API returns, so an operator can see
	// the definition that needs migrating.
	require.Equal(t, []string{"Thing", "Person"}, def.ToDTO().ObjectTypes)

	// A root-only allowlist plus no relationship restriction is indistinguishable
	// from the empty allowlist: both are unrestricted.
	rootOnly := &AgentDefinition{ID: "legacy-agent-2", Config: map[string]any{
		objectTypesConfigKey: []string{"Thing"},
	}}
	if got := ae.resolveTypeScope(t.Context(), "proj-42", rootOnly); got != nil {
		t.Fatalf("root-only scope = %#v, want nil (unrestricted)", got)
	}
}

// TestResolveTypeScopeRelationshipRootIsNotSpecial pins the requirement that
// relationship-type allowlists are unaffected: the root is only reserved in the
// object tree, so a relationship named "Thing" keeps its exact meaning.
func TestResolveTypeScopeRelationshipRootIsNotSpecial(t *testing.T) {
	def := &AgentDefinition{ID: "agent-1", Config: map[string]any{
		relationshipTypesConfigKey: []string{"Thing"},
	}}
	scope := testResolveTypeScope(t, def)
	require.NotNil(t, scope)
	if !scope.AllowsRelationship("Thing") || scope.AllowsRelationship("CITES") {
		t.Fatal("a relationship allowlist must keep its exact-match meaning")
	}
	if !scope.AllowsObject("Anything") {
		t.Fatal("a relationship-only allowlist must leave object types unrestricted")
	}
}

// TestValidateObjectTypesAllowlist pins the save-time refusal (task 7.2): the
// reserved root is refused with an explanation that it means all types and that
// an empty allowlist already does that. Other names, including a relationship
// allowlist entry, are untouched.
func TestValidateObjectTypesAllowlist(t *testing.T) {
	if err := validateObjectTypesAllowlist(nil); err != nil {
		t.Fatalf("empty allowlist refused: %v", err)
	}
	if err := validateObjectTypesAllowlist([]string{"Person", "CreativeWork"}); err != nil {
		t.Fatalf("non-root allowlist refused: %v", err)
	}

	err := validateObjectTypesAllowlist([]string{"Person", "Thing"})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	for _, want := range []string{`"Thing"`, "reserved root", "all object types", "empty"} {
		if !strings.Contains(appErr.Message, want) {
			t.Errorf("refusal %q must contain %q", appErr.Message, want)
		}
	}
}

// TestCreateDefinition_ReservedRootObjectTypeReturns400 drives the real create
// handler: a save naming the reserved root is refused with a 400 before any
// repository call (the handler's repo is nil, so reaching a 400 proves the
// validation fires first). The raw config map is covered too, because it is the
// second way an allowlist can be written.
func TestCreateDefinition_ReservedRootObjectTypeReturns400(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "typed allowlist", body: `{"name":"a","objectTypes":["Person","Thing"]}`},
		{name: "root only", body: `{"name":"a","objectTypes":["Thing"]}`},
		{name: "raw config map", body: `{"name":"a","config":{"objectTypes":["Thing"]}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHandler()
			c, _ := newEchoContextWithUser(http.MethodPost, "/api/projects/proj-test-id/agent-definitions", tc.body)

			err := h.CreateDefinition(c)

			require.Error(t, err)
			var appErr *apperror.Error
			require.ErrorAs(t, err, &appErr, "expected *apperror.Error, got %T: %v", err, err)
			require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
			if !strings.Contains(appErr.Message, "reserved root") {
				t.Fatalf("refusal must explain the root, got %q", appErr.Message)
			}
		})
	}
}

package schemas

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

func TestPriorFromSchemaID(t *testing.T) {
	cases := []struct {
		name string
		job  *SchemaMigrationJob
		want string
	}{
		{"nil job", nil, ""},
		{"no chain falls back to overall from", &SchemaMigrationJob{FromSchemaID: "from-overall"}, "from-overall"},
		{
			"multi-hop chain uses final hop from",
			&SchemaMigrationJob{
				FromSchemaID: "from-overall",
				Chain: []MigrationHop{
					{FromSchemaID: "v1", ToSchemaID: "v1-1"},
					{FromSchemaID: "v1-1", ToSchemaID: "v2"},
				},
			},
			"v1-1",
		},
		{
			"chain final hop with empty from falls back",
			&SchemaMigrationJob{
				FromSchemaID: "from-overall",
				Chain:        []MigrationHop{{FromSchemaID: "", ToSchemaID: "v2"}},
			},
			"from-overall",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := priorFromSchemaID(tc.job); got != tc.want {
				t.Fatalf("priorFromSchemaID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildRestoreTypeRegistryPlan(t *testing.T) {
	from := &GraphMemorySchema{
		ID: "from-id",
		ObjectTypeSchemas: json.RawMessage(`[
			{"name":"Person","properties":{"name":{"type":"string"}}},
			{"name":"Belief","properties":{"text":{"type":"string"}}}
		]`),
	}
	to := &GraphMemorySchema{
		ID: "to-id",
		ObjectTypeSchemas: json.RawMessage(`[
			{"name":"Person","properties":{"name":{"type":"string"},"age":{"type":"number"}}},
			{"name":"Organization","properties":{"title":{"type":"string"}}}
		]`),
	}

	actions, fromTypeNames := buildRestoreTypeRegistryPlan(from, to)

	if len(actions) != 2 {
		t.Fatalf("expected 2 restore actions, got %d", len(actions))
	}
	byName := map[string]typeAction{}
	for _, a := range actions {
		byName[a.name] = a
		if a.action != "restore" {
			t.Errorf("action %q = %q, want restore", a.name, a.action)
		}
		if len(a.ownedSchemaIDs) != 2 || a.ownedSchemaIDs[0] != "from-id" || a.ownedSchemaIDs[1] != "to-id" {
			t.Errorf("action %q ownedSchemaIDs = %v, want [from-id to-id]", a.name, a.ownedSchemaIDs)
		}
	}
	if _, ok := byName["Person"]; !ok {
		t.Error("expected a Person restore action")
	}
	if _, ok := byName["Belief"]; !ok {
		t.Error("expected a Belief restore action")
	}

	// The restored Person definition must be the FROM definition (no "age").
	person := string(byName["Person"].incomingSchema)
	if !strings.Contains(person, `"name"`) {
		t.Errorf("Person restore schema missing from property: %s", person)
	}
	if strings.Contains(person, `"age"`) {
		t.Errorf("Person restore schema must not contain to-only property: %s", person)
	}

	// fromTypeNames drives the ownership-scoped delete: to-only names such as
	// Organization must not appear, otherwise its owned row would survive.
	if len(fromTypeNames) != 2 {
		t.Fatalf("fromTypeNames = %v, want 2 from-pack names", fromTypeNames)
	}
	wantNames := map[string]bool{"Person": true, "Belief": true}
	for _, n := range fromTypeNames {
		if !wantNames[n] {
			t.Errorf("unexpected fromTypeName %q", n)
		}
	}
}

// TestBuildRestoreTypeRegistryPlanRenameOwnership documents the reconciliation
// rule for an in-place type rename: the from-pack name list drives which owned
// rows survive, so a to-owned row carrying a renamed name is deleted even
// though it is not in the to-pack's own type list.
func TestBuildRestoreTypeRegistryPlanRenameOwnership(t *testing.T) {
	// from-pack declares Contract; the to-pack renames it to Agreement.
	from := &GraphMemorySchema{
		ID:                "from-id",
		ObjectTypeSchemas: json.RawMessage(`[{"name":"Contract","properties":{"amount":{"type":"number"}}}]`),
	}
	to := &GraphMemorySchema{
		ID:                "to-id",
		ObjectTypeSchemas: json.RawMessage(`[{"name":"Agreement","properties":{"amount":{"type":"number"},"signed":{"type":"boolean"}}}]`),
	}

	actions, fromTypeNames := buildRestoreTypeRegistryPlan(from, to)

	if len(actions) != 1 || actions[0].name != "Contract" {
		t.Fatalf("actions = %+v, want single Contract restore", actions)
	}
	if actions[0].action != "restore" {
		t.Errorf("action = %q, want restore", actions[0].action)
	}
	if len(actions[0].ownedSchemaIDs) != 2 ||
		actions[0].ownedSchemaIDs[0] != "from-id" ||
		actions[0].ownedSchemaIDs[1] != "to-id" {
		t.Errorf("ownedSchemaIDs = %v, want [from-id to-id]", actions[0].ownedSchemaIDs)
	}
	if !strings.Contains(string(actions[0].incomingSchema), `"amount"`) ||
		strings.Contains(string(actions[0].incomingSchema), `"signed"`) {
		t.Errorf("restore schema must be the from-pack definition, got %s", actions[0].incomingSchema)
	}
	if len(fromTypeNames) != 1 || fromTypeNames[0] != "Contract" {
		t.Fatalf("fromTypeNames = %v, want [Contract] (Agreement must not survive)", fromTypeNames)
	}
}

func TestBuildRestoreTypeRegistryPlanNilPacks(t *testing.T) {
	if actions, fromTypeNames := buildRestoreTypeRegistryPlan(nil, &GraphMemorySchema{ID: "to"}); actions != nil || fromTypeNames != nil {
		t.Fatalf("expected nil plan for nil from-pack, got %v / %v", actions, fromTypeNames)
	}
	if actions, fromTypeNames := buildRestoreTypeRegistryPlan(&GraphMemorySchema{ID: "from"}, nil); actions != nil || fromTypeNames != nil {
		t.Fatalf("expected nil plan for nil to-pack, got %v / %v", actions, fromTypeNames)
	}
}

// TestRefuseArchiveMarkedTypeDeclarations pins the restore's two name rules:
// padding is allowed through (it is restored verbatim and warned), while a
// spelling carrying the archive marker is refused before any write, with a
// 400-shaped message naming the spelling and why a live row cannot carry it
// (#1363). Letting it through reached the registry's CHECK and aborted the
// rollback with a raw constraint violation.
func TestRefuseArchiveMarkedTypeDeclarations(t *testing.T) {
	if err := refuseArchiveMarkedTypeDeclarations(json.RawMessage(`[
		{"name":" Gadget","properties":{"label":{"type":"string"}}}
	]`)); err != nil {
		t.Fatalf("a padded name is restored verbatim, not refused: %v", err)
	}

	err := refuseArchiveMarkedTypeDeclarations(json.RawMessage(`[
		{"name":"Gadget~superseded-abc12345","properties":{"label":{"type":"string"}}}
	]`))
	if err == nil {
		t.Fatal("a declared spelling carrying the archive marker must be refused")
	}
	appErr, ok := errors.AsType[*apperror.Error](err)
	if !ok {
		t.Fatalf("the refusal must be an app error, got %T: %v", err, err)
	}
	if appErr.HTTPStatus != 400 {
		t.Errorf("a pack the operator cannot fix is a 400-shaped refusal, got %d", appErr.HTTPStatus)
	}
	for _, want := range []string{
		"a rollback cannot restore",            // why this rollback is impossible
		`"Gadget~superseded-abc12345"`,         // the offending spelling, so the pack is identifiable
		"reserved for archived type spellings", // the rule the pack breaks
		"live registry row cannot carry",       // the constraint it would fail
	} {
		if !strings.Contains(appErr.Message, want) {
			t.Errorf("the refusal should mention %q, got %q", want, appErr.Message)
		}
	}
}

package graph_test

// Task 6.4 of the object-type-hierarchy change is two halves, and only one of
// them was missing.
//
// The type-write half is refusal: a child that redeclares an inherited property
// with an incompatible type or format is refused when the *type* is written
// (design D7 check 6, D9), pinned in domain/schemas by
// TestValidateTypeTreeRefusals's "incompatible property override" and
// "incompatible property format" cases — a clash with the *parent's* own
// declaration — and by TestValidateTypeTreeRefusesAMultiHopCatalogueConflict
// (type_tree_validate_test.go:464), the ancestor the walk once missed: a
// property declared two catalogue hops above the written type's parent
// (CreativeWork's author_name, seen from a Paper parented on ScholarlyArticle).
// That test also accepts the same property declared compatibly through the same
// chain, so it pins inheritance rather than a blanket refusal.
//
// The object-write half is acceptance, and it was unasserted — worse, it did not
// hold: graph's schema provider read each pack declaration on its own, so the
// write path validated against the child's declarations alone. This file asserts
// the effective set through the real provider and a real object write, so the
// seam under test is the one production uses: the provider reads the assigned
// packs (graph/module.go:GetProjectSchemas), resolves them through
// domain/schemas's EffectiveTypeResolver (ResolveTypeSet — the same walk the
// compiled and extraction reads use, design D10), and
// graph.Service.validateObjectProperties validates against that set
// (graph/service.go:415-444).
//
// The discriminating properties are deliberately declared only by the
// *grandparent* and carry constraints the child does not repeat (a type, a
// bound, an enum, a required entry). If validation saw the child's own
// declaration instead of the effective one, every assertion below flips: "95"
// stays a string instead of being coerced to 95, 300 passes the bound,
// "hovercraft" passes the enum, and an object without the property is accepted.
// An unknown key would pass through unvalidated (graph/validation.go:824), so the
// fixture declares the properties rather than inventing them.
//
// The fixture names are synthetic on purpose: a chain the shipped catalogue
// knows (Car/Vehicle/Machine) would also inherit the catalogue root's
// declaration (design D4/4.10) and mix that rule into this test.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// effectivePropertyPack is a three-level chain whose constraints all live on the
// grandparent:
//
//	FixtureMachine  runtime: integer, maximum 240   hullClass: enum [compact, full]
//	                required: [runtime]
//	  FixtureVehicle  (declares nothing of its own)
//	    FixtureCar    vin: string
//
// FixtureCar therefore declares one property and inherits three declarations,
// including the required entry. Anything its write validates beyond `vin` came
// from the effective set.
const effectivePropertyPack = `{
  "FixtureMachine": {
    "parent": "Thing",
    "properties": {
      "runtime":   {"type": "integer", "maximum": 240},
      "hullClass": {"type": "string", "enum": ["compact", "full"]}
    },
    "required": ["runtime"]
  },
  "FixtureVehicle": {"parent": "FixtureMachine"},
  "FixtureCar": {
    "parent": "FixtureVehicle",
    "properties": {"vin": {"type": "string"}}
  }
}`

func setupEffectivePropertyTest(t *testing.T) (context.Context, *graph.Service, graph.SchemaProvider, bun.IDB, uuid.UUID) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testutil.SetupTestDBOrFail(t, ctx, "graph_effective_properties")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, "Effective Properties Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Effective Properties Project " + projectID,
	}, testutil.AdminUser.ID))

	pack := &schemas.GraphMemorySchema{
		ID:                      uuid.NewString(),
		Name:                    "effective-property-pack",
		Version:                 "1.0.0",
		ObjectTypeSchemas:       json.RawMessage(effectivePropertyPack),
		RelationshipTypeSchemas: json.RawMessage(`{}`),
		UIConfigs:               json.RawMessage(`{}`),
		ExtractionPrompts:       json.RawMessage(`{}`),
		ProjectID:               &projectID,
	}
	_, err := db.NewInsert().Model(pack).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&schemas.ProjectMemorySchema{
		ID: uuid.NewString(), ProjectID: projectID, SchemaID: pack.ID,
		Active: true, InstalledAt: time.Now(),
	}).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := graph.ProvideSchemaProviderWithResolver(db, log, schemas.NewEffectiveTypeResolver())
	cfg := *tdb.Config
	repo := graph.NewRepository(db, log, &cfg)
	svc := graph.NewService(repo, log, provider,
		nil, nil, nil, nil, graph.NoopEventSink{}, nil, nil)
	return ctx, svc, provider, db, uuid.MustParse(projectID)
}

// TestInheritedPropertyIsAcceptedOnTheObjectWrite is the 6.4 object-write half.
// Every subtest names the behaviour that would differ if the write were validated
// against FixtureCar's own declaration instead of the effective set.
func TestInheritedPropertyIsAcceptedOnTheObjectWrite(t *testing.T) {
	ctx, svc, provider, db, projectID := setupEffectivePropertyTest(t)

	// The read half: the resolver folded FixtureMachine's declarations into
	// FixtureCar. This is the set validateObjectProperties receives; the write
	// assertions below prove the write path consumes it.
	t.Run("the provider resolves the grandchild over its whole chain", func(t *testing.T) {
		got, err := provider.GetProjectSchemas(ctx, projectID.String())
		require.NoError(t, err)
		car, ok := got.ObjectSchemas["FixtureCar"]
		require.True(t, ok, "FixtureCar must be offered")
		require.Equal(t, []string{"FixtureVehicle", "FixtureMachine", "Thing"}, car.Ancestors)
		require.Equal(t, "string", car.Properties["vin"].Type, "the child's own declaration")
		runtime, ok := car.Properties["runtime"]
		require.True(t, ok, "the grandparent's declaration must be merged in")
		require.Equal(t, "integer", runtime.Type)
		require.NotNil(t, runtime.Maximum)
		require.Equal(t, float64(240), *runtime.Maximum)
		assert.Equal(t, []any{"compact", "full"}, car.Properties["hullClass"].Enum)
		require.Equal(t, []string{"runtime"}, car.Required, "the grandparent's required entry is inherited")
	})

	t.Run("an inherited integer is coerced on a grandchild write", func(t *testing.T) {
		resp, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
			Type: "FixtureCar",
			Key:  effectivePropertyKey("car-coerced"),
			Properties: map[string]any{
				"vin":       "1HGCM82633A004352",
				"runtime":   "95", // a string the *inherited* integer declaration coerces
				"hullClass": "compact",
			},
		}, nil)
		require.NoError(t, err, "an inherited property must be accepted on the object write")

		// If FixtureCar's own declaration were the schema, `runtime` would be an
		// unknown key and pass through as the string "95" (validation.go:824).
		require.IsType(t, float64(0), resp.Properties["runtime"],
			"the inherited integer declaration must coerce, not the child's absence of one")
		assert.Equal(t, float64(95), resp.Properties["runtime"])
	})

	t.Run("a value past an inherited bound is refused", func(t *testing.T) {
		_, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
			Type:       "FixtureCar",
			Key:        effectivePropertyKey("car-over-bound"),
			Properties: map[string]any{"runtime": 300, "hullClass": "full"},
		}, nil)
		require.Error(t, err, "the grandparent's maximum must gate the write")
		assert.Contains(t, err.Error(), "property validation failed")
		assert.Contains(t, err.Error(), "maximum",
			"a bound only the grandparent declares must be enforced")
		require.Equal(t, 0, effectivePropertyRows(t, db, projectID, "car-over-bound"),
			"a refused write must leave no object row")
	})

	t.Run("an inherited enum is enforced after coercion", func(t *testing.T) {
		_, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
			Type:       "FixtureCar",
			Key:        effectivePropertyKey("car-bad-enum"),
			Properties: map[string]any{"runtime": 60, "hullClass": "hovercraft"},
		}, nil)
		require.Error(t, err, "the grandparent's enum must gate the write")
		assert.Contains(t, err.Error(), "hullClass")
		require.Equal(t, 0, effectivePropertyRows(t, db, projectID, "car-bad-enum"))
	})

	t.Run("an inherited required property is enforced", func(t *testing.T) {
		_, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
			Type:       "FixtureCar",
			Key:        effectivePropertyKey("car-missing-runtime"),
			Properties: map[string]any{"vin": "WBA3A5C51DF"},
		}, nil)
		require.Error(t, err, "the grandparent's required entry must gate the write")
		assert.Contains(t, err.Error(), "missing required field: runtime")
		require.Equal(t, 0, effectivePropertyRows(t, db, projectID, "car-missing-runtime"))
	})
}

func effectivePropertyKey(k string) *string { return &k }

func effectivePropertyRows(t *testing.T, db bun.IDB, projectID uuid.UUID, key string) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(
		`SELECT count(*) FROM kb.graph_objects WHERE project_id = ? AND key = ? AND supersedes_id IS NULL`,
		projectID, key,
	).Scan(context.Background(), &n))
	return n
}

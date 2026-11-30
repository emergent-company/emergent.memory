package extraction

// Task 6.1 of the object-type-hierarchy change: the extraction schema provider
// and the compiled-types read must report the same parent, ancestors and
// effective property set for every offered type, with the same deterministic
// precedence when two packs declare the same name.
//
// The gate is split by fixture class because the two classes assert different
// things:
//
//   - no collision: the offered sets are identical and, per type, parent,
//     ancestors, effective properties and effective required lists are
//     identical. This is what catches a provider that drops inheritance.
//   - collision: two packs declare the same name, one installed later. The
//     offered names must still be identical, the later-installed pack's
//     definition must win in *both* paths, and every other type's effective
//     set must still agree. This is what catches nondeterministic precedence:
//     before 6.1 the provider merged in physical row order, so a name whose
//     packs were inserted in a different order than they were installed
//     resolved to the other pack's definition than the compiled view used.
//
// Both fixtures also carry a deactivated assignment (active = false) and a
// retired one (active = true, removed_at set): neither may appear on either
// side. The provider already filtered removed_at before 6.1, so this pins the
// halves that must stay equal rather than fixing them — the divergence here is
// order and inheritance, not liveness.
//
// A third fixture covers the pre-#1515 pack shape, where the stored declaration
// set still names the reserved root. Neither read may offer it; the compiled
// read learned that in #1570/#1571, and this one gained it in review.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/uptrace/bun"
)

// parityFixturePack is one seeded pack assignment.
type parityFixturePack struct {
	Name        string
	ObjectTypes string
	// Customizations is the assignment's customizations JSONB ('{}' when empty).
	Customizations string
	Active         bool
	RemovedAt      *time.Time
	InstalledAt    time.Time
}

// parityViews is one read path projected onto a comparable shape. Property
// declarations are canonicalised through agents.PropertyDef — the model the
// extraction read carries — so the comparison is over everything extraction can
// represent. A JSON-Schema key agents.PropertyDef does not model (title,
// pattern, ...) is dropped on both sides symmetrically; comparing it is out of
// scope for this gate (the compiled view keeps the raw declaration, the
// extraction view never sees it).
type parityViews struct {
	parent     map[string]string
	ancestors  map[string][]string
	properties map[string]map[string]string // type → property name → canonical definition
	required   map[string][]string          // type → effective required (set)
	// declaredBy attributes a name to the packs declaring it, in install order.
	// A definition difference on a multi-pack name is reported with this.
	declaredBy map[string][]string
}

// TestSchemaProviderParityNoCollision is the no-collision half of the 6.1 gate.
// Distinct packs declare distinct names, one of them a child of the other, so
// the only difference a correct pair of reads may show is the inherited keys
// the compiled view resolves — and after 6.1 the extraction view resolves them
// too, so the two are identical.
func TestSchemaProviderParityNoCollision(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_schema_parity_no_collision")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Parity No Collision")

	retired := base.Add(3 * time.Hour)
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name:        "creative-base",
		ObjectTypes: `{"CreativeWork":{"description":"creative base","properties":{"headline":{"type":"string"}},"required":["name"]}}`,
		Active:      true,
		InstalledAt: base,
	})
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name:        "media",
		ObjectTypes: `{"Movie":{"parent":"CreativeWork","description":"a film","properties":{"duration":{"type":"integer"}},"required":["name"]}}`,
		Active:      true,
		InstalledAt: base.Add(time.Hour),
	})
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name:        "ghost",
		ObjectTypes: `{"Ghost":{"description":"deactivated assignment"}}`,
		Active:      false,
		InstalledAt: base.Add(2 * time.Hour),
	})
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name:        "retired",
		ObjectTypes: `{"Retired":{"description":"retired assignment"}}`,
		Active:      true,
		RemovedAt:   &retired,
		InstalledAt: retired,
	})

	ext := parityExtraction(t, ctx, db, log, projectID)
	comp := parityCompiled(t, ctx, db, log, projectID)

	parityAssertSameOfferedSet(t, ext, comp)
	parityAssertSameTree(t, ext, comp)
	parityAssertAbsent(t, ext, comp, "Ghost", "Retired")

	// The point of the fixture: inheritance is real, not vacuous. Movie must
	// carry its own duration, its ancestor's headline, and the reserved root's
	// declarations, on both sides.
	for _, key := range []string{"duration", "headline", "url", "identifier", "name"} {
		if _, ok := ext.properties["Movie"][key]; !ok {
			t.Fatalf("extraction Movie effective properties missing %q: %v", key, paritySortedKeys(ext.properties["Movie"]))
		}
	}
	if got := ext.parent["Movie"]; got != "CreativeWork" {
		t.Fatalf("extraction Movie parent = %q, want CreativeWork", got)
	}
	if want := []string{"CreativeWork", "Thing"}; !slices.Equal(ext.ancestors["Movie"], want) {
		t.Fatalf("extraction Movie ancestors = %v, want %v", ext.ancestors["Movie"], want)
	}

	// Use the task-1.6 helper the change names: the compiled set's own
	// declarations resolve to exactly the inherited keys, and no own key is
	// dropped. Every inherited key must then be present in what extraction
	// offers — that is the inherited-key delta the provider used to lose.
	parityAssertParityReportCoversExtraction(t, ctx, db, log, projectID, ext)
}

// TestSchemaProviderParityCollision is the collision half. Two packs declare
// Shared; beta is inserted first but installed later, so physical order and
// install order disagree. The later install must win on both sides.
//
// The task's "only permitted difference is a per-name definition swap
// attributed to its packs" is a statement about the *old* read against the
// *new* one: design D10 defines the gate as comparing offered names and
// effective properties "before and after the ordering change", and an unordered
// merge on this fixture picks alpha because it is physically last. A single
// fixture run cannot execute the old read, so the old-side winner is the
// measured one recorded in this change's PR (run against the unmodified
// provider: Shared resolved to alpha's definition), and this test pins the
// after-side: beta wins in both paths, the swap is attributed to packs
// alpha+beta, and nothing else differs. A re-introduced nondeterministic merge
// therefore fails here rather than being waved through as a "permitted swap" —
// which is what a tolerant comparison would do.
func TestSchemaProviderParityCollision(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_schema_parity_collision")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Parity Collision")

	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name:        "beta",
		ObjectTypes: `{"Shared":{"description":"beta definition","properties":{"beta_only":{"type":"string"}},"required":["name"]}}`,
		Active:      true,
		InstalledAt: base.Add(time.Hour),
	})
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name:        "alpha",
		ObjectTypes: `{"Shared":{"description":"alpha definition","properties":{"alpha_only":{"type":"string"}},"required":["name"]}}`,
		Active:      true,
		InstalledAt: base,
	})

	ext := parityExtraction(t, ctx, db, log, projectID)
	comp := parityCompiled(t, ctx, db, log, projectID)

	parityAssertSameOfferedSet(t, ext, comp)
	parityAssertSameTree(t, ext, comp)

	// Attributable swap: the collided name must be declared by the two packs,
	// in install order, so a failure above can name them and a reader can tell
	// the permitted class from a real difference.
	if packs := ext.declaredBy["Shared"]; !slices.Equal(packs, []string{"alpha", "beta"}) {
		t.Fatalf("Shared declared by packs %v, want [alpha beta] (install order)", packs)
	} else {
		t.Logf("attributed swap on %q: legacy unordered read chose alpha (physically last); ordered read chooses beta — packs %v", "Shared", packs)
	}

	// The winner is the later install (beta), on both sides. This is the
	// assertion an unordered provider merge fails.
	if got := ext.properties["Shared"]; !parityHasKey(got, "beta_only") || parityHasKey(got, "alpha_only") {
		t.Fatalf("extraction Shared resolved from the wrong pack (want beta, packs %v): %v", ext.declaredBy["Shared"], paritySortedKeys(got))
	}
	if got := comp.properties["Shared"]; !parityHasKey(got, "beta_only") || parityHasKey(got, "alpha_only") {
		t.Fatalf("compiled Shared resolved from the wrong pack: %v", paritySortedKeys(got))
	}

	// Spec scenario "Resolution is order-independent": a second read with no
	// intervening write answers the same thing.
	again := parityExtraction(t, ctx, db, log, projectID)
	parityAssertSameTree(t, again, ext)
}

// TestSchemaProviderParityStaleReservedRoot covers the shape a project installed
// before #1515 still carries: the stored pack declares the reserved root beside
// the types below it. A stored pack is not rewritten and the write-time guard
// only refuses new declarations, so this row exists on real projects. The
// compiled read drops the root after resolving (#1570/#1571); this read must do
// the same, or extraction offers a type the compiled view does not — and a
// picker that round-trips the extraction set sends back a name the write path
// refuses.
//
// The array-shaped pack below is the pre-#1515 catalogue form, and Thing
// declares `identifier` itself so the test also proves the drop happens *after*
// the merge: Movie must still inherit that property.
func TestSchemaProviderParityStaleReservedRoot(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_schema_parity_stale_root")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Parity Stale Root")

	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name: "pre-1515",
		ObjectTypes: `[
			{"name":"Thing","properties":{"identifier":{"type":"string"}}},
			{"name":"CreativeWork","parent":"Thing","properties":{"headline":{"type":"string"}}},
			{"name":"Movie","parent":"CreativeWork","properties":{"duration":{"type":"integer"}}},
			{"name":"thing","properties":{}}
		]`,
		Active:      true,
		InstalledAt: base,
	})

	ext := parityExtraction(t, ctx, db, log, projectID)
	comp := parityCompiled(t, ctx, db, log, projectID)

	// The blocker. Before the drop this reported extraction
	// [CreativeWork Movie Thing thing] against compiled [CreativeWork Movie thing].
	parityAssertSameOfferedSet(t, ext, comp)
	parityAssertSameTree(t, ext, comp)
	parityAssertAbsent(t, ext, comp, "Thing")

	// A case variant is a different name and a real project type (design
	// D3/D8), and resolution ran over the declared root before it was dropped:
	// Movie keeps Thing in its chain and inherits the root's own property.
	if _, ok := ext.parent["thing"]; !ok {
		t.Fatalf("%q is a case variant of the root, not the root: it must stay offered", "thing")
	}
	if want := []string{"CreativeWork", "Thing"}; !slices.Equal(ext.ancestors["Movie"], want) {
		t.Fatalf("extraction Movie ancestors = %v, want %v", ext.ancestors["Movie"], want)
	}
	if _, ok := ext.properties["Movie"]["identifier"]; !ok {
		t.Fatalf("extraction Movie lost the declared root's property: %v", paritySortedKeys(ext.properties["Movie"]))
	}
}

// TestGetProjectSchemasDisabledTypesFilterOnlyTheOfferedSet pins the half of
// 6.3's rule this refactor moved into place: an assignment's enabled/disabled
// filter narrows what is *offered*, never the declaration universe the resolver
// walks. Before the refactor the merge skipped a disabled name before recording
// it, so a disabled ancestor contributed nothing to a child that stayed offered;
// now the name is declared (and resolved over) and only the offer is withheld.
//
// It is extraction-only on purpose. The compiled read ignores customizations
// (domain/schemas never reads disabledTypes), so its view of this project is the
// whole pack; a parity comparison here would fail for a reason that is 6.3's to
// settle, not a divergence in this read. 6.3 still owns the rest of the rule —
// enabledTypes, and the union across assignments as a documented contract rather
// than a side effect of this loop.
func TestGetProjectSchemasDisabledTypesFilterOnlyTheOfferedSet(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_schema_disabled_types")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Disabled Types")

	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name: "base-pack",
		ObjectTypes: `{
			"Base":{"description":"ancestor","properties":{"base_only":{"type":"string"}}},
			"Child":{"parent":"Base","description":"child","properties":{"child_only":{"type":"string"}}},
			"Shared":{"description":"base definition","properties":{"shared_v1":{"type":"string"}}}
		}`,
		Customizations: `{"disabledTypes":["Base"]}`,
		Active:         true,
		InstalledAt:    base,
	})
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name: "later-pack",
		ObjectTypes: `{
			"Shared":{"description":"later definition","properties":{"shared_v2":{"type":"string"}}},
			"OnlyLater":{"description":"only this pack contributes it"}
		}`,
		Customizations: `{"disabledTypes":["Shared","OnlyLater"]}`,
		Active:         true,
		InstalledAt:    base.Add(time.Hour),
	})

	got, err := NewMemorySchemaProvider(db, log).GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)

	// The filter still withholds what it names, on the assignment that
	// contributes it: Base comes only from base-pack, which disables it.
	for _, name := range []string{"Base", "OnlyLater"} {
		if _, offered := got.ObjectSchemas[name]; offered {
			t.Fatalf("%q is disabled on the only assignment that contributes it and must not be offered", name)
		}
	}

	// ...but the disabled ancestor stays in the declaration universe: Child is
	// offered and resolves through it.
	child, ok := got.ObjectSchemas["Child"]
	require.True(t, ok, "Child is not disabled and must stay offered")
	if child.Parent != "Base" {
		t.Errorf("Child parent = %q, want Base", child.Parent)
	}
	if want := []string{"Base", schemas.RootTypeName}; !slices.Equal(child.Ancestors, want) {
		t.Errorf("Child ancestors = %v, want %v", child.Ancestors, want)
	}
	if _, ok := child.Properties["base_only"]; !ok {
		t.Errorf("Child lost the disabled ancestor's property: %v", paritySortedKeys(child.Properties))
	}

	// The union rule: Shared is contributed by base-pack (which does not disable
	// it) and by later-pack (which does), so it stays offered, and precedence
	// still picks the later definition.
	shared, ok := got.ObjectSchemas["Shared"]
	require.True(t, ok, "Shared is contributed by an assignment that does not disable it and must stay offered")
	if _, ok := shared.Properties["shared_v2"]; !ok {
		t.Errorf("Shared definition = %v, want later-pack's shared_v2", paritySortedKeys(shared.Properties))
	}
	if _, ok := shared.Properties["shared_v1"]; ok {
		t.Errorf("Shared still carries base-pack's shared_v1 alongside the later definition: %v", paritySortedKeys(shared.Properties))
	}
}

// parityAssertSameOfferedSet fails unless the two paths offer the same names.
func parityAssertSameOfferedSet(t *testing.T, ext, comp *parityViews) {
	t.Helper()
	extNames := paritySortedKeys(ext.parent)
	compNames := paritySortedKeys(comp.parent)
	if !slices.Equal(extNames, compNames) {
		t.Fatalf("offered set differs:\n  extraction: %v\n  compiled:   %v", extNames, compNames)
	}
}

// parityAssertSameTree compares parent, ancestors, effective properties and
// effective required per offered type. Every failure names the type and the
// field, and adds the declaring packs when the name is multi-pack so a caller
// can tell a tolerated shadowing difference from a real one.
func parityAssertSameTree(t *testing.T, ext, comp *parityViews) {
	t.Helper()
	names := paritySortedKeys(ext.parent)
	for _, name := range names {
		attribute := ""
		if packs := ext.declaredBy[name]; len(packs) > 1 {
			attribute = " (declared by packs " + parityJoin(packs) + ")"
		}
		if ext.parent[name] != comp.parent[name] {
			t.Errorf("type %q%s: parent differs — extraction %q, compiled %q", name, attribute, ext.parent[name], comp.parent[name])
		}
		if !slices.Equal(ext.ancestors[name], comp.ancestors[name]) {
			t.Errorf("type %q%s: ancestors differ — extraction %v, compiled %v", name, attribute, ext.ancestors[name], comp.ancestors[name])
		}
		parityAssertSameProperties(t, name, attribute, ext.properties[name], comp.properties[name])
		if !paritySameSet(ext.required[name], comp.required[name]) {
			t.Errorf("type %q%s: effective required differs — extraction %v, compiled %v", name, attribute, ext.required[name], comp.required[name])
		}
	}
}

// parityAssertSameProperties compares the canonical property declarations of
// one type, naming each property that is missing on one side or declared
// differently.
func parityAssertSameProperties(t *testing.T, typeName, attribute string, ext, comp map[string]string) {
	t.Helper()
	for _, key := range paritySortedKeys(ext) {
		other, ok := comp[key]
		if !ok {
			t.Errorf("type %q%s: property %q is offered by extraction but absent from the compiled view", typeName, attribute, key)
			continue
		}
		if other != ext[key] {
			t.Errorf("type %q%s: property %q differs — extraction %s, compiled %s", typeName, attribute, key, ext[key], other)
		}
	}
	for _, key := range paritySortedKeys(comp) {
		if _, ok := ext[key]; !ok {
			t.Errorf("type %q%s: property %q is resolved by the compiled view but absent from what extraction offers", typeName, attribute, key)
		}
	}
}

// parityAssertAbsent fails if any named type is offered by either path.
func parityAssertAbsent(t *testing.T, ext, comp *parityViews, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, ok := ext.parent[name]; ok {
			t.Errorf("extraction still offers %q; it must be filtered", name)
		}
		if _, ok := comp.parent[name]; ok {
			t.Errorf("compiled view still offers %q; it must be filtered", name)
		}
	}
}

// parityAssertParityReportCoversExtraction runs the task-1.6 TypeParityReport
// over the compiled set and asserts, beyond its own contract (no Missing), that
// every key it calls inherited is present in the extraction view's effective
// properties — i.e. the provider inherited exactly what the compiled read did.
func parityAssertParityReportCoversExtraction(t *testing.T, ctx context.Context, db bun.IDB, log *slog.Logger, projectID string, ext *parityViews) {
	t.Helper()
	repo := schemas.NewRepository(db, log)
	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)

	var offered []schemas.ObjectTypeSchema
	for _, ct := range compiled.ObjectTypes {
		if ct.Shadowed || ct.Projected {
			continue
		}
		offered = append(offered, ct)
	}
	report, err := schemas.TypeParityReport(offered)
	require.NoError(t, err)
	for _, diff := range report {
		if len(diff.Missing) > 0 {
			t.Fatalf("TypeParityReport: type %q lost own properties %v — resolution bug", diff.Name, diff.Missing)
		}
		for _, key := range diff.Inherited {
			if _, ok := ext.properties[diff.Name][key]; !ok {
				t.Errorf("type %q: inherited property %q is missing from the extraction view", diff.Name, key)
			}
		}
	}
}

// --- fixture and projection helpers ---

func paritySetup(t *testing.T, name string) (context.Context, bun.IDB, *slog.Logger) {
	t.Helper()
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, name)
	t.Cleanup(tdb.Close)
	return ctx, tdb.GetDB(), slog.New(slog.NewTextHandler(io.Discard, nil))
}

func parityOrg(t *testing.T, ctx context.Context, db bun.IDB) string {
	t.Helper()
	orgID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.orgs (id, name, created_at, updated_at) VALUES (?::uuid, ?, NOW(), NOW())`, orgID, "Parity Org "+orgID).Exec(ctx)
	require.NoError(t, err)
	return orgID
}

func parityProject(t *testing.T, ctx context.Context, db bun.IDB, orgID, name string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at) VALUES (?::uuid, ?, ?::uuid, NOW(), NOW())`, id, name, orgID).Exec(ctx)
	require.NoError(t, err)
	return id
}

func paritySeed(t *testing.T, ctx context.Context, db bun.IDB, projectID string, pack parityFixturePack) {
	t.Helper()
	schemaID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, ?, '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())`, schemaID, pack.Name, pack.ObjectTypes).Exec(ctx)
	require.NoError(t, err)
	customizations := pack.Customizations
	if customizations == "" {
		customizations = "{}"
	}
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, removed_at, installed_at, customizations, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?, ?, ?::jsonb, NOW(), NOW())`,
		uuid.NewString(), projectID, schemaID, pack.Active, pack.RemovedAt, pack.InstalledAt, customizations).Exec(ctx)
	require.NoError(t, err)
}

// parityExtraction reads the provider and projects it onto parityViews.
func parityExtraction(t *testing.T, ctx context.Context, db bun.IDB, log *slog.Logger, projectID string) *parityViews {
	t.Helper()
	got, err := NewMemorySchemaProvider(db, log).GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)

	view := &parityViews{
		parent:     map[string]string{},
		ancestors:  map[string][]string{},
		properties: map[string]map[string]string{},
		required:   map[string][]string{},
		declaredBy: map[string][]string{},
	}
	for name, s := range got.ObjectSchemas {
		view.parent[name] = s.Parent
		view.ancestors[name] = s.Ancestors
		view.required[name] = append([]string(nil), s.Required...)
		canon := make(map[string]string, len(s.Properties))
		for key, def := range s.Properties {
			raw, err := json.Marshal(def)
			require.NoError(t, err)
			canon[key] = string(raw)
		}
		view.properties[name] = canon
	}
	view.declaredBy = parityDeclaredBy(t, ctx, db, projectID)
	return view
}

// parityCompiled reads GetCompiledTypesByProject and projects it onto the same
// shape, excluding the types the provider never offers: shadowed declarations,
// and projected rows (the ancestry scaffolding 6.2 takes out of the offered set
// — not offered by definition, so not part of this comparison).
func parityCompiled(t *testing.T, ctx context.Context, db bun.IDB, log *slog.Logger, projectID string) *parityViews {
	t.Helper()
	compiled, err := schemas.NewRepository(db, log).GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)

	view := &parityViews{
		parent:     map[string]string{},
		ancestors:  map[string][]string{},
		properties: map[string]map[string]string{},
		required:   map[string][]string{},
		declaredBy: map[string][]string{},
	}
	for _, ct := range compiled.ObjectTypes {
		if ct.Shadowed || ct.Projected {
			continue
		}
		view.parent[ct.Name] = ct.Parent
		view.ancestors[ct.Name] = ct.Ancestors
		view.required[ct.Name] = append([]string(nil), ct.ResolvedRequired...)
		var raw map[string]json.RawMessage
		if len(ct.ResolvedProperties) > 0 {
			require.NoError(t, json.Unmarshal(ct.ResolvedProperties, &raw))
		}
		canon := make(map[string]string, len(raw))
		for key, defRaw := range raw {
			var def agents.PropertyDef
			require.NoError(t, json.Unmarshal(defRaw, &def))
			marshalled, err := json.Marshal(def)
			require.NoError(t, err)
			canon[key] = string(marshalled)
		}
		view.properties[ct.Name] = canon
	}
	view.declaredBy = parityDeclaredBy(t, ctx, db, projectID)
	return view
}

// parityDeclaredBy maps each object type name to the names of the live
// assignments that declare it, in install order. A definition difference on a
// multi-pack name is attributed with this list.
func parityDeclaredBy(t *testing.T, ctx context.Context, db bun.IDB, projectID string) map[string][]string {
	t.Helper()
	type row struct {
		Name          string `bun:"name"`
		ObjectSchemas string `bun:"object_type_schemas"`
	}
	var rows []row
	err := db.NewRaw(`
		SELECT gs.name AS name, gs.object_type_schemas::text AS object_type_schemas
		FROM kb.project_schemas ptp
		JOIN kb.graph_schemas gs ON gs.id = ptp.schema_id
		WHERE ptp.project_id = ?::uuid AND ptp.active = true AND ptp.removed_at IS NULL
		ORDER BY ptp.installed_at ASC, ptp.created_at ASC, ptp.id ASC`, projectID).Scan(ctx, &rows)
	require.NoError(t, err)

	out := map[string][]string{}
	for _, r := range rows {
		var types map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.ObjectSchemas), &types); err != nil {
			// A list-shaped pack contributes no named object types this helper
			// can attribute; declaring it as a parse failure would blur the
			// fixture, so skip it.
			continue
		}
		for name := range types {
			out[name] = append(out[name], r.Name)
		}
	}
	return out
}

func parityHasKey(m map[string]string, key string) bool {
	_, ok := m[key]
	return ok
}

func paritySortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func parityJoin(items []string) string {
	out := ""
	for i, item := range items {
		if i > 0 {
			out += ", "
		}
		out += item
	}
	return out
}

func paritySameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, s := range a {
		set[s] = true
	}
	for _, s := range b {
		if !set[s] {
			return false
		}
	}
	return true
}

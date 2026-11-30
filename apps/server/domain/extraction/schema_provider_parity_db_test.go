package extraction

// Task 6.1 of the object-type-hierarchy change: the extraction schema provider
// and the compiled-types read must report the same parent, ancestors and
// effective property set for every offered type, with the same deterministic
// precedence when two packs declare the same name.
//
// These tests drive the production comparison — CheckProjectSchemaParity, the
// function emergent-type-tree -parity and the startup sweep call — rather than a
// parallel one kept for the tests. That is the point of task 6.6: if the rule
// lived in two places, this file could pass against a comparison the CLI never
// runs. The fixtures and the assertions below are the previous gate's; the
// projection and the comparison moved into schema_parity.go unchanged.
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
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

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

	report := parityReport(t, ctx, db, log, projectID)

	parityAssertClean(t, report)
	parityAssertAbsent(t, report, "Ghost", "Retired")

	// The point of the fixture: inheritance is real, not vacuous. Movie must
	// carry its own duration, its ancestor's headline, and the reserved root's
	// declarations, on both sides.
	for _, key := range []string{"duration", "headline", "url", "identifier", "name"} {
		if _, ok := report.Extraction.Properties["Movie"][key]; !ok {
			t.Fatalf("extraction Movie effective properties missing %q: %v", key, paritySortedKeys(report.Extraction.Properties["Movie"]))
		}
	}
	if got := report.Extraction.Parent["Movie"]; got != "CreativeWork" {
		t.Fatalf("extraction Movie parent = %q, want CreativeWork", got)
	}
	if want := []string{"CreativeWork", "Thing"}; !slices.Equal(report.Extraction.Ancestors["Movie"], want) {
		t.Fatalf("extraction Movie ancestors = %v, want %v", report.Extraction.Ancestors["Movie"], want)
	}

	// Use the task-1.6 helper the change names: the compiled set's own
	// declarations resolve to exactly the inherited keys, and no own key is
	// dropped. Every inherited key must then be present in what extraction
	// offers — that is the inherited-key delta the provider used to lose.
	parityAssertTypeParityCoversExtraction(t, report)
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

	report := parityReport(t, ctx, db, log, projectID)

	parityAssertClean(t, report)

	// Attributable swap: the collided name must be declared by the two packs,
	// in install order, so a failure above can name them and a reader can tell
	// the permitted class from a real difference.
	if packs := report.DeclaredBy["Shared"]; !slices.Equal(packs, []string{"alpha", "beta"}) {
		t.Fatalf("Shared declared by packs %v, want [alpha beta] (install order)", packs)
	} else {
		t.Logf("attributed swap on %q: legacy unordered read chose alpha (physically last); ordered read chooses beta — packs %v", "Shared", packs)
	}

	// The winner is the later install (beta), on both sides. This is the
	// assertion an unordered provider merge fails.
	if got := report.Extraction.Properties["Shared"]; !parityHasKey(got, "beta_only") || parityHasKey(got, "alpha_only") {
		t.Fatalf("extraction Shared resolved from the wrong pack (want beta, packs %v): %v", report.DeclaredBy["Shared"], paritySortedKeys(got))
	}
	if got := report.Compiled.Properties["Shared"]; !parityHasKey(got, "beta_only") || parityHasKey(got, "alpha_only") {
		t.Fatalf("compiled Shared resolved from the wrong pack: %v", paritySortedKeys(got))
	}

	// Spec scenario "Resolution is order-independent": a second run with no
	// intervening write answers the same thing, and still finds nothing.
	again := parityReport(t, ctx, db, log, projectID)
	parityAssertClean(t, again)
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

	report := parityReport(t, ctx, db, log, projectID)

	// The blocker. Before the drop this reported extraction
	// [CreativeWork Movie Thing thing] against compiled [CreativeWork Movie thing].
	parityAssertClean(t, report)
	parityAssertAbsent(t, report, "Thing")

	// A case variant is a different name and a real project type (design
	// D3/D8), and resolution ran over the declared root before it was dropped:
	// Movie keeps Thing in its chain and inherits the root's own property.
	if _, ok := report.Extraction.Parent["thing"]; !ok {
		t.Fatalf("%q is a case variant of the root, not the root: it must stay offered", "thing")
	}
	if want := []string{"CreativeWork", "Thing"}; !slices.Equal(report.Extraction.Ancestors["Movie"], want) {
		t.Fatalf("extraction Movie ancestors = %v, want %v", report.Extraction.Ancestors["Movie"], want)
	}
	if _, ok := report.Extraction.Properties["Movie"]["identifier"]; !ok {
		t.Fatalf("extraction Movie lost the declared root's property: %v", paritySortedKeys(report.Extraction.Properties["Movie"]))
	}
}

// TestCheckProjectSchemaParitySeededProjectIsClean exercises the wiring, not
// just the comparator: a project seeded through the ordinary pack tables is read
// clean by the exact function the CLI and the startup sweep run, with both reads
// succeeding and no TypeParityReport Missing entry.
func TestCheckProjectSchemaParitySeededProjectIsClean(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_schema_parity_clean")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Parity Clean")

	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name: "base-pack",
		ObjectTypes: `{
			"CreativeWork":{"description":"base","properties":{"headline":{"type":"string"}}},
			"Movie":{"parent":"CreativeWork","description":"film","properties":{"duration":{"type":"integer"}},"required":["name"]}
		}`,
		Active:      true,
		InstalledAt: base,
	})

	report, err := CheckProjectSchemaParity(ctx, db, log, projectID)
	require.NoError(t, err)
	require.True(t, report.Verified(), "extraction=%v compiled=%v", report.ExtractionErr, report.CompiledErr)
	require.False(t, report.Differs(), "a seeded, internally consistent project must be clean")
	require.Empty(t, report.OfferedDiff)
	require.Empty(t, report.MissingTypeDiffs())
}

// TestRunSchemaParitySweepCleanProject drives the startup sweep over the one
// project this throwaway database holds. It exercises the wiring the hook uses —
// list live projects, run the production check per project, aggregate — rather
// than only the per-project comparison.
func TestRunSchemaParitySweepCleanProject(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_schema_parity_sweep")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Parity Sweep")

	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name:        "base-pack",
		ObjectTypes: `{"Movie":{"description":"film","properties":{"duration":{"type":"integer"}}}}`,
		Active:      true,
		InstalledAt: base,
	})

	result := RunSchemaParitySweep(ctx, db, log)
	require.Equal(t, 1, result.Checked, "the sweep must check the one live project")
	require.Equal(t, 0, result.Differing)
	require.Equal(t, 0, result.Unverified)
}

// TestCheckProjectSchemaParityIgnoresTheEnableDisableAxis pins the exemption the
// gate needs for a project that legitimately turned a type off.
//
// A per-assignment customizations enabledTypes/disabledTypes entry and a live
// registry row with enabled = false both withhold a name from what extraction is
// offered, but the compiled read does not model either: it never reads
// customizations and ObjectTypeSchema has no enabled field. Comparing the
// filtered offer against the unfiltered compiled set made the gate report a
// supported configuration — a first-class UI action — as a divergence on every
// CLI run and every startup sweep.
//
// The exemption is the axis, not the type: both views must still carry the
// disabled names, so their parent, ancestors and effective properties are
// compared and a real divergence on one still fails. `Base` is disabled on the
// assignment while its child `Child` is not, so the fixture also proves the
// resolution half in the parity read: the enabled child is offered and still
// inherits the disabled ancestor's property, in both views. (The public read's
// half of that rule — a disabled ancestor is withheld while its child stays
// offered — is pinned by TestGetProjectSchemasDisabledTypesFilterOnlyTheOfferedSet.)
func TestCheckProjectSchemaParityIgnoresTheEnableDisableAxis(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_schema_parity_disabled_axis")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Parity Disabled Axis")

	basePackID := paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name: "base-pack",
		ObjectTypes: `{
			"Base":{"description":"ancestor","properties":{"base_only":{"type":"string"}}},
			"Child":{"parent":"Base","description":"child","properties":{"child_only":{"type":"string"}}},
			"RegistryDisabled":{"description":"turned off in the registry","properties":{"registry_only":{"type":"string"}}},
			"AssignmentDisabled":{"description":"turned off on the assignment","properties":{"assignment_only":{"type":"string"}}}
		}`,
		Customizations: `{"disabledTypes":["AssignmentDisabled","Base"]}`,
		Active:         true,
		InstalledAt:    base,
	})
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name: "enabled-list-pack",
		ObjectTypes: `{
			"EnabledListOnly":{"description":"in the allowlist"},
			"LeftOut":{"description":"not in the allowlist","properties":{"left_out_only":{"type":"string"}}}
		}`,
		Customizations: `{"enabledTypes":["EnabledListOnly"]}`,
		Active:         true,
		InstalledAt:    base.Add(time.Hour),
	})
	// The Schema page's enable toggle writes this row (#1586).
	parityDisableRegistryType(t, ctx, db, projectID, basePackID, "RegistryDisabled")

	before := testutil.ToFloat64(schemaParityDiffsTotal.WithLabelValues(OfferedDiffKindSet))

	report, err := CheckProjectSchemaParity(ctx, db, log, projectID)
	require.NoError(t, err)
	require.True(t, report.Verified(), "extraction=%v compiled=%v", report.ExtractionErr, report.CompiledErr)
	require.False(t, report.Differs(), "a type the project disabled is not a divergence: %v", offeredDiffStrings(report.OfferedDiff))
	require.Empty(t, report.OfferedDiff)
	require.Empty(t, report.MissingTypeDiffs())

	// The exemption is the axis and not the type: the disabled names are still
	// in both views, so a real difference on one is still compared.
	for _, name := range []string{"Base", "RegistryDisabled", "AssignmentDisabled", "LeftOut"} {
		require.Contains(t, report.Extraction.Parent, name, "extraction view must still carry %q", name)
		require.Contains(t, report.Compiled.Parent, name, "compiled view must still carry %q", name)
	}

	// The disabled ancestor stays in the resolution universe: the enabled Child
	// is offered and inherits Base's property on both sides.
	require.Equal(t, "Base", report.Extraction.Parent["Child"])
	require.Contains(t, report.Extraction.Properties["Child"], "base_only",
		"extraction must resolve the disabled ancestor's property into its child")
	require.Contains(t, report.Compiled.Properties["Child"], "base_only",
		"compiled must resolve the disabled ancestor's property into its child")

	// The startup sweep must not turn this supported configuration into a metric
	// increment either.
	result := RunSchemaParitySweep(ctx, db, log)
	require.Equal(t, 1, result.Checked)
	require.Equal(t, 0, result.Differing)
	require.Equal(t, 0, result.Unverified)
	require.Equal(t, before, testutil.ToFloat64(schemaParityDiffsTotal.WithLabelValues(OfferedDiffKindSet)),
		"a disabled type must not increment extraction_schema_parity_differences_total")
	require.Equal(t, float64(0), testutil.ToFloat64(schemaParityDifferingProjects))
}

// TestCheckProjectSchemaParityReportsAChangedOfferedSet is the fixture task 6.6
// names: one project's offered set really changes between the two reads, and the
// production check — not only the pure comparator — has to report it. It exercises
// the assembly line in CheckProjectSchemaParity that decides a differing pair of
// views is a difference (schema_parity.go), which the clean fixtures above never
// reach.
//
// The one-sided source is a project-authored registry type: extraction offers it
// after #1588 (projectAuthoredTypes), and the compiled read has no authored-type
// path, so the offered sets differ. That is a genuine product difference rather
// than one of the exempt axes, and the compiled read missing authored types is
// tracked separately (#1645). The fixture asserts the report names the project
// and the type; a property difference would carry Field, and the pure comparator
// test covers that case.
func TestCheckProjectSchemaParityReportsAChangedOfferedSet(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_schema_parity_divergent")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Parity Divergent")

	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name:        "base-pack",
		ObjectTypes: `{"Movie":{"description":"film","properties":{"duration":{"type":"integer"}}}}`,
		Active:      true,
		InstalledAt: base,
	})
	parityAuthoredType(t, ctx, db, projectID, "Lighthouse", "Thing",
		`{"type":"object","properties":{"height":{"type":"number"}}}`)

	before := testutil.ToFloat64(schemaParityDiffsTotal.WithLabelValues(OfferedDiffKindSet))

	report, err := CheckProjectSchemaParity(ctx, db, log, projectID)
	require.NoError(t, err)
	require.True(t, report.Verified(), "extraction=%v compiled=%v", report.ExtractionErr, report.CompiledErr)
	require.True(t, report.Differs(), "an offered-set difference must not read as clean")
	require.Equal(t, projectID, report.ProjectID)

	require.Contains(t, report.Extraction.Parent, "Lighthouse", "extraction offers the project-authored type")
	require.NotContains(t, report.Compiled.Parent, "Lighthouse", "the compiled view has no authored-type path")

	var found *OfferedDiff
	for i := range report.OfferedDiff {
		diff := report.OfferedDiff[i]
		if diff.Name == "Lighthouse" && diff.Kind == OfferedDiffKindSet && diff.Side == ParitySideExtraction {
			found = &report.OfferedDiff[i]
			break
		}
	}
	require.NotNil(t, found, "the report must name the type and the side: %v", offeredDiffStrings(report.OfferedDiff))
	require.Contains(t, found.String(), "Lighthouse")

	// The sweep reports it and increments the metric the alerting keys on.
	result := RunSchemaParitySweep(ctx, db, log)
	require.Equal(t, 1, result.Checked)
	require.Equal(t, 1, result.Differing)
	require.Equal(t, 0, result.Unverified)
	require.Greater(t, testutil.ToFloat64(schemaParityDiffsTotal.WithLabelValues(OfferedDiffKindSet)), before)
	require.Equal(t, float64(1), testutil.ToFloat64(schemaParityDifferingProjects))
}

// offeredDiffStrings renders differences for a failure message.
func offeredDiffStrings(diffs []OfferedDiff) []string {
	out := make([]string, 0, len(diffs))
	for _, diff := range diffs {
		out = append(out, diff.String())
	}
	return out
}

// TestGetProjectSchemasDisabledTypesFilterOnlyTheOfferedSet pins the half of
// 6.3's rule this refactor moved into place: an assignment's enabled/disabled
// filter narrows what is *offered*, never the declaration universe the resolver
// walks. Before the refactor the merge skipped a disabled name before recording
// it, so a disabled ancestor contributed nothing to a child that stayed offered;
// now the name is declared (and resolved over) and only the offer is withheld.
//
// It reads the public GetProjectSchemas, which applies the filter; the parity
// gate deliberately does not (schemaReadOptions.includeDisabled), because the
// compiled read ignores customizations entirely. That exemption is pinned by
// TestCheckProjectSchemaParityIgnoresTheEnableDisableAxis. 6.3 still owns the
// rest of the rule — enabledTypes, and the union across assignments as a
// documented contract rather than a side effect of this loop.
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

// parityReport runs the production check the CLI and the startup sweep run.
func parityReport(t *testing.T, ctx context.Context, db bun.IDB, log *slog.Logger, projectID string) ProjectParityReport {
	t.Helper()
	report, err := CheckProjectSchemaParity(ctx, db, log, projectID)
	require.NoError(t, err)
	require.True(t, report.Verified(), "both reads must succeed: extraction=%v compiled=%v", report.ExtractionErr, report.CompiledErr)
	return report
}

// parityAssertClean fails unless the report found neither an offered-set
// difference nor a Missing entry, naming every difference it did find.
func parityAssertClean(t *testing.T, report ProjectParityReport) {
	t.Helper()
	for _, diff := range report.OfferedDiff {
		t.Errorf("offered-set divergence: %s", diff.String())
	}
	for _, diff := range report.MissingTypeDiffs() {
		t.Errorf("type %q lost own properties %v — resolution bug", diff.Name, diff.Missing)
	}
}

// parityAssertAbsent fails if any named type is offered by either path.
func parityAssertAbsent(t *testing.T, report ProjectParityReport, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, ok := report.Extraction.Parent[name]; ok {
			t.Errorf("extraction still offers %q; it must be filtered", name)
		}
		if _, ok := report.Compiled.Parent[name]; ok {
			t.Errorf("compiled view still offers %q; it must be filtered", name)
		}
	}
}

// parityAssertTypeParityCoversExtraction asserts, beyond the own-vs-resolved
// report's own contract (no Missing), that every key it calls inherited is
// present in the extraction view's effective properties — i.e. the provider
// inherited exactly what the compiled read did.
func parityAssertTypeParityCoversExtraction(t *testing.T, report ProjectParityReport) {
	t.Helper()
	for _, diff := range report.TypeDiffs {
		if len(diff.Missing) > 0 {
			t.Fatalf("TypeParityReport: type %q lost own properties %v — resolution bug", diff.Name, diff.Missing)
		}
		for _, key := range diff.Inherited {
			if _, ok := report.Extraction.Properties[diff.Name][key]; !ok {
				t.Errorf("type %q: inherited property %q is missing from the extraction view", diff.Name, key)
			}
		}
	}
}

// --- fixture helpers ---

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

// paritySeed writes one pack and its assignment, returning the pack id so a
// test can also write the registry rows an install materialises.
func paritySeed(t *testing.T, ctx context.Context, db bun.IDB, projectID string, pack parityFixturePack) string {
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
	return schemaID
}

// parityDisableRegistryType writes the live registry row that turns a
// pack-declared type off, the way the Schema page's enable toggle does (#1586).
// It is the registry half of the enable/disable axis the parity gate ignores.
func parityDisableRegistryType(t *testing.T, ctx context.Context, db bun.IDB, projectID, schemaID, typeName string) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_id, schema_version, json_schema, enabled, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?, 'template', ?::uuid, 1, '{"type":"object"}'::jsonb, false, NOW(), NOW())`,
		uuid.NewString(), projectID, typeName, schemaID).Exec(ctx)
	require.NoError(t, err)
}

// parityAuthoredType writes a project-authored registry row: source 'custom',
// no schema_id, a real parent and JSON Schema. This is the row the registry
// create path writes (schemaregistry.Repository.CreateType).
func parityAuthoredType(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName, parent, jsonSchema string) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_id, schema_version, json_schema, parent_type, enabled, projected, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?, 'custom', NULL, 1, ?::jsonb, ?, true, false, NOW(), NOW())`,
		uuid.NewString(), projectID, typeName, jsonSchema, parent).Exec(ctx)
	require.NoError(t, err)
}

func parityHasKey(m map[string]string, key string) bool {
	_, ok := m[key]
	return ok
}

package discoveryjobs

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/extraction"
)

// plainDefs renders object definitions with no parent and no properties for the
// names the caller supplies.
func plainDefs(names []string) JSONMap {
	defs := make(JSONMap, len(names))
	for _, name := range names {
		defs[name] = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return defs
}

// TestMaybeAutoApplyAccepts71TypesOnTheDefaultBudget is plan task 4.5's gate
// half, kept at the task's literal 71 so the verification it names stays
// reproducible. 71 is a date-stamped figure, not the shipped size: it was the
// catalogue's object-type count when the task was written (36d4c6ef,
// 2026-11-28), and a run converging onto that many types must not be declined
// on the default budget.
//
// The names here are project-local, so under the rule that ships now (#1548)
// each of them does consume the budget: this pins that 71 types beyond the
// catalogue fit the default of 200. The catalogue-sized case — where nothing
// consumes the budget — is TestMaybeAutoApplyAcceptsTheShippedCatalogueAtAnyBudget.
//
// The apply is the first one (no installed discovered pack), so the per-run
// new-type cap does not apply. The budget is the shipped default —
// fakePolicyReader carries pipeline.DefaultPolicy(ModeAuto), the policy a project
// that never saved one resolves to — and the test asserts the outcome rather than
// the number, so it fails the way the gate fails.
//
// Mutation that fails it: restore the old default (pipeline.suggest()
// discovery.max_total_types 200 -> 40, the value it had when the policy was
// introduced and until #1260 raised it). The gate then counts 71 project-local
// types against 40, declines, reader.bumped stays 0, the pack stays pending and
// the job report records applied:false with "would exceed max_total_types".
func TestMaybeAutoApplyAccepts71TypesOnTheDefaultBudget(t *testing.T) {
	h := newTreeHarness(t, "autoapply_71_types")

	const acceptedCount = 71
	names := make([]string, 0, acceptedCount)
	for i := range acceptedCount {
		names = append(names, fmt.Sprintf("DiscoveredType%02d", i))
	}
	require.Len(t, names, acceptedCount)

	packID := h.pendingPack(t, plainDefs(names))
	h.apply(t, packID, names...)

	require.Equal(t, 1, h.reader.bumped,
		"a 71-type accepted set must apply on the default budget and bump the generation once")
	require.Equal(t, 1, h.assignmentCount(t, packID), "the pack must be installed")
	require.False(t, h.packPending(t, packID), "the applied pack must leave pending review")

	autoApplied, report := h.jobReport(t)
	require.True(t, autoApplied, "the decision must be recorded")
	require.Equal(t, true, report["applied"], "a 71-type set must not be declined on the default budget")
	require.NotContains(t, report, "declined", "no decline reason may be recorded")
}

// TestMaybeAutoApplyAcceptsTheShippedCatalogueAtAnyBudget is task 4.5's
// catalogue-sized half under the rule that ships now (#1548): the accepted-type
// budget counts only types the catalogue does not declare, so a run converging
// onto the whole catalogue is admitted at any budget value. The budget here is 0
// — the strongest honest form, and legal (Validate admits 0): any catalogue type
// counted at all turns 0 > 0 into a decline, so the test fails if even one name
// is charged, where a budget of 1 would still let exactly one slip through.
//
// The set is derived from catalog.Load() so a catalogue batch moves it instead of
// decaying the test; the reserved root is excluded because it is implicit and may
// not be declared (design D3), and a name the gate itself rejects is filtered the
// same way a discovered one is. newTreeHarness wires the catalogue the way
// production does, so this exercises the real gate rather than its fallback.
//
// Mutations that fail it: (a) drop the catalogue wiring from newTreeHarness — the
// gate falls back to counting every accepted type, sees the whole catalogue
// against a budget of 0 and declines; (b) restore the pre-#1548 comparison
// len(accepted) > budget, which sees the same count.
func TestMaybeAutoApplyAcceptsTheShippedCatalogueAtAnyBudget(t *testing.T) {
	cat, err := catalog.Load()
	require.NoError(t, err)

	h := newTreeHarness(t, "autoapply_catalogue_any_budget")

	names := make([]string, 0, len(cat.Types))
	for _, ty := range cat.Types {
		if strings.EqualFold(ty.Name, catalog.RootTypeName) {
			continue
		}
		if !validTypeName(ty.Name) || extraction.IsRelationshipObjectType(ty.Name) {
			t.Logf("catalogue type %q is not installable by the gate and is excluded", ty.Name)
			continue
		}
		names = append(names, ty.Name)
	}
	require.NotEmpty(t, names, "the shipped catalogue must yield installable object types")

	// Any budget: a catalogue type must be free, so not even one may be counted.
	h.reader.pol.Discovery.MaxTotalTypes = 0

	packID := h.pendingPack(t, plainDefs(names))
	h.apply(t, packID, names...)

	require.Equal(t, 1, h.reader.bumped,
		"the shipped catalogue must apply at a budget of 0 and bump the generation once")
	require.Equal(t, 1, h.assignmentCount(t, packID), "the pack must be installed")
	require.False(t, h.packPending(t, packID), "the applied pack must leave pending review")

	autoApplied, report := h.jobReport(t)
	require.True(t, autoApplied, "the decision must be recorded")
	require.Equal(t, true, report["applied"], "the shipped catalogue must not be declined at any budget")
	require.NotContains(t, report, "declined", "no decline reason may be recorded")

	accepted, ok := report["accepted"].([]any)
	require.True(t, ok, "the report must name the accepted set")
	require.Len(t, accepted, len(names), "every installable catalogue type must be accepted")
}

// TestMaybeAutoApplyBudgetsTypesBeyondTheCatalogue is the other half of the
// shipped rule: a type the catalogue does not declare does consume the budget.
// Three project-local types are declined at a budget of 2 and admitted at 3,
// with the catalogue wired in both cases, so the rule cannot be satisfied by
// counting nothing. Both applies are first applies, so the per-run new-type cap
// is not what declines the smaller budget.
//
// Mutation that fails it: make the gate ignore the accepted-type budget (e.g.
// return false from exceedsTypeBudget) — the budget-2 project then installs
// instead of declining, reader.bumped 0 -> 1.
func TestMaybeAutoApplyBudgetsTypesBeyondTheCatalogue(t *testing.T) {
	local := []string{"ProjectLocalOne", "ProjectLocalTwo", "ProjectLocalThree"}

	over := newTreeHarness(t, "autoapply_local_over_budget")
	over.reader.pol.Discovery.MaxTotalTypes = len(local) - 1
	overPack := over.pendingPack(t, plainDefs(local))
	over.apply(t, overPack, local...)

	require.Zero(t, over.reader.bumped, "a project-local set over the budget must not install")
	require.Equal(t, 0, over.assignmentCount(t, overPack), "the declined pack must not be installed")
	require.True(t, over.packPending(t, overPack), "the declined pack must stay in review")

	autoApplied, report := over.jobReport(t)
	require.True(t, autoApplied, "the decline must be recorded")
	require.Equal(t, false, report["applied"])
	declined, _ := report["declined"].(string)
	require.Contains(t, declined, "max_total_types", "the decline must be the accepted-type budget")

	atBudget := newTreeHarness(t, "autoapply_local_at_budget")
	atBudget.reader.pol.Discovery.MaxTotalTypes = len(local)
	atPack := atBudget.pendingPack(t, plainDefs(local))
	atBudget.apply(t, atPack, local...)

	require.Equal(t, 1, atBudget.reader.bumped,
		"the same project-local set at exactly the budget must install")
	require.Equal(t, 1, atBudget.assignmentCount(t, atPack), "the admitted pack must be installed")
	require.False(t, atBudget.packPending(t, atPack), "the applied pack must leave pending review")
}

// TestProjectedAncestorsDoNotConsumeTheNewTypeBudget is plan task 4.5's other
// gate half: the per-run new-type budget is measured against the run's requested
// types, not the catalogue ancestors the install projects so their parents
// resolve. Two of the three declare a catalogue parent the project does not hold
// (FixtureLeafA -> TechArticle, FixtureLeafB -> MedicalEntity); FixtureLeafC
// declares the reserved root, which is never projected. The install therefore
// projects those two declared parents and the catalogue chain above them, so with
// a budget of exactly the requested-set size, any ancestor charged to the budget
// declines the run.
//
// The requested types are fixture names, not catalogue ones: a batch can
// re-anchor a catalogue type (#1435), and nothing here depends on the name being
// in the shipped vocabulary. The declared parents are catalogue names on purpose
// — that is what makes them projectable, since PreparePackTypeTree reads the
// shipped catalogue itself — and the assertion is containment of the declared
// parents rather than a hard-coded closure, so a re-anchored chain keeps the
// test meaningful.
//
// Mutation that fails it: charge the declared parents to newTypes — read the
// pending pack and append each accepted type's parent (when the project does not
// hold it) before the new-type gate. The budget then sees 3 requested + 3
// declared parents against a budget of 3, declines the run, reader.bumped stays
// at the bootstrap's 1, the second pack is not installed and the report records
// applied:false. (Appending catalog.Project(cat, accepted).Projected instead does
// NOT fail it: the fixture leaves are not catalogue names, so nothing projects.)
func TestProjectedAncestorsDoNotConsumeTheNewTypeBudget(t *testing.T) {
	h := newTreeHarness(t, "autoapply_ancestor_budget")

	// The budget only applies to an incremental apply, so bootstrap one pack
	// first (a first apply is exempt by design).
	bootstrap := h.pendingPack(t, JSONMap{
		"Note": map[string]any{"type": "object", "properties": map[string]any{}},
	})
	h.apply(t, bootstrap, "Note")
	require.Equal(t, 1, h.reader.bumped, "the bootstrap apply must install")

	// Exactly the requested-set size: 3 requested types fit, and every projected
	// ancestor the install adds would take the count to 4 or more, so the value
	// excludes any ancestor being charged to the budget at all.
	h.reader.pol.Apply.MaxNewTypesPerRun = 3

	requested := []string{"FixtureLeafA", "FixtureLeafB", "FixtureLeafC"}
	packID := h.pendingPack(t, JSONMap{
		// Two catalogue parents that are not the implicit root, so each leaf's
		// chain projects at least one ancestor; Thing is the root and is never
		// projected (design D3).
		"FixtureLeafA": map[string]any{"type": "object", "parent": "TechArticle", "properties": map[string]any{}},
		"FixtureLeafB": map[string]any{"type": "object", "parent": "MedicalEntity", "properties": map[string]any{}},
		"FixtureLeafC": map[string]any{"type": "object", "parent": "Thing", "properties": map[string]any{}},
	})
	h.apply(t, packID, requested...)

	require.Equal(t, 2, h.reader.bumped,
		"a budget of 3 must admit 3 requested new types, so only a projected ancestor charged to it can decline the run")
	require.Equal(t, 1, h.assignmentCount(t, packID), "the extend pack must be installed")
	require.False(t, h.packPending(t, packID), "the applied pack must leave pending review")

	autoApplied, report := h.jobReport(t)
	require.True(t, autoApplied)
	require.Equal(t, true, report["applied"], "projected ancestors must not decline the run")
	require.NotContains(t, report, "declined")

	newTypes, ok := report["new_types"].([]any)
	require.True(t, ok, "the report must name the new types")
	require.ElementsMatch(t, []any{"FixtureLeafA", "FixtureLeafB", "FixtureLeafC"}, newTypes,
		"new_types is the requested set; the projected ancestors are not new types")

	projected, ok := report["projected_types"].([]any)
	require.True(t, ok, "the apply must report the ancestors it projected")
	require.Subset(t, projected, []any{"TechArticle", "MedicalEntity"},
		"the declared catalogue parents must be projected; the chain above them may grow without changing this assertion")
	for _, name := range requested {
		require.NotContains(t, projected, name, "a requested type is installed, never projected")
	}

	// The projected ancestors are registry rows, not pack declarations: they
	// exist to resolve the requested types' edges, and a pack-declared type is
	// never marked projected (schemas.ObjectTypeSchema.Projected, design D3/D5).
	rows := h.registryRows(t)
	for _, ancestor := range projected {
		name, _ := ancestor.(string)
		row, ok := rows[name]
		require.True(t, ok, "%s must be materialised as a registry row", name)
		require.True(t, row.Projected, "%s is a projected ancestor, not an installed type", name)
		require.Equal(t, "catalog", row.Source)
	}
	// The requested types are installed, not projected.
	for _, name := range requested {
		row, ok := rows[name]
		require.True(t, ok, "%s must be registered", name)
		require.False(t, row.Projected, "a requested type is never projected")
	}
}

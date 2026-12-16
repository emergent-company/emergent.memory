package blueprints

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
)

func TestCatalogInstalledTypes(t *testing.T) {
	compiled := &schemas.CompiledTypesResponse{
		ObjectTypes: []schemas.ObjectTypeSchema{
			{Name: "Movie", SchemaName: "schemaorg-catalog"},
			{Name: "Person", SchemaName: "schemaorg-catalog"},
			{Name: "Task", SchemaName: "task-board"},
			{Name: "Movie", SchemaName: "other-pack"},
		},
	}
	require.Equal(t, []string{"Movie", "Person"}, catalogInstalledTypes(compiled, "schemaorg-catalog"))
	require.Nil(t, catalogInstalledTypes(nil, "schemaorg-catalog"))
	require.Nil(t, catalogInstalledTypes(compiled, ""))
}

func TestPlanCatalogUnion(t *testing.T) {
	cases := []struct {
		name      string
		installed []string
		requested []string
		replace   bool
		wantUnion []string
		wantDrop  []string
	}{
		{"additive adds", []string{"Movie"}, []string{"Person"}, false, []string{"Movie", "Person"}, nil},
		{"additive dedupes", []string{"Movie"}, []string{"Movie", "Person"}, false, []string{"Movie", "Person"}, nil},
		{"replace drops omitted", []string{"Movie", "Person"}, []string{"Movie"}, true, []string{"Movie"}, []string{"Person"}},
		{"replace dedupes request", []string{"Movie", "Person"}, []string{"Movie", "Movie"}, true, []string{"Movie"}, []string{"Person"}},
		{"replace empty request drops all", []string{"Movie", "Person"}, nil, true, []string{}, []string{"Movie", "Person"}},
		{"fresh additive", nil, []string{"Movie"}, false, []string{"Movie"}, nil},
	}
	for _, c := range cases {
		union, removed := planCatalogUnion(c.installed, c.requested, c.replace)
		require.Equal(t, c.wantUnion, union, "%s: union", c.name)
		require.Equal(t, c.wantDrop, removed, "%s: removed", c.name)
	}
}

// TestCatalogRemovedTypes pins the reporting subtraction without a database:
// planCatalogUnion's raw drop set is narrowed to what the new pack stops
// declaring, and the reserved root is never removed.
//
// The two "survives" cases are why the rule is not "subtract the projection":
// only a name the projection dropped may be removed. The root case feeds a
// projection that does not carry the root at all, so the explicit keep — not a
// Projected/root inclusion — is what makes it pass.
func TestCatalogRemovedTypes(t *testing.T) {
	cases := []struct {
		name string
		raw  []string
		proj catalog.Projection
		want []string
	}{
		{
			name: "a re-declared ancestor survives",
			raw:  []string{"CreativeWork"},
			proj: catalog.Projection{Types: []catalog.Type{{Name: "Thing"}, {Name: "CreativeWork"}, {Name: "Movie"}}},
			want: []string{},
		},
		{
			name: "a genuinely dropped type and its dropped ancestor are kept",
			raw:  []string{"CreativeWork", "Movie"},
			proj: catalog.Projection{Types: []catalog.Type{{Name: "Thing"}, {Name: "Person"}}},
			want: []string{"CreativeWork", "Movie"},
		},
		{
			name: "the reserved root is never removed, even when the projection lacks it",
			raw:  []string{catalog.RootTypeName},
			proj: catalog.Projection{Types: []catalog.Type{{Name: "Person"}}},
			want: []string{},
		},
		{
			name: "nothing dropped stays nil",
			raw:  nil,
			proj: catalog.Projection{Types: []catalog.Type{{Name: "Thing"}}},
			want: nil,
		},
	}
	for _, c := range cases {
		require.Equal(t, c.want, catalogRemovedTypes(c.raw, c.proj), c.name)
	}
}

func TestDescribeCatalogInstall(t *testing.T) {
	proj := catalog.Projection{
		Types:         []catalog.Type{{Name: "Movie"}},
		Relationships: []catalog.Relationship{{Name: "directed_by", SourceType: "Movie", TargetType: "Person"}},
		Deferred:      []catalog.Relationship{{Name: "produced_by", SourceType: "Movie", TargetType: "Organization"}},
		Unknown:       []string{"Nope"},
		Problems:      []string{"bad edge"},
	}
	res := describeCatalogInstall("pack-1", true, proj, nil, nil, []string{"OldType"})
	require.Equal(t, "pack-1", res.PackID)
	require.True(t, res.Created)
	require.Equal(t, []string{"Movie"}, res.Types)
	require.Empty(t, res.ProjectedTypes, "no ancestor was projected")
	require.Equal(t, []string{"directed_by(Movie->Person)"}, res.Relationships)
	require.Equal(t, []string{"produced_by(Movie->Organization)"}, res.Deferred)
	require.Equal(t, []string{"OldType"}, res.Removed)
	require.Equal(t, []string{"Nope"}, res.Unknown)
	require.Equal(t, []string{"bad edge"}, res.Problems)
}

// TestDescribeCatalogInstallSeparatesProjectionsAndRefusals pins the reporting
// rules the endpoint-gated closure made necessary: an ancestor this install
// newly materialised is reported under ProjectedTypes and never under Types, the
// reserved root is reported under neither (it has no row, design D3), and a name
// the registry refused to write is reported under neither.
//
// Each refused case intersects a name the projection carries, so an assertion
// fails if the refused subtraction is dropped.
//
// A requested name can never reach SkippedTypes through InstallCatalog:
// catalogTypeConflicts refuses a conflicting request with a 400 before the
// assign, so a skipped name is always a projected ancestor. Types' own refusal
// subtraction is therefore proven load-bearing by the retired case below, where
// the requested Movie is refused and is not in the projection's added
// ancestors.
//
// The held case is reachable only under replace (see its comment): an additive
// install sends installed ∪ requested to Project, so a held ancestor never
// enters Projected. Both modes are pinned end-to-end by
// TestInstallCatalogReinstallProjectsNothing (additive) and
// TestInstallCatalogReplaceDoesNotReportAHeldAncestor (replace).
func TestDescribeCatalogInstallSeparatesProjectionsAndRefusals(t *testing.T) {
	proj := catalog.Projection{
		Types: []catalog.Type{
			{Name: "Thing"},
			{Name: "CreativeWork", Parent: "Thing"},
			{Name: "Movie", Parent: "CreativeWork"},
		},
		Projected: []string{"Thing", "CreativeWork"},
	}

	// Clean install of {"Movie"}: the root is implicit, so the one ancestor
	// this install wrote a row for is CreativeWork.
	clean := describeCatalogInstall("pack-1", false, proj, nil, nil, nil)
	require.Equal(t, []string{"Movie"}, clean.Types)
	require.Equal(t, []string{"CreativeWork"}, clean.ProjectedTypes,
		"only the ancestor below the root was materialised")

	// Replace install: planCatalogUnion passes the request alone, so a held
	// ancestor enters Projected even though its row is untouched. It is not
	// newly materialised and the caller did not request it, so it is in neither
	// list. (Additive installs cannot reach this: the union carries the held
	// name, so Project never adds it.)
	replaceHeld := describeCatalogInstall("pack-1", false, proj, []string{"CreativeWork"}, nil, []string{"CreativeWork"})
	require.Equal(t, []string{"Movie"}, replaceHeld.Types,
		"a held ancestor is not a requested type under replace")
	require.Empty(t, replaceHeld.ProjectedTypes,
		"the held ancestor's row pre-existed, so nothing was materialised")
	require.Empty(t, replaceHeld.Removed,
		"CreativeWork is still declared by the new pack, so planCatalogUnion's raw drop set is narrowed away")
	require.NotContains(t, replaceHeld.ProjectedTypes, "CreativeWork",
		"a name may not be both removed and projected")

	// Another pack owns CreativeWork, so the registry skips it: it has no row
	// from this install and is neither projected nor a type.
	skipped := describeCatalogInstall("pack-1", false, proj, nil, []string{"CreativeWork"}, nil)
	require.Equal(t, []string{"Movie"}, skipped.Types)
	require.Empty(t, skipped.ProjectedTypes,
		"a skipped ancestor has no row from this install")

	// The requested Movie is refused (retired), so it is not a type; the
	// ancestor CreativeWork was still materialised.
	retired := describeCatalogInstall("pack-1", false, proj, nil, []string{"Movie"}, nil)
	require.Empty(t, retired.Types, "a type the registry refused is not installed")
	require.Equal(t, []string{"CreativeWork"}, retired.ProjectedTypes)
}

// TestDescribeCatalogInstallReportsRefusedRequestedNames pins the reporting gap
// task 4.9 left: a request naming a catalogue type the project retired still
// installs the rest, and the retired name is reported under Refused instead of
// being silently subtracted from Types. Unknown keeps its narrower meaning — a
// name the catalogue does not declare — so a retired catalogue type must not
// move there. The list is deduplicated and drops empty names, and it reaches the
// wire as "refused".
func TestDescribeCatalogInstallReportsRefusedRequestedNames(t *testing.T) {
	proj := catalog.Projection{
		Types: []catalog.Type{
			{Name: "Thing"},
			{Name: "Movie", Parent: "Thing"},
			{Name: "RetiredType", Parent: "Thing"},
		},
		Projected: []string{"Thing"},
	}

	res := describeCatalogInstall("pack-1", false, proj, nil, []string{"RetiredType", "RetiredType", ""}, nil)

	require.Equal(t, []string{"Movie"}, res.Types,
		"the legitimate requested type still installs")
	require.Equal(t, []string{"RetiredType"}, res.Refused,
		"the retired name is reported rather than silently dropped from Types")
	require.Empty(t, res.Unknown,
		"a catalogue type the project retired is not an unknown catalogue name")
	require.Empty(t, res.ProjectedTypes,
		"a refused name has no row from this install, so it was not materialised")

	raw, err := json.Marshal(res)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"refused":["RetiredType"]`,
		"the refusal reaches the HTTP response under the refused key")
	require.NotContains(t, string(raw), `"unknown"`,
		"an empty Unknown stays omitted so the retired name cannot be read as unknown")
}

func TestCatalogRefusedTypes(t *testing.T) {
	// The three refusal decisions overlap in practice: ShadowedTypes details a
	// skip, and an upgrade can both retire and skip the same name. Each name is
	// reported once, in the order the decisions surface it.
	got := catalogRefusedTypes(&schemas.AssignPackResult{
		SkippedTypes: []string{"CreativeWork", "Movie"},
		RetiredTypes: []string{"Movie", "Book"},
		ShadowedTypes: []schemas.ShadowedType{
			{TypeName: "CreativeWork"},
			{TypeName: ""},
			{TypeName: "Book"},
		},
	})
	require.Equal(t, []string{"CreativeWork", "Movie", "Book"}, got,
		"a name in two decision lists is refused once")

	require.Nil(t, catalogRefusedTypes(nil))
	require.Nil(t, catalogRefusedTypes(&schemas.AssignPackResult{}))
}

func TestCatalogTypeConflicts(t *testing.T) {
	catalogTypes := map[string]bool{"Person": true, "Event": true, "Movie": true}
	compiled := &schemas.CompiledTypesResponse{
		ObjectTypes: []schemas.ObjectTypeSchema{
			{Name: "Person", SchemaName: "personal-memory"},
			{Name: "Event", SchemaName: "personal-memory"},
			// A losing declaration must not decide the owner: the unshadowed row
			// is the definition the project resolves.
			{Name: "Event", SchemaName: "schemaorg-catalog", Shadowed: true},
			{Name: "Movie", SchemaName: "schemaorg-catalog"},
		},
	}

	// Person and Event are provided by personal-memory; Movie is ours; a name
	// outside the catalog is catalog.Project's problem, not a conflict.
	got := catalogTypeConflicts(compiled, catalogTypes, []string{"Person", "Event", "Movie", "NotACatalogType"}, "schemaorg-catalog", nil)
	require.Equal(t, []CatalogTypeConflict{
		{Name: "Person", OwnerPack: "personal-memory"},
		{Name: "Event", OwnerPack: "personal-memory"},
	}, got)

	// Accepting the merge removes exactly the accepted name.
	got = catalogTypeConflicts(compiled, catalogTypes, []string{"Person", "Event", "Movie"}, "schemaorg-catalog", map[string]bool{"Person": true})
	require.Equal(t, []CatalogTypeConflict{{Name: "Event", OwnerPack: "personal-memory"}}, got)

	// A type the catalog pack already owns is a reconcile, not a conflict: the
	// additive re-run path names the same types again.
	require.Nil(t, catalogTypeConflicts(compiled, catalogTypes, []string{"Movie"}, "schemaorg-catalog", nil))

	require.Nil(t, catalogTypeConflicts(nil, catalogTypes, []string{"Person"}, "schemaorg-catalog", nil))
}

func TestCatalogExtendUnknown(t *testing.T) {
	require.Equal(t, []string{"Nope"}, catalogExtendUnknown([]string{"Person", "Nope"}, []string{"Person"}))
	require.Nil(t, catalogExtendUnknown([]string{"Person"}, []string{"Person"}))
	require.Nil(t, catalogExtendUnknown(nil, []string{"Person"}))
}

// TestCatalogRequestedReservedRoot pins the selector behind the refusal: only a
// name the caller passed is a reason to refuse, a case variant is matched as the
// root by an install-path rule (see catalogRequestedReservedRoot), and a
// spelling repeated in another case is named once.
func TestCatalogRequestedReservedRoot(t *testing.T) {
	require.Equal(t, []string{catalog.RootTypeName}, catalogRequestedReservedRoot([]string{catalog.RootTypeName}))
	require.Equal(t, []string{catalog.RootTypeName}, catalogRequestedReservedRoot([]string{"Movie", catalog.RootTypeName}))
	require.Equal(t, []string{catalog.RootTypeName}, catalogRequestedReservedRoot([]string{" Thing ", "THING", "thing"}),
		"spellings of one name are reported once, in request order, trimmed")
	require.Equal(t, []string{"THING"}, catalogRequestedReservedRoot([]string{"THING", "Movie", "thing"}),
		"two spellings of the one refused name are named once, so the message carries the name and not every casing")
	require.Nil(t, catalogRequestedReservedRoot([]string{"Movie", "Person"}),
		"a request that never names the root is not the refusal's business")
	require.Nil(t, catalogRequestedReservedRoot(nil))
}

// TestCatalogReservedRootMessageIsOneExplanation pins the shape of the text the
// two failing request shapes in task 4.9 share: it names the root, says why it
// cannot be installed, and states the consequence (nothing is installed, nothing
// is silently dropped). The byte-for-byte equality of {"Thing"} and
// {"Thing","Movie"} is asserted end-to-end in
// TestInstallCatalogRefusesTheReservedRootWhereverItAppears.
func TestCatalogReservedRootMessageIsOneExplanation(t *testing.T) {
	alone := catalogReservedRootMessage([]string{catalog.RootTypeName})
	require.Contains(t, alone, `"Thing"`)
	require.Contains(t, alone, "implicit and cannot be installed")
	require.Contains(t, alone, "refused as a whole")
	require.Contains(t, alone, "no other requested name is silently dropped")

	both := catalogReservedRootMessage([]string{"Thing", "THING"})
	require.Contains(t, both, `"Thing", "THING"`,
		"every offending spelling is named, so the caller can find them all")
}

func TestCatalogConflictMessageNamesTheOwnerAndTheEscapeHatch(t *testing.T) {
	msg := catalogConflictMessage([]CatalogTypeConflict{
		{Name: "Organization", OwnerPack: "personal-memory"},
		{Name: "Person", OwnerPack: "personal-memory"},
	})
	require.Contains(t, msg, "Organization (already provided by pack \"personal-memory\")")
	require.Contains(t, msg, "Person (already provided by pack \"personal-memory\")")
	// The consequence is a takeover of the name, not a property merge: the
	// compiled view resolves a type from the newest install.
	require.Contains(t, msg, "replace that pack's definition with the catalog's")
	require.Contains(t, msg, `"extend"`)
}

func TestCatalogPackConflict(t *testing.T) {
	catalogTypes := map[string]bool{"Movie": true, "Person": true}
	_, ok := catalogPackConflict(catalogTypes, []string{"Movie", "Person"})
	require.False(t, ok)

	conflict, ok := catalogPackConflict(catalogTypes, []string{"Movie", "Task"})
	require.True(t, ok)
	require.Equal(t, "Task", conflict)
}

func TestCatalogPackExcludesDeferred(t *testing.T) {
	cat, err := catalog.Load()
	require.NoError(t, err)
	proj := catalog.Project(cat, []string{"Movie", "Person"})
	pack := catalogPack(proj, CatalogPackOptions{Name: "schemaorg-catalog", Version: "1.0.0"})
	require.Equal(t, "schemaorg-catalog", pack.Name)
	require.True(t, hasRelDef(pack.RelationshipTypes, "directed_by", "Movie", "Person"))
	require.False(t, hasRelDef(pack.RelationshipTypes, "produced_by", "Movie", "Organization"))
	require.True(t, hasObjDef(pack.ObjectTypes, "Movie"))
	require.False(t, hasObjDef(pack.ObjectTypes, "Organization"))
}

func hasObjDef(defs []ObjectTypeDef, name string) bool {
	for _, d := range defs {
		if d.Name == name {
			return true
		}
	}
	return false
}

func hasRelDef(defs []RelationshipTypeDef, name, source, target string) bool {
	for _, d := range defs {
		if d.Name == name && d.SourceType == source && d.TargetType == target {
			return true
		}
	}
	return false
}

// TestCatalogPackDoesNotDeclareTheReservedRoot pins design D3 on the pack the
// install assigns and on the report derived from it: the projection carries the
// reserved root because every ancestor chain resolves through it, but the pack
// must not declare it — a declaration is a registry row, and the root has none.
// So the pack declares [CreativeWork, Movie], and the result reports Movie as
// requested and CreativeWork as the one ancestor this install materialised. The
// root appears in neither list: it has no row to report.
func TestCatalogPackDoesNotDeclareTheReservedRoot(t *testing.T) {
	cat, err := catalog.Load()
	require.NoError(t, err)
	proj := catalog.Project(cat, []string{"Movie"})

	hasRoot := false
	for _, tp := range proj.Types {
		if tp.Name == catalog.RootTypeName {
			hasRoot = true
		}
	}
	require.True(t, hasRoot, "the projection still resolves through the reserved root")

	pack := catalogPack(proj, CatalogPackOptions{Name: "schemaorg-catalog", Version: "1.0.0"})
	require.False(t, hasObjDef(pack.ObjectTypes, catalog.RootTypeName),
		"the pack must not declare the reserved root: an install would write a synthetic root row")
	require.True(t, hasObjDef(pack.ObjectTypes, "Movie"))
	require.True(t, hasObjDef(pack.ObjectTypes, "CreativeWork"),
		"the ancestor closure below the root is declared, so its parent edge resolves")

	res := describeCatalogInstall("pack-1", true, proj, nil, nil, nil)
	require.Equal(t, []string{"Movie"}, res.Types,
		"the requested type only; the ancestor is reported as projected, not requested")
	require.Equal(t, []string{"CreativeWork"}, res.ProjectedTypes,
		"the one ancestor this install materialised; the reserved root has no row to report")
}

// TestWithoutReservedRootKeepsTheCallersSlice pins that filtering the root out
// of the pack cannot mutate the projection a caller still reports from.
func TestWithoutReservedRootKeepsTheCallersSlice(t *testing.T) {
	in := []catalog.Type{{Name: catalog.RootTypeName}, {Name: "Movie"}}
	out := withoutReservedRoot(in)
	require.Len(t, out, 1)
	require.Equal(t, "Movie", out[0].Name)
	require.Len(t, in, 2, "the input slice is the projection's and must not be altered")
}

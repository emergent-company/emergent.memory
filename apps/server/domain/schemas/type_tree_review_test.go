package schemas

import (
	"encoding/json"
	"strings"
	"testing"
)

// treeState builds the TypeTreeState the review reads, from the nodes a test
// declares. LoadTypeTreeState derives the same three maps from kb rows; a unit
// test has no database, so it derives them here.
func treeState(nodes []TypeNode, projected ...string) TypeTreeState {
	state := TypeTreeState{
		Nodes:     nodes,
		Live:      make(map[string]string, len(nodes)),
		parents:   make(map[string]string, len(nodes)),
		projected: make(map[string]bool, len(projected)),
	}
	for _, n := range nodes {
		state.Live[strings.ToLower(n.Name)] = n.Name
		state.parents[strings.ToLower(n.Name)] = strings.TrimSpace(n.Parent)
	}
	for _, name := range projected {
		state.projected[strings.ToLower(name)] = true
	}
	return state
}

// reviewCatalogue is catalogueTree as the review read takes it: the view plus the
// node set, so both come from one fixture.
func reviewCatalogue() (CatalogueView, []TypeNode) {
	nodes := catalogueTree()
	view := CatalogueView{
		Spelling:    make(map[string]string, len(nodes)),
		Parents:     make(map[string]string, len(nodes)),
		Definitions: make(map[string]json.RawMessage, len(nodes)),
	}
	for _, n := range nodes {
		view.Spelling[strings.ToLower(n.Name)] = n.Name
		view.Parents[n.Name] = n.Parent
		// The definition carries the catalogue node's properties: the property
		// reconciliation compares against them, so a fixture that declared none
		// would make every catalogue ancestor look silent.
		def := map[string]any{"type": "object"}
		if len(n.Properties) > 0 {
			props := make(map[string]any, len(n.Properties))
			for key, raw := range n.Properties {
				props[key] = json.RawMessage(raw)
			}
			def["properties"] = props
		}
		encoded, err := json.Marshal(def)
		if err != nil {
			panic(err)
		}
		view.Definitions[n.Name] = encoded
	}
	return view, nodes
}

// reviewPlan runs the two steps ReviewPackTypes runs after the per-type actions:
// the install's own write set, proved by the install's own planner. A test then
// describes that plan exactly as the page does.
func reviewPlan(t *testing.T, state TypeTreeState, view CatalogueView, declarations map[string]json.RawMessage) *installTreePlan {
	t.Helper()
	writes := packTypeWrites(state, declarations, declarations, false)
	plan, err := planTypeTree(state.Nodes, view.TypeNodes(), writes, nil)
	if err != nil {
		t.Fatalf("planTypeTree: %v", err)
	}
	install := &installTreePlan{
		parents:       make(map[string]string, len(plan.Writes)),
		projected:     plan.Ancestors,
		live:          state.Live,
		projectedRows: state.projected,
		writes:        plan.Writes,
	}
	for _, node := range plan.Writes {
		install.parents[strings.ToLower(node.Name)] = node.Parent
	}
	return install
}

// installActions is the per-type plan a first install of these names produces.
func installActions(declarations map[string]json.RawMessage) []typeAction {
	actions := make([]typeAction, 0, len(declarations))
	for _, name := range sortedKeys(declarations) {
		actions = append(actions, typeAction{name: name, action: "install"})
	}
	return actions
}

func findReviewed(t *testing.T, types []PackTreeType, name string) PackTreeType {
	t.Helper()
	for _, entry := range types {
		if entry.Name == name {
			return entry
		}
	}
	t.Fatalf("review has no type %q: %+v", name, types)
	return PackTreeType{}
}

// TestDescribePackTreePlacedType pins the ordinary case: a declaration whose
// parent is already a live project type. The page shows the parent and a one-link
// chain, nothing is projected, and the type is new.
func TestDescribePackTreePlacedType(t *testing.T) {
	state := treeState([]TypeNode{
		{Name: RootTypeName},
		{Name: "Person", Parent: RootTypeName},
	})
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{
		"Engineer": rawJSON(`{"parent":"Person","properties":{"team":{"type":"string"}}}`),
	}

	types := describePackTree(state, view, reviewPlan(t, state, view, declarations), installActions(declarations))

	entry := findReviewed(t, types, "Engineer")
	if entry.Parent != "Person" {
		t.Errorf("parent = %q, want Person", entry.Parent)
	}
	if got := strings.Join(entry.Ancestors, ","); got != "Person" {
		t.Errorf("ancestors = %q, want Person", got)
	}
	if len(entry.ProjectedAncestors) != 0 {
		t.Errorf("projected = %v, want none", entry.ProjectedAncestors)
	}
	if entry.Reused {
		t.Error("a name the project does not hold must not read as reused")
	}
	if entry.Action != "install" {
		t.Errorf("action = %q, want install", entry.Action)
	}
}

// TestDescribePackTreeProjectedAncestor pins the design-D5 case: the parent is a
// catalogue type the project does not hold, so the install materialises it. The
// page must say so rather than presenting an uninstalled ancestor as a project
// type.
func TestDescribePackTreeProjectedAncestor(t *testing.T) {
	state := treeState([]TypeNode{{Name: RootTypeName}})
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{"Documentary": rawJSON(`{"parent":"Movie"}`)}

	plan := reviewPlan(t, state, view, declarations)
	types := describePackTree(state, view, plan, installActions(declarations))

	entry := findReviewed(t, types, "Documentary")
	if entry.Parent != "Movie" {
		t.Errorf("parent = %q, want the catalogue spelling Movie", entry.Parent)
	}
	if got := strings.Join(entry.Ancestors, ","); got != "Movie,CreativeWork" {
		t.Errorf("ancestors = %q, want nearest-first Movie,CreativeWork", got)
	}
	if got := strings.Join(entry.ProjectedAncestors, ","); got != "Movie,CreativeWork" {
		t.Errorf("projected = %q, want the whole uninstalled chain", got)
	}
	if got := strings.Join(plan.projectedNames(), ","); got != "CreativeWork,Movie" {
		t.Errorf("install projections = %q, want ancestors-first CreativeWork,Movie", got)
	}
}

// TestDescribePackTreeStopsProjectingAtALiveAncestor pins that the projection
// marker stops where the project's tree does: Movie is catalogue-only, but its
// chain lands on a live CreativeWork, which the install does not materialise.
func TestDescribePackTreeStopsProjectingAtALiveAncestor(t *testing.T) {
	state := treeState([]TypeNode{
		{Name: RootTypeName},
		{Name: "CreativeWork", Parent: RootTypeName},
	})
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{"Documentary": rawJSON(`{"parent":"Movie"}`)}

	types := describePackTree(state, view, reviewPlan(t, state, view, declarations), installActions(declarations))

	entry := findReviewed(t, types, "Documentary")
	if got := strings.Join(entry.Ancestors, ","); got != "Movie,CreativeWork" {
		t.Errorf("ancestors = %q, want Movie,CreativeWork", got)
	}
	if got := strings.Join(entry.ProjectedAncestors, ","); got != "Movie" {
		t.Errorf("projected = %q, want only Movie (CreativeWork is live)", got)
	}
}

// TestDescribePackTreeReusedType pins the reuse marker: the project already
// declares the name, so the install refreshes it. A row that exists only as a
// structural projection is not a declaration and must not read as reused (task
// 4.8).
func TestDescribePackTreeReusedType(t *testing.T) {
	state := treeState([]TypeNode{
		{Name: RootTypeName},
		{Name: "Person", Parent: RootTypeName},
		{Name: "Movie", Parent: RootTypeName},
	}, "Movie")
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{
		"Person": rawJSON(`{"properties":{"nickname":{"type":"string"}}}`),
		"Movie":  rawJSON(`{"properties":{"runtime":{"type":"integer"}}}`),
	}
	actions := []typeAction{
		{name: "Person", action: "replace"},
		{name: "Movie", action: "install"},
	}

	types := describePackTree(state, view, reviewPlan(t, state, view, declarations), actions)

	person := findReviewed(t, types, "Person")
	if !person.Reused {
		t.Error("a live declaration must read as reused")
	}
	if person.Action != "replace" {
		t.Errorf("action = %q, want replace", person.Action)
	}
	movie := findReviewed(t, types, "Movie")
	if movie.Reused {
		t.Error("a projected row is not a declaration and must not read as reused")
	}
}

// TestBlockedDeclarationsNamesTheParent pins the refusal the page must explain:
// the install gate refuses a parent that resolves neither in the project nor in
// the catalogue, and the review carries the gate's own message.
func TestBlockedDeclarationsNamesTheParent(t *testing.T) {
	state := treeState([]TypeNode{{Name: RootTypeName}})
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{
		"Engineer":  rawJSON(`{"parent":"Staff"}`),
		"Scientist": rawJSON(`{"parent":"Movie"}`),
	}

	blocked := blockedDeclarations(declarations, declarations, nil, state, view)

	if len(blocked) != 1 {
		t.Fatalf("blocked = %+v, want exactly Engineer", blocked)
	}
	if blocked[0].TypeName != "Engineer" {
		t.Errorf("blocked type = %q, want Engineer", blocked[0].TypeName)
	}
	for _, want := range []string{`"Engineer"`, `"Staff"`} {
		if !strings.Contains(blocked[0].Reason, want) {
			t.Errorf("reason %q does not name %s", blocked[0].Reason, want)
		}
	}
	// apperror prefixes a code; the page sentence must not carry it.
	if strings.HasPrefix(blocked[0].Reason, "validation:") {
		t.Errorf("reason %q keeps the apperror code prefix", blocked[0].Reason)
	}
}

// TestBlockedDeclarationsNamesTheProperty pins the per-type attribution a
// property conflict gets. The ancestor here is catalogue-only — the pack does not
// carry CreativeWork, the install projection materialises it — so this is the
// case the whole-set refusal used to report without naming a type to fix.
func TestBlockedDeclarationsNamesTheProperty(t *testing.T) {
	state := treeState([]TypeNode{{Name: RootTypeName}})
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{
		"Report": rawJSON(`{"parent":"CreativeWork","properties":{"author":{"type":"array"}}}`),
	}

	blocked := blockedDeclarations(declarations, declarations, nil, state, view)

	if len(blocked) != 1 {
		t.Fatalf("blocked = %+v, want exactly Report", blocked)
	}
	if blocked[0].TypeName != "Report" {
		t.Errorf("blocked type = %q, want Report", blocked[0].TypeName)
	}
	for _, want := range []string{`"Report"`, `"author"`, "type=array", "type=string"} {
		if !strings.Contains(blocked[0].Reason, want) {
			t.Errorf("reason %q does not name %s", blocked[0].Reason, want)
		}
	}
}

// TestBlockedDeclarationsKeepsCompatiblePropertyOverride pins that the page only
// reports a declaration the gate would refuse: a description narrows the
// inherited property without changing what a value may be.
func TestBlockedDeclarationsKeepsCompatiblePropertyOverride(t *testing.T) {
	state := treeState([]TypeNode{{Name: RootTypeName}})
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{
		"Report": rawJSON(`{"parent":"CreativeWork","properties":{"author":{"type":"string","description":"report author"}}}`),
	}

	if blocked := blockedDeclarations(declarations, declarations, nil, state, view); len(blocked) != 0 {
		t.Fatalf("blocked = %+v, want none: the override is compatible", blocked)
	}
}

// TestBlockedDeclarationsIgnoresUnblockedPack pins that a provable pack reports
// nothing: the page must not disable the install for a pack the install accepts.
func TestBlockedDeclarationsIgnoresUnblockedPack(t *testing.T) {
	state := treeState([]TypeNode{
		{Name: RootTypeName},
		{Name: "Person", Parent: RootTypeName},
	})
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{
		"Engineer": rawJSON(`{"parent":"Person"}`),
		"Director": rawJSON(`{"parent":"Movie"}`),
	}

	if blocked := blockedDeclarations(declarations, declarations, nil, state, view); len(blocked) != 0 {
		t.Fatalf("blocked = %+v, want none", blocked)
	}
}

// TestReviewPackTreeSiblingParent pins that a parent another declaration in the
// same pack provides resolves: the page must not report a blocked install for a
// pack that installs its own parent.
func TestReviewPackTreeSiblingParent(t *testing.T) {
	state := treeState([]TypeNode{{Name: RootTypeName}})
	view, _ := reviewCatalogue()
	declarations := map[string]json.RawMessage{
		"Person":   rawJSON(`{"properties":{"name":{"type":"string"}}}`),
		"Engineer": rawJSON(`{"parent":"Person"}`),
	}

	if blocked := blockedDeclarations(declarations, declarations, nil, state, view); len(blocked) != 0 {
		t.Fatalf("blocked = %+v, want none: the pack declares Person itself", blocked)
	}
	entry := findReviewed(t, describePackTree(state, view, reviewPlan(t, state, view, declarations), installActions(declarations)), "Engineer")
	if entry.Parent != "Person" {
		t.Errorf("parent = %q, want Person", entry.Parent)
	}
	if len(entry.ProjectedAncestors) != 0 {
		t.Errorf("projected = %v, want none: the pack declares Person", entry.ProjectedAncestors)
	}
}

// TestDescribePackTreeAgreesWithPlanTypeTree pins that the page's parent is the
// parent the install actually writes: the review must not normalise an edge some
// other way (design D10).
func TestDescribePackTreeAgreesWithPlanTypeTree(t *testing.T) {
	state := treeState([]TypeNode{
		{Name: RootTypeName},
		{Name: "person", Parent: RootTypeName},
	})
	view, nodes := reviewCatalogue()
	declarations := map[string]json.RawMessage{
		// A case-variant of the live spelling: the edge must land on the stored one.
		"Engineer": rawJSON(`{"parent":"PERSON"}`),
	}

	entry := findReviewed(t, describePackTree(state, view, reviewPlan(t, state, view, declarations), installActions(declarations)), "Engineer")

	plan, err := PlanTypeTree(state.Nodes, nodes, packTypeWrites(state, declarations, declarations, false))
	if err != nil {
		t.Fatalf("PlanTypeTree: %v", err)
	}
	if entry.Parent != plan.Writes[0].Parent {
		t.Fatalf("review parent = %q, install parent = %q", entry.Parent, plan.Writes[0].Parent)
	}
	if entry.Parent != "person" {
		t.Errorf("parent = %q, want the live spelling person", entry.Parent)
	}
}

// TestPackTypeReviewInstallable pins the page's enablement rule: only a provable
// pack with no blocked declaration may enable the install button.
func TestPackTypeReviewInstallable(t *testing.T) {
	if (&PackTypeReview{}).Installable() != true {
		t.Error("an empty review is installable")
	}
	if (&PackTypeReview{Blocked: []PackTreeBlockedType{{TypeName: "Engineer"}}}).Installable() {
		t.Error("a review with a blocked declaration must not be installable")
	}
	if (&PackTypeReview{Refusal: "boom"}).Installable() {
		t.Error("a review with a whole-set refusal must not be installable")
	}
	if (*PackTypeReview)(nil).Installable() {
		t.Error("a nil review must not be installable")
	}
}

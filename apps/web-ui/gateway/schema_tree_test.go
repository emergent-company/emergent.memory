package main

// Task 9.1/9.2: the Schema page renders the compiled object types as a
// parent/child tree, and the object-type editor offers a legal parent.
//
// The reserved root's name is never spelled here either: these fixtures name
// their root "Node" and let the page derive it from each type's terminal
// ancestor, which is the same rule the production tree uses (the gateway cannot
// import the server's root constant, and the product preflight bans the literal).

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	xhtml "golang.org/x/net/html"
)

// treeFixture is a small valid hierarchy: Node is the root header, Person and
// Team are top-level types, Employee hangs off Person, and Orphan declares a
// parent the compiled set does not contain.
func treeFixture() []CompiledType {
	return []CompiledType{
		{Name: "Person", Label: "Person", Parent: "", Ancestors: []string{"Node"}},
		{Name: "Employee", Label: "Employee", Parent: "Person", Ancestors: []string{"Person", "Node"}},
		{Name: "Team", Label: "Team", Parent: "", Ancestors: []string{"Node"}},
		{Name: "Orphan", Label: "Orphan", Parent: "Gone", Ancestors: []string{"Gone"}},
	}
}

// TestObjectTypeTreeNestsChildUnderParent is the tree half of task 9.1: a child
// renders inside its parent's child list, the parent is its own node at depth 0,
// the header is the root derived from the data, and a type whose parent is not
// compiled still renders (under the header, flagged).
func TestObjectTypeTreeNestsChildUnderParent(t *testing.T) {
	html := renderHTML(t, SchemaPage(&SchemaListView{Compiled: &CompiledSchemaTypes{
		ObjectTypes: treeFixture(),
	}}, nil))
	doc := parseDOM(t, html)

	header := findElementByAttr(doc, "data-testid", "schema-type-tree-root")
	if header == nil {
		t.Fatal("tree header missing")
	}
	if got := attrOf(header, "data-schema-root-type"); got != "Node" {
		t.Errorf("root header = %q, want the terminal ancestor Node", got)
	}
	if !strings.Contains(nodeText(header), "Node") {
		t.Error("tree header does not name the derived root")
	}

	person := findElementByAttr(doc, "data-schema-type", "Person")
	employee := findElementByAttr(doc, "data-schema-type", "Employee")
	if person == nil || employee == nil {
		t.Fatalf("nodes missing: person=%v employee=%v", person != nil, employee != nil)
	}

	// Employee is inside a children list whose owning node is Person.
	if employee.Parent == nil || attrOf(employee.Parent, "data-testid") != "schema-type-tree-children" {
		t.Fatalf("Employee parent is not a children list: %s", nodeDesc(employee.Parent))
	}
	if owner := employee.Parent.Parent; owner == nil || attrOf(owner, "data-schema-type") != "Person" {
		t.Errorf("Employee's children list is not owned by Person: %s", nodeDesc(owner))
	}
	if got := attrOf(employee, "data-schema-depth"); got != "1" {
		t.Errorf("Employee depth = %q, want 1", got)
	}

	// Person is its own top-level node, not a child of anything.
	if got := attrOf(person, "data-schema-depth"); got != "0" {
		t.Errorf("Person depth = %q, want 0", got)
	}
	if person.Parent == nil || attrOf(person.Parent, "data-testid") != "schema-type-tree-roots" {
		t.Errorf("Person's parent is not the roots list: %s", nodeDesc(person.Parent))
	}

	// The type with an unknown parent is still rendered, under the header, and
	// says why it could not be nested.
	orphan := findElementByAttr(doc, "data-schema-type", "Orphan")
	if orphan == nil {
		t.Fatal("type whose parent is not compiled must still render")
	}
	orphanCard := schemaCardFor(t, doc, "Orphan")
	if got := attrOf(orphanCard, "data-schema-missing-parent"); got != "Gone" {
		t.Errorf("Orphan missing-parent marker = %q, want Gone", got)
	}
	if orphan.Parent == nil || attrOf(orphan.Parent, "data-testid") != "schema-type-tree-roots" {
		t.Errorf("Orphan must attach to the header: %s", nodeDesc(orphan.Parent))
	}
	if !strings.Contains(nodeText(orphanCard), "not in this project") {
		t.Error("Orphan must explain that its parent is not in the project")
	}
}

// TestGetCompiledTypesCarriesTreeFields pins the gateway half of task 9.1: the
// compiled-types response's parent, projected and ancestors fields survive the
// wire decode. Without this the tree would build from empty data and every type
// would look top-level and unmarked.
func TestGetCompiledTypesCarriesTreeFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/compiled-types") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"objectTypes": [
				{"name":"Dataset","parent":"Record","projected":true,"ancestors":["Record","Node"]},
				{"name":"Table","parent":"Dataset","ancestors":["Dataset","Record","Node"]}
			],
			"relationshipTypes": []
		}`)
	}))
	defer srv.Close()

	compiled, err := NewMemoryClient(srv.URL, "proj-1").GetCompiledTypes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(compiled.ObjectTypes) != 2 {
		t.Fatalf("object types = %+v", compiled.ObjectTypes)
	}
	dataset, table := compiled.ObjectTypes[0], compiled.ObjectTypes[1]
	if dataset.Parent != "Record" || !dataset.Projected {
		t.Errorf("Dataset = %+v, want parent Record and projected", dataset)
	}
	if got := strings.Join(dataset.Ancestors, ">"); got != "Record>Node" {
		t.Errorf("Dataset ancestors = %q", got)
	}
	if table.Parent != "Dataset" || table.Projected {
		t.Errorf("Table = %+v, want parent Dataset and not projected", table)
	}
}

// TestRenderSchemaPageMarksProjectedAncestor is the render half of task 9.1's
// projected-ancestor requirement. A projected row is written by the server's
// discovery apply / registry writes, not by the catalogue install, so a gateway
// test cannot create one: this pins the render contract against a compiled
// fixture that carries what the server serves, and
// apps/server/domain/schemas/projected_compiled_types_db_test.go produces the
// real row. The type is reachable (nested under its parent and above its own
// child) and carries the marker, so an "ancestor only" type is never silently
// dropped or shown as installed.
func TestRenderSchemaPageMarksProjectedAncestor(t *testing.T) {
	types := []CompiledType{
		{Name: "Record", Label: "Record", Parent: "", Ancestors: []string{"Node"}},
		{Name: "Dataset", Label: "Dataset", Parent: "Record", Projected: true, Ancestors: []string{"Record", "Node"}},
		{Name: "Table", Label: "Table", Parent: "Dataset", Ancestors: []string{"Dataset", "Record", "Node"}},
	}
	html := renderHTML(t, SchemaPage(&SchemaListView{Compiled: &CompiledSchemaTypes{ObjectTypes: types}}, nil))
	doc := parseDOM(t, html)

	dataset := findElementByAttr(doc, "data-schema-type", "Dataset")
	if dataset == nil {
		t.Fatal("projected ancestor must render")
	}
	if got := attrOf(schemaCardFor(t, doc, "Dataset"), "data-schema-projected"); got != "true" {
		t.Errorf("projected marker = %q, want true", got)
	}
	if !strings.Contains(nodeText(schemaCardFor(t, doc, "Dataset")), "Ancestor only") {
		t.Error("projected ancestor must be labelled for the reader")
	}
	// Still a real node in the chain: its child nests under it.
	table := findElementByAttr(doc, "data-schema-type", "Table")
	if table == nil || table.Parent == nil || table.Parent.Parent == nil {
		t.Fatal("child of the projected ancestor missing")
	}
	if got := attrOf(table.Parent.Parent, "data-schema-type"); got != "Dataset" {
		t.Errorf("Table nests under %q, want Dataset", got)
	}
	if dataset.Parent == nil || attrOf(dataset.Parent.Parent, "data-schema-type") != "Record" {
		t.Errorf("Dataset must nest under Record: %s", nodeDesc(dataset.Parent))
	}
}

// TestParentPickerOptionsExcludesSelfAndDescendants is the picker half of task
// 9.2: the list offers "(none — top level)" plus every legal parent, and never
// the type itself, the reserved root, or any descendant (which the server would
// reject as a cycle).
func TestParentPickerOptionsExcludesSelfAndDescendants(t *testing.T) {
	types := []CompiledType{
		{Name: "Person", Label: "Person", Parent: "", Ancestors: []string{"Node"}},
		{Name: "Employee", Label: "Employee", Parent: "Person", Ancestors: []string{"Person", "Node"}},
		{Name: "Manager", Label: "Manager", Parent: "Employee", Ancestors: []string{"Employee", "Person", "Node"}},
		{Name: "Team", Label: "Team", Parent: "", Ancestors: []string{"Node"}},
		// Declared edges alone must be enough to exclude a descendant: an
		// older payload need not carry the resolved chain.
		{Name: "Contractor", Label: "Contractor", Parent: "Manager"},
		{Name: "Intern", Label: "Intern", Parent: "Person"},
	}
	opts := parentPickerOptions(types, "Person")

	values := map[string]string{}
	for _, o := range opts {
		values[o.Value] = o.Label
	}
	if _, ok := values[""]; !ok {
		t.Error("picker must offer (none — top level) as the empty value")
	}
	if values[""] != parentNoneOption {
		t.Errorf("top-level label = %q", values[""])
	}
	for _, banned := range []string{"Person", "Employee", "Manager", "Contractor", "Intern", "Node"} {
		if _, ok := values[banned]; ok {
			t.Errorf("picker offers %q, which is self, a descendant, or the root", banned)
		}
	}
	if _, ok := values["Team"]; !ok {
		t.Error("picker must offer an unrelated type")
	}
	if label := values["Team"]; !strings.Contains(label, "Node") {
		t.Errorf("option label %q must carry its ancestor chain", label)
	}
	if opts[0].Value != "" {
		t.Errorf("first option = %q, want the top-level option", opts[0].Value)
	}
}

// TestUISchemaObjectTypeUpdateCanClearParent pins the parent-clearing contract:
// the editor always posts parent_set, so an empty selection is a deliberate
// clear (not an omitted field the pack merge would preserve) and a chosen
// parent is carried through.
func TestUISchemaObjectTypeUpdateCanClearParent(t *testing.T) {
	newServer := func() (*Server, *fakeMemory, *echo.Echo) {
		f := &fakeMemory{
			compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
				{Name: "Employee", Parent: "Person", SchemaID: "pack-1", Ancestors: []string{"Person", "Node"}},
				{Name: "Person", SchemaID: "pack-1", Ancestors: []string{"Node"}},
			}},
			schemas: []SchemaInfo{{ID: "pack-1", ProjectID: "proj"}},
		}
		s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
		e := echo.New()
		e.POST("/schema/object-types/:name", s.uiSchemaObjectTypeUpdate)
		return s, f, e
	}

	_, f, e := newServer()
	rec := schemaFormPost(e, "/schema/object-types/Employee", url.Values{"parent_set": {"1"}, "parent": {""}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("clear: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if f.updatedSchemaPackEdit == nil || !f.updatedSchemaPackEdit.ParentSet {
		t.Fatalf("clear: edit = %+v, want ParentSet true", f.updatedSchemaPackEdit)
	}
	if f.updatedSchemaPackEdit.Parent != "" {
		t.Errorf("clear: parent = %q, want empty", f.updatedSchemaPackEdit.Parent)
	}

	_, f2, e2 := newServer()
	rec = schemaFormPost(e2, "/schema/object-types/Employee", url.Values{"parent_set": {"1"}, "parent": {"Person"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("set: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if f2.updatedSchemaPackEdit == nil || f2.updatedSchemaPackEdit.Parent != "Person" {
		t.Errorf("set: edit = %+v, want parent Person", f2.updatedSchemaPackEdit)
	}
}

// attrOf returns the node's attribute value, or "".
func attrOf(n *xhtml.Node, key string) string {
	if n == nil {
		return ""
	}
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// nodeText concatenates the text nodes under n.
func nodeText(n *xhtml.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		if cur.Type == xhtml.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

// schemaCardFor returns the collapsible card element for a type. The tree wraps
// every card in an <li> that repeats data-schema-type, so a plain
// findElementByAttr finds the wrapper; the card is the element that carries the
// card test id and the type name.
func schemaCardFor(t *testing.T, doc *xhtml.Node, name string) *xhtml.Node {
	t.Helper()
	var found *xhtml.Node
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if found != nil {
			return
		}
		if n.Type == xhtml.ElementNode && attrOf(n, "data-testid") == "schema-object-type" && attrOf(n, "data-schema-type") == name {
			found = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if found == nil {
		t.Fatalf("card for %q not found", name)
	}
	return found
}

// TestRenderSchemaObjectTypeEditShowsParentPicker pins the editor surface of
// task 9.2: the form posts an explicit parent_set marker (so "top level" is a
// clear, not an omission), offers only the legal parents, and preselects the
// type's current parent.
func TestRenderSchemaObjectTypeEditShowsParentPicker(t *testing.T) {
	view := &SchemaEditView{
		Detail: &ObjectTypeDetail{Name: "Employee", Label: "Employee"},
		Parent: "Person",
		ParentOptions: []parentOption{
			{Value: "", Label: parentNoneOption},
			{Value: "Person", Label: "Person — Node"},
			{Value: "Team", Label: "Team — Node"},
		},
	}
	html := renderHTML(t, SchemaObjectTypeEditPage(view))

	if !strings.Contains(html, `name="parent_set" value="1"`) {
		t.Error("editor must post parent_set so an empty parent is an explicit clear")
	}
	if !strings.Contains(html, `data-testid="object-type-parent"`) {
		t.Error("parent select missing")
	}
	if !strings.Contains(html, parentNoneOption) {
		t.Errorf("picker missing the top-level option %q", parentNoneOption)
	}
	if !strings.Contains(html, `value="Person" selected`) {
		t.Error("current parent must be preselected")
	}
	if strings.Contains(html, `<option value="Employee"`) {
		t.Error("picker must not offer the type itself")
	}
}

// TestRootRendersAsHeaderNotInstalledRow is task 9.2's own case: a project from
// the #1433–#1515 window can still carry the root as a compiled row, and it must
// be the tree header rather than an installed card — while an unparented legacy
// type renders underneath it.
func TestRootRendersAsHeaderNotInstalledRow(t *testing.T) {
	types := []CompiledType{
		// The legacy shape: the root present as a compiled row.
		{Name: "Node", Label: "Node", Parent: "", Ancestors: []string{"Node"}},
		// An unparented legacy type: no declared parent, so it is a child of
		// the root.
		{Name: "LegacyNote", Label: "Legacy note", Parent: "", Ancestors: []string{"Node"}},
	}
	html := renderHTML(t, SchemaPage(&SchemaListView{Compiled: &CompiledSchemaTypes{ObjectTypes: types}}, nil))
	doc := parseDOM(t, html)

	header := findElementByAttr(doc, "data-testid", "schema-type-tree-root")
	if header == nil {
		t.Fatal("tree header missing")
	}
	if got := attrOf(header, "data-schema-root-type"); got != "Node" {
		t.Errorf("header root = %q, want Node", got)
	}
	if got := len(findAllByAttr(doc, "data-schema-type", "Node")); got != 0 {
		t.Errorf("the root rendered %d installed rows, want 0: it is the header", got)
	}
	legacy := findElementByAttr(doc, "data-schema-type", "LegacyNote")
	if legacy == nil {
		t.Fatal("unparented legacy type must render under the header")
	}
	if got := attrOf(legacy, "data-schema-depth"); got != "0" {
		t.Errorf("legacy type depth = %q, want 0", got)
	}
	if legacy.Parent == nil || attrOf(legacy.Parent, "data-testid") != "schema-type-tree-roots" {
		t.Errorf("legacy type must attach to the header: %s", nodeDesc(legacy.Parent))
	}
}

// findAllByAttr returns every element (depth-first) carrying an attribute whose
// key and value both match.
func findAllByAttr(n *xhtml.Node, key, val string) []*xhtml.Node {
	var out []*xhtml.Node
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		if cur.Type == xhtml.ElementNode && attrOf(cur, key) == val {
			out = append(out, cur)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return out
}

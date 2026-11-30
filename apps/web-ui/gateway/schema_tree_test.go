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
	"encoding/json"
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
	if !strings.Contains(nodeText(orphanCard), "Parent missing") {
		t.Error("Orphan must carry the visible Parent missing badge text")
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

// schemaPackStub is a minimal Memory HTTP API for the object-type update
// handler: it serves the compiled types, the project's schema catalog, the pack
// being edited and the object count, and records the object-type blob the
// handler PUTs back. Asserting on that blob — not on the gateway's
// ObjectTypeEdit — is what proves the wire form the server actually stores.
type schemaPackStub struct {
	compiled []map[string]any
	pack     []map[string]any
	// count is served only for a request carrying countType as its `type`
	// filter, so a test cannot pass while the client forgets the filter.
	count     int
	countType string
	putBody   []byte
}

func (st *schemaPackStub) handler(t *testing.T) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/compiled-types"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"objectTypes":       st.compiled,
				"relationshipTypes": []any{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/blueprints/applied":
			_, _ = io.WriteString(w, `[]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/schemas/projects/proj":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schemas": []map[string]any{{"id": "pack-1", "name": "p", "project_id": "proj"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/graph/objects/count":
			n := 0
			if st.countType != "" && r.URL.Query().Get("type") == st.countType {
				n = st.count
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"count": n})
		case r.Method == http.MethodGet && r.URL.Path == "/api/schemas/pack-1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pack-1", "objectTypeSchemas": st.pack})
		case r.Method == http.MethodPut && r.URL.Path == "/api/schemas/pack-1":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read PUT body: %v", err)
			}
			st.putBody = body
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

// putObjectType returns the object-type row named name from the blob the handler
// PUT to the pack, failing the test when the write never happened.
func (st *schemaPackStub) putObjectType(t *testing.T, name string) map[string]any {
	t.Helper()
	if st.putBody == nil {
		t.Fatal("handler did not write the pack")
	}
	var req SchemaPackWriteRequest
	if err := json.Unmarshal(st.putBody, &req); err != nil {
		t.Fatalf("decode PUT body: %v", err)
	}
	var types []map[string]any
	if err := json.Unmarshal(req.ObjectTypeSchemas, &types); err != nil {
		t.Fatalf("decode object_type_schemas %s: %v", req.ObjectTypeSchemas, err)
	}
	for _, typ := range types {
		if strAny(typ["name"]) == name {
			return typ
		}
	}
	t.Fatalf("type %q missing from the written blob %s", name, req.ObjectTypeSchemas)
	return nil
}

// TestUISchemaObjectTypeUpdateCanClearParent pins the parent-clearing contract
// at the pack blob: the editor always posts parent_set, so an empty selection is
// a deliberate clear and must delete the parent key from what is written back
// (the pack merge would otherwise preserve the stale edge), while a chosen
// parent is carried through.
func TestUISchemaObjectTypeUpdateCanClearParent(t *testing.T) {
	newServer := func() (*echo.Echo, *schemaPackStub) {
		st := &schemaPackStub{
			compiled: []map[string]any{
				{"name": "Employee", "parent": "Person", "schemaId": "pack-1", "ancestors": []string{"Person", "Node"}},
				{"name": "Person", "schemaId": "pack-1", "ancestors": []string{"Node"}},
				{"name": "Team", "schemaId": "pack-1", "ancestors": []string{"Node"}},
			},
			pack: []map[string]any{
				{"name": "Employee", "parent": "Person"},
				{"name": "Person"},
			},
		}
		srv := httptest.NewServer(st.handler(t))
		t.Cleanup(srv.Close)
		s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: NewMemoryClient(srv.URL, "proj")}
		e := echo.New()
		e.POST("/schema/object-types/:name", s.uiSchemaObjectTypeUpdate)
		return e, st
	}

	e, st := newServer()
	rec := schemaFormPost(e, "/schema/object-types/Employee", url.Values{"parent_set": {"1"}, "parent": {""}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("clear: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if p, ok := st.putObjectType(t, "Employee")["parent"]; ok {
		t.Errorf("clear: written blob still carries parent %v, want the key deleted", p)
	}
	// The unrelated type survives the read-modify-write untouched.
	if p := strAny(st.putObjectType(t, "Person")["parent"]); p != "" {
		t.Errorf("clear: Person parent = %q, want none", p)
	}

	e2, st2 := newServer()
	rec = schemaFormPost(e2, "/schema/object-types/Employee", url.Values{"parent_set": {"1"}, "parent": {"Team"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("set: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if p := strAny(st2.putObjectType(t, "Employee")["parent"]); p != "Team" {
		t.Errorf("set: written parent = %q, want Team", p)
	}
}

// TestUISchemaObjectTypeUpdateWithoutParentSetKeepsParent pins the other half of
// the form contract at the same layer: this handler is also the JSON API path,
// so a client that saves a description without a `parent_set` field must not
// silently clear the stored edge. Only an explicit parent_set makes the parent
// authoritative.
func TestUISchemaObjectTypeUpdateWithoutParentSetKeepsParent(t *testing.T) {
	st := &schemaPackStub{
		compiled: []map[string]any{
			{"name": "Employee", "parent": "Person", "schemaId": "pack-1", "ancestors": []string{"Person", "Node"}},
			{"name": "Person", "schemaId": "pack-1", "ancestors": []string{"Node"}},
		},
		pack: []map[string]any{
			{"name": "Employee", "parent": "Person"},
			{"name": "Person"},
		},
	}
	srv := httptest.NewServer(st.handler(t))
	defer srv.Close()
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: NewMemoryClient(srv.URL, "proj")}
	e := echo.New()
	e.POST("/schema/object-types/:name", s.uiSchemaObjectTypeUpdate)

	// No parent_set and no parent: a description-only save.
	rec := schemaFormPost(e, "/schema/object-types/Employee", url.Values{"description": {"People we employ"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	row := st.putObjectType(t, "Employee")
	if p := strAny(row["parent"]); p != "Person" {
		t.Errorf("a save without parent_set must keep the stored parent, got %q", p)
	}
	if got := strAny(row["description"]); got != "People we employ" {
		t.Errorf("description = %q, want the submitted value", got)
	}
}

// TestUISchemaObjectTypeUpdateReparentWarnsOnLiveObjects is task 9.3: moving a
// type's declared parent while objects still carry it is non-blocking. The write
// succeeds, the redirect carries the live-object count, and the detail page
// surfaces it as a visible warning rather than dropping it.
func TestUISchemaObjectTypeUpdateReparentWarnsOnLiveObjects(t *testing.T) {
	st := &schemaPackStub{
		compiled: []map[string]any{
			{"name": "Employee", "parent": "Person", "schemaId": "pack-1", "ancestors": []string{"Person", "Node"}},
			{"name": "Person", "schemaId": "pack-1", "ancestors": []string{"Node"}},
			{"name": "Team", "schemaId": "pack-1", "ancestors": []string{"Node"}},
		},
		pack:      []map[string]any{{"name": "Employee", "parent": "Person"}, {"name": "Person"}},
		count:     7,
		countType: "Employee",
	}
	srv := httptest.NewServer(st.handler(t))
	defer srv.Close()
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: NewMemoryClient(srv.URL, "proj")}
	e := echo.New()
	e.POST("/schema/object-types/:name", s.uiSchemaObjectTypeUpdate)

	rec := schemaFormPost(e, "/schema/object-types/Employee", url.Values{"parent_set": {"1"}, "parent": {"Team"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("re-parent must not be blocked: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "reparented=7") {
		t.Errorf("redirect %q must carry the live-object count", loc)
	}
	// The write landed with the new parent.
	if p := strAny(st.putObjectType(t, "Employee")["parent"]); p != "Team" {
		t.Errorf("written parent = %q, want Team", p)
	}

	// Following the redirect shows the warning. The detail page renders the app
	// shell, so it runs against the in-process fake rather than the pack stub.
	f := &fakeMemory{compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Employee", Parent: "Team", SchemaID: "pack-1"},
	}}}
	s2 := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e2 := echo.New()
	e2.GET("/schema/object-types/:name", s2.uiSchemaObjectType)
	detail := httptest.NewRecorder()
	e2.ServeHTTP(detail, httptest.NewRequest(http.MethodGet, loc, nil))
	if detail.Code != http.StatusOK {
		t.Fatalf("detail: status = %d", detail.Code)
	}
	body := detail.Body.String()
	if !strings.Contains(body, "7 live objects") || !strings.Contains(body, "Stored data is unchanged") {
		t.Errorf("detail page missing the re-parent warning: %s", body)
	}
}

// TestRootTypeNameRequiresACommonTerminal pins the root derivation's fallback:
// when no type declares itself unparented, the root is named only if every chain
// ends at the same terminal AND something corroborates it — a projected row that
// declares it, or a type whose empty parent makes it structural. A chain ending
// somewhere else must not be out-voted by the most common terminal.
func TestRootTypeNameRequiresACommonTerminal(t *testing.T) {
	// The normal case: an unparented type's chain ends at the root by contract.
	normal := []CompiledType{
		{Name: "Person", Parent: "", Ancestors: []string{"Node"}},
		{Name: "Employee", Parent: "Person", Ancestors: []string{"Person", "Node"}},
	}
	if got := rootTypeName(normal); got != "Node" {
		t.Errorf("normal: root = %q, want Node", got)
	}

	// No unparented type, but every chain ends at Node and a projected row names
	// it as its declared parent: catalogue ancestors chain up to the root.
	projected := []CompiledType{
		{Name: "Record", Parent: "Node", Projected: true, Ancestors: []string{"Node"}},
		{Name: "Dataset", Parent: "Record", Projected: true, Ancestors: []string{"Record", "Node"}},
		{Name: "Table", Parent: "Dataset", Ancestors: []string{"Dataset", "Record", "Node"}},
	}
	if got := rootTypeName(projected); got != "Node" {
		t.Errorf("projected: root = %q, want Node", got)
	}

	// A single shared terminal with nothing corroborating it is not proven.
	unproven := []CompiledType{
		{Name: "Table", Parent: "Dataset", Ancestors: []string{"Dataset", "Record"}},
	}
	if got := rootTypeName(unproven); got != "" {
		t.Errorf("unproven: root = %q, want empty", got)
	}

	// Chains that end differently cannot share a root, so there is no name — the
	// old most-common-terminal fallback would have named one of them.
	disagree := []CompiledType{
		{Name: "A", Parent: "B", Ancestors: []string{"B", "Node"}},
		{Name: "C", Parent: "D", Ancestors: []string{"D", "Gone"}},
	}
	if got := rootTypeName(disagree); got != "" {
		t.Errorf("disagree: root = %q, want empty", got)
	}

	// Corroboration does not rescue disagreeing chains: a projected row naming
	// one chain's terminal must not make the header claim a root that is not an
	// ancestor of every type.
	disagreeProjected := append(disagree[:len(disagree):len(disagree)],
		CompiledType{Name: "P", Parent: "Node", Projected: true, Ancestors: []string{"Node"}})
	if got := rootTypeName(disagreeProjected); got != "" {
		t.Errorf("disagree+projected: root = %q, want empty", got)
	}
}

// TestObjectTypeTreeHeaderFallsBackWithoutDerivableRoot pins the reader-facing
// half of the same rule: an unprovable root renders a generic header label, and
// says so, instead of asserting a root the data cannot prove.
func TestObjectTypeTreeHeaderFallsBackWithoutDerivableRoot(t *testing.T) {
	types := []CompiledType{
		{Name: "A", Label: "A", Parent: "B", Ancestors: []string{"B", "Node"}},
		{Name: "C", Label: "C", Parent: "D", Ancestors: []string{"D", "Gone"}},
	}
	doc := parseDOM(t, renderHTML(t, SchemaPage(&SchemaListView{Compiled: &CompiledSchemaTypes{ObjectTypes: types}}, nil)))
	header := findElementByAttr(doc, "data-testid", "schema-type-tree-root")
	if header == nil {
		t.Fatal("tree header missing")
	}
	if got := attrOf(header, "data-schema-root-type"); got != "" {
		t.Errorf("root marker = %q, want empty when the data proves no root", got)
	}
	text := nodeText(header)
	if !strings.Contains(text, "Top-level types") {
		t.Errorf("header must fall back to a generic label, got %q", text)
	}
	if strings.Contains(text, "Reserved root type") {
		t.Error("header must not claim a reserved root the data does not prove")
	}
}

// TestObjectTypeTreeNamesAParentCycle pins finding 2: a cycle is its own
// outcome, not a missing parent — the parent is present, which is exactly why
// the attach pass cannot use it. One member is promoted (the lexicographically
// smallest, so the same data always yields the same tree) and the row explains
// the cycle.
func TestObjectTypeTreeNamesAParentCycle(t *testing.T) {
	types := []CompiledType{
		{Name: "X", Label: "X", Parent: "Y", Ancestors: []string{"Y"}},
		{Name: "Y", Label: "Y", Parent: "X", Ancestors: []string{"X"}},
		{Name: "Z", Label: "Z", Parent: "Y", Ancestors: []string{"Y", "X"}},
	}
	// Deterministic: the promoted member is X every time.
	if got := buildObjectTypeTree(types); len(got.Roots) != 1 || got.Roots[0].Type.Name != "X" {
		t.Fatalf("promoted root = %v, want X", rootNames(got))
	}

	doc := parseDOM(t, renderHTML(t, SchemaPage(&SchemaListView{Compiled: &CompiledSchemaTypes{ObjectTypes: types}}, nil)))
	x := schemaCardFor(t, doc, "X")
	if got := attrOf(x, "data-schema-cycle"); got != "Y" {
		t.Errorf("X cycle marker = %q, want its declared parent Y", got)
	}
	if got := attrOf(x, "data-schema-missing-parent"); got != "" {
		t.Errorf("a cycle must not also be marked as a missing parent (got %q)", got)
	}
	xText := nodeText(x)
	if !strings.Contains(xText, "forms a parent cycle") {
		t.Errorf("X must explain the cycle: %q", xText)
	}
	if strings.Contains(xText, "not in this project") {
		t.Error("a cycle must not be reported as a parent that is not in the project")
	}
	if !strings.Contains(xText, "Parent cycle") {
		t.Errorf("X must carry the Parent cycle badge: %q", xText)
	}

	// The rest of the cycle still attaches, so nothing is lost.
	y := findElementByAttr(doc, "data-schema-type", "Y")
	if y == nil || attrOf(y, "data-schema-depth") != "1" {
		t.Fatalf("Y must hang under X at depth 1: %s", nodeDesc(y))
	}
	if got := attrOf(schemaCardFor(t, doc, "Y"), "data-schema-cycle"); got != "" {
		t.Errorf("Y must not be promoted too (cycle marker %q)", got)
	}
	z := findElementByAttr(doc, "data-schema-type", "Z")
	if z == nil || attrOf(z, "data-schema-depth") != "2" {
		t.Fatalf("Z must hang under Y at depth 2: %s", nodeDesc(z))
	}
}

// rootNames lists a tree's promoted top-level names, for failure messages.
func rootNames(tree objectTypeTree) []string {
	out := make([]string, 0, len(tree.Roots))
	for _, r := range tree.Roots {
		out = append(out, r.Type.Name)
	}
	return out
}

// TestObjectTypeTreePromotesTheSameCycleMemberInAnyOrder pins the property the
// cycle outcome rests on: promotion is by name, not by the order the compiled
// rows happen to arrive in. This fixture's first row is the *largest* member, so
// promoting the first element of the cycle path would promote Gamma.
func TestObjectTypeTreePromotesTheSameCycleMemberInAnyOrder(t *testing.T) {
	// Gamma → Beta → Alpha → Gamma, emitted with Gamma first.
	types := []CompiledType{
		{Name: "Gamma", Label: "Gamma", Parent: "Beta", Ancestors: []string{"Node"}},
		{Name: "Beta", Label: "Beta", Parent: "Alpha", Ancestors: []string{"Node"}},
		{Name: "Alpha", Label: "Alpha", Parent: "Gamma", Ancestors: []string{"Node"}},
	}
	tree := buildObjectTypeTree(types)
	if len(tree.Roots) != 1 || tree.Roots[0].Type.Name != "Alpha" {
		t.Fatalf("promoted root = %v, want Alpha (the smallest member) whatever the input order", rootNames(tree))
	}
	if got := attrOf(schemaCardFor(t, parseDOM(t, renderHTML(t, SchemaPage(
		&SchemaListView{Compiled: &CompiledSchemaTypes{ObjectTypes: types}}, nil))), "Alpha"), "data-schema-cycle"); got != "Gamma" {
		t.Errorf("Alpha cycle marker = %q, want its declared parent Gamma", got)
	}

	// The same cycle in another order promotes the same member.
	reordered := buildObjectTypeTree([]CompiledType{types[2], types[0], types[1]})
	if len(reordered.Roots) != 1 || reordered.Roots[0].Type.Name != "Alpha" {
		t.Fatalf("reordered: promoted root = %v, want Alpha", rootNames(reordered))
	}

	// The rest of the cycle still attaches beneath the promoted member.
	if kids := tree.Roots[0].Children; len(kids) != 1 || kids[0].Type.Name != "Beta" {
		t.Fatalf("Alpha children = %v, want Beta", rootNames(objectTypeTree{Roots: kids}))
	}
}

// TestObjectTypeTreeStatesShadowedDeclarations pins minor 4: a shadowed
// (losing) duplicate is dropped from the tree, but the drop is stated so the
// reader knows a declaration exists and is not shown. With none shadowed the
// note is absent, so the page does not cry wolf.
func TestObjectTypeTreeStatesShadowedDeclarations(t *testing.T) {
	view := &SchemaListView{
		Compiled:            &CompiledSchemaTypes{ObjectTypes: []CompiledType{{Name: "Person", Ancestors: []string{"Node"}}}},
		ShadowedObjectTypes: 2,
	}
	doc := parseDOM(t, renderHTML(t, SchemaPage(view, nil)))
	note := findElementByAttr(doc, "data-testid", "schema-type-tree-shadowed")
	if note == nil {
		t.Fatal("shadowed declarations were dropped without a word")
	}
	if !strings.Contains(nodeText(note), "2 shadowed declarations are hidden here") {
		t.Errorf("shadowed note text = %q", nodeText(note))
	}

	clear := renderHTML(t, SchemaPage(&SchemaListView{
		Compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{{Name: "Person", Ancestors: []string{"Node"}}}},
	}, nil))
	if strings.Contains(clear, "shadowed declaration") {
		t.Error("the shadowed note must be absent when nothing is shadowed")
	}
}

// TestObjectTypeTreeNamesProjectOwnedPack pins the provenance the tree redesign
// must keep: a project-authored type has no blueprint badge, and the origin
// heading that used to carry its pack is gone, so its row must still name — and
// link — the schema pack that owns it, in the summary where a reader sees it
// without opening the card. A blueprint-derived type keeps its blueprint badge
// (never a pack badge), and a projected ancestor claims no pack of its own.
func TestObjectTypeTreeNamesProjectOwnedPack(t *testing.T) {
	types := []CompiledType{
		{Name: "Person", Label: "Person", SchemaName: "project-schema-overrides", SchemaVersion: "1.0.0", SchemaID: "pack-overrides", Ancestors: []string{"Node"}},
		{Name: "Company", Label: "Company", SchemaName: "personal-memory", SchemaVersion: "1.0.0", SchemaID: "pack-memory", Ancestors: []string{"Node"}},
		{Name: "Dataset", Label: "Dataset", Projected: true, SchemaName: "catalogue", SchemaVersion: "2.0.0", SchemaID: "pack-catalogue", Ancestors: []string{"Node"}},
	}
	prov := map[string]*ProvenanceInfo{
		"object:Company": {BlueprintID: "bp1", BlueprintName: "personal-memory", BlueprintVersion: "1.0.0"},
	}
	doc := parseDOM(t, renderHTML(t, SchemaPage(&SchemaListView{
		Compiled:   &CompiledSchemaTypes{ObjectTypes: types},
		Provenance: prov,
	}, nil)))

	personCard := schemaCardFor(t, doc, "Person")
	if personCard == nil {
		t.Fatal("project-authored row missing")
	}
	summary := elementChild(personCard, "summary")
	link := findLinkHref(summary, "/schema/packs/pack-overrides")
	if link == nil {
		t.Fatal("a project-authored row must name and link the pack that owns it")
	}
	if !strings.Contains(nodeText(link), "project-schema-overrides v1.0.0") {
		t.Errorf("pack badge text = %q, want the pack name and version", nodeText(link))
	}
	if body := elementChild(personCard, "div"); findLinkHref(body, "/schema/packs/pack-overrides") != nil {
		t.Error("pack provenance must render in the summary, visible while the card is collapsed, not only in its body")
	}

	companyCard := schemaCardFor(t, doc, "Company")
	if findLinkHref(companyCard, "/blueprints/bp1") == nil {
		t.Error("a blueprint-derived row keeps its blueprint badge")
	}
	if findLinkHref(companyCard, "/schema/packs/pack-memory") != nil {
		t.Error("a blueprint-derived row must not also claim its pack: the blueprint badge is its origin")
	}

	if findLinkHref(doc, "/schema/packs/pack-catalogue") != nil {
		t.Error("a projected ancestor is not installed and has no pack of its own")
	}
}

// TestObjectTypeTreeKeepsShadowedNoteWhenRootsAreEmpty pins decision 7's
// corrected bound. The empty-state branch replaces the section's children, so
// gating it on the roots alone would swallow the shadowed note. The reachable
// roots-empty case is a compiled set whose only visible row is the reserved root
// itself (folded into the header), and the note must survive there; with nothing
// shadowed the empty card still renders.
func TestObjectTypeTreeKeepsShadowedNoteWhenRootsAreEmpty(t *testing.T) {
	html := renderHTML(t, SchemaPage(&SchemaListView{
		Compiled: &CompiledSchemaTypes{
			ObjectTypes:       []CompiledType{{Name: "Node", Ancestors: []string{"Node"}}},
			RelationshipTypes: []CompiledType{{Name: "knows", SourceType: "Person", TargetType: "Person"}},
		},
		ShadowedObjectTypes: 1,
	}, nil))
	if !strings.Contains(html, "1 shadowed declaration is hidden here") {
		t.Error("the shadowed note must render even when the tree has no roots")
	}
	if strings.Contains(html, "No Object types") {
		t.Error("an empty card must not replace the header and the shadowed note")
	}

	clear := renderHTML(t, SchemaPage(&SchemaListView{
		Compiled: &CompiledSchemaTypes{
			RelationshipTypes: []CompiledType{{Name: "knows", SourceType: "Person", TargetType: "Person"}},
		},
	}, nil))
	if !strings.Contains(clear, "No Object types") {
		t.Error("with no roots and nothing shadowed the empty card still renders")
	}
}

// TestUISchemaObjectTypeEditOffersProjectedAncestor pins minor 6 through the
// handler: a projected ancestor is a legal parent (it is in the compiled tree),
// so the picker offers it and says "ancestor only" rather than letting the user
// pick an installed-looking type that is not installed in this project.
func TestUISchemaObjectTypeEditOffersProjectedAncestor(t *testing.T) {
	f := &fakeMemory{compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Record", Parent: "", Ancestors: []string{"Node"}},
		{Name: "Dataset", Parent: "Record", Projected: true, Ancestors: []string{"Record", "Node"}},
		{Name: "Table", Parent: "Dataset", Ancestors: []string{"Dataset", "Record", "Node"}},
	}}}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/schema/object-types/:name/edit", s.uiSchemaObjectTypeEdit)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/schema/object-types/Table/edit", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `value="Dataset"`) {
		t.Error("a projected ancestor must be offered as a legal parent")
	}
	if !strings.Contains(body, "ancestor only") {
		t.Errorf("a projected parent option must say it is an ancestor only: %s", body)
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

// elementChild returns the first element child of n with the given tag name.
func elementChild(n *xhtml.Node, tag string) *xhtml.Node {
	if n == nil {
		return nil
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == xhtml.ElementNode && c.Data == tag {
			return c
		}
	}
	return nil
}

// findLinkHref returns the first anchor below n whose href ends with href, or
// nil when none does.
func findLinkHref(n *xhtml.Node, href string) *xhtml.Node {
	if n == nil {
		return nil
	}
	if n.Type == xhtml.ElementNode && n.Data == "a" && attrOf(n, "href") == href {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if found := findLinkHref(c, href); found != nil {
			return found
		}
	}
	return nil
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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// --- pack mutation client methods (task 1.2) ---

func TestMemoryClientCreateSchemaPack(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"pack-1","name":"my-pack","version":"2.0.0"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj")
	raw := json.RawMessage(`[{"name":"person","properties":{"name":{"type":"string"}}}]`)
	pack, err := m.CreateSchemaPack(context.Background(), &SchemaPackWriteRequest{
		Name: "my-pack", Version: "2.0.0", ObjectTypeSchemas: raw,
	})
	if err != nil {
		t.Fatalf("CreateSchemaPack: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/schemas" {
		t.Errorf("request = %s %s, want POST /api/schemas", gotMethod, gotPath)
	}
	if gotBody["name"] != "my-pack" || gotBody["version"] != "2.0.0" {
		t.Errorf("body name/version = %v / %v", gotBody["name"], gotBody["version"])
	}
	if _, ok := gotBody["object_type_schemas"]; !ok {
		t.Errorf("body missing object_type_schemas: %v", gotBody)
	}
	if pack.ID != "pack-1" {
		t.Errorf("created pack = %+v", pack)
	}
}

func TestMemoryClientUpdateSchemaPackPreservesUnrelatedTypes(t *testing.T) {
	var gotMethod, gotPath string
	var putBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"id":"pack-1","name":"p","version":"1.0.0","objectTypeSchemas":[{"name":"person","label":"Person","description":"old","properties":{"name":{"type":"string"}}},{"name":"task","properties":{"title":{"type":"string"}}}],"relationshipTypeSchemas":[{"name":"assigned_to","sourceType":"task","targetType":"person"}]}`)
			return
		}
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&putBody)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj")
	err := m.UpdateSchemaPack(context.Background(), "pack-1", ObjectTypeEdit{
		Name:        "person",
		Description: "new",
		Properties: map[string]any{
			"name": map[string]any{"type": "string"},
			"age":  map[string]any{"type": "number"},
		},
	})
	if err != nil {
		t.Fatalf("UpdateSchemaPack: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/schemas/pack-1" {
		t.Errorf("request = %s %s, want PUT /api/schemas/pack-1", gotMethod, gotPath)
	}
	if _, ok := putBody["relationship_type_schemas"]; ok {
		t.Errorf("partial update must not send relationship_type_schemas: %v", putBody)
	}
	if _, ok := putBody["name"]; ok {
		t.Errorf("partial update must not send pack name: %v", putBody)
	}
	raw, _ := json.Marshal(putBody["object_type_schemas"])
	var types []map[string]any
	if err := json.Unmarshal(raw, &types); err != nil {
		t.Fatalf("object_type_schemas decode: %v", err)
	}
	if len(types) != 2 {
		t.Fatalf("types = %d, want 2 (person + preserved task): %v", len(types), types)
	}
	byName := map[string]map[string]any{}
	for _, tp := range types {
		byName[strAny(tp["name"])] = tp
	}
	person := byName["person"]
	if person == nil || strAny(person["description"]) != "new" {
		t.Errorf("person = %v, want description new", person)
	}
	if strAny(person["label"]) != "Person" {
		t.Errorf("person label = %q, want preserved Person", strAny(person["label"]))
	}
	props, _ := person["properties"].(map[string]any)
	if _, ok := props["name"]; !ok {
		t.Errorf("person properties = %v, want name preserved", props)
	}
	if _, ok := props["age"]; !ok {
		t.Errorf("person properties = %v, want age added", props)
	}
	task := byName["task"]
	if task == nil || strAny(task["name"]) != "task" {
		t.Errorf("unrelated task type not preserved: %v", types)
	}
}

func TestMemoryClientAssignSchemaPack(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"assigned"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj")
	if err := m.AssignSchemaPack(context.Background(), "pack-override"); err != nil {
		t.Fatalf("AssignSchemaPack: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/schemas/projects/proj/assign" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotBody["schema_id"] != "pack-override" {
		t.Errorf("body = %v", gotBody)
	}
}

// TestMemoryClientDeleteSchemaPack pins the reject call: a 204 from
// DELETE /api/schemas/:id is success, so the gateway treats the pack as gone
// rather than as a failed write with an unreadable (empty) body.
func TestMemoryClientDeleteSchemaPack(t *testing.T) {
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj")
	if err := m.DeleteSchemaPack(context.Background(), "pack-override"); err != nil {
		t.Fatalf("DeleteSchemaPack: %v", err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/schemas/pack-override" {
		t.Errorf("request = %s %s, want DELETE /api/schemas/pack-override", gotMethod, gotPath)
	}
}

// --- blueprint derivation client methods (task 1.3) ---

func TestMemoryClientUpdateBlueprint(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"bp1","name":"derived","version":"2.0.0","status":"draft"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj")
	rec, err := m.UpdateBlueprint(context.Background(), "bp1", &UpdateBlueprintRequest{
		Name: "derived", Version: "2.0.0", Manifest: json.RawMessage(`{"packs":[{"name":"derived","version":"2.0.0"}]}`),
	})
	if err != nil {
		t.Fatalf("UpdateBlueprint: %v", err)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/blueprints/bp1" {
		t.Errorf("request = %s %s, want PUT /api/blueprints/bp1", gotMethod, gotPath)
	}
	if _, ok := gotBody["manifest"]; !ok {
		t.Errorf("body missing manifest: %v", gotBody)
	}
	if rec.ID != "bp1" {
		t.Errorf("record = %+v", rec)
	}
}

func TestMemoryClientCreateBlueprintVersion(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"bp2","name":"derived","version":"2.0.0","status":"draft"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj")
	rec, err := m.CreateBlueprintVersion(context.Background(), "bp1", &CreateBlueprintVersionRequest{Version: "2.0.0"})
	if err != nil {
		t.Fatalf("CreateBlueprintVersion: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/blueprints/bp1/versions" {
		t.Errorf("request = %s %s, want POST /api/blueprints/bp1/versions", gotMethod, gotPath)
	}
	if gotBody["version"] != "2.0.0" {
		t.Errorf("body = %v", gotBody)
	}
	if rec.ID != "bp2" {
		t.Errorf("record = %+v", rec)
	}
}

// --- copy-on-write override pack (task 1.4) ---

func TestUpsertOverrideTypeFirstCreatesAndAssigns(t *testing.T) {
	f := &fakeMemory{createdSchemaPackRes: &BlueprintSchema{ID: "pack-new"}}
	s := &Server{memory: f}
	edit := ObjectTypeEdit{
		Name:        "person",
		Description: "edited",
		Properties:  map[string]any{"name": map[string]any{"type": "string"}},
	}
	if err := s.upsertOverrideType(context.Background(), edit); err != nil {
		t.Fatalf("upsertOverrideType: %v", err)
	}
	if f.createdSchemaPack == nil {
		t.Fatal("expected CreateSchemaPack on first override")
	}
	if f.createdSchemaPack.Name != overridePackName || f.createdSchemaPack.Version != overridePackVersion {
		t.Errorf("created pack = %+v, want %s@%s", f.createdSchemaPack, overridePackName, overridePackVersion)
	}
	if len(f.assignedSchemaPacks) != 1 || f.assignedSchemaPacks[0] != "pack-new" {
		t.Errorf("assigned = %v, want [pack-new]", f.assignedSchemaPacks)
	}
	if f.updatedSchemaPackID != "" {
		t.Errorf("unexpected UpdateSchemaPack on %q", f.updatedSchemaPackID)
	}
}

func TestUpsertOverrideTypeRepeatUpdatesExisting(t *testing.T) {
	// A blueprint pack is present in the catalog; the override helper must touch
	// only the override pack, never the blueprint's original pack.
	f := &fakeMemory{schemas: []SchemaInfo{
		{ID: "pack-blueprint", Name: "personal-memory", Version: "1.0.0", ProjectID: "proj"},
		{ID: "pack-override", Name: overridePackName, Version: overridePackVersion, ProjectID: "proj"},
	}}
	s := &Server{memory: f}
	if err := s.upsertOverrideType(context.Background(), ObjectTypeEdit{Name: "person", Description: "edited"}); err != nil {
		t.Fatalf("upsertOverrideType: %v", err)
	}
	if f.updatedSchemaPackID != "pack-override" {
		t.Errorf("updated pack = %q, want pack-override", f.updatedSchemaPackID)
	}
	if f.updatedSchemaPackID == "pack-blueprint" {
		t.Error("must not mutate the blueprint's original pack")
	}
	if f.createdSchemaPack != nil {
		t.Errorf("unexpected CreateSchemaPack on repeat: %+v", f.createdSchemaPack)
	}
	if len(f.assignedSchemaPacks) != 0 {
		t.Errorf("unexpected assign on repeat: %v", f.assignedSchemaPacks)
	}
}

// --- provenance resolver (task 1.5) ---

func provenanceFakeMemory(t *testing.T, records ...*BlueprintRecord) *fakeMemory {
	t.Helper()
	f := &fakeMemory{blueprintByID: map[string]*BlueprintRecord{}}
	for _, rec := range records {
		f.blueprintByID[rec.ID] = rec
		f.appliedBlueprints = append(f.appliedBlueprints, AppliedBlueprint{
			BlueprintID: rec.ID, Name: rec.Name, Version: rec.Version,
		})
	}
	return f
}

func blueprintWithPack(t *testing.T, id, name, version, packName, packVersion string) *BlueprintRecord {
	t.Helper()
	manifest, err := json.Marshal(blueprintManifest{Packs: []blueprintPack{{Name: packName, Version: packVersion}}})
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	return &BlueprintRecord{ID: id, Name: name, Version: version, Manifest: manifest}
}

func TestBuildProvenanceIndex(t *testing.T) {
	f := provenanceFakeMemory(t, blueprintWithPack(t, "bp1", "personal-memory", "1.0.0", "personal-memory", "1.0.0"))
	s := &Server{memory: f}
	index := s.buildProvenanceIndex(context.Background())

	derived := provenanceFor(index, CompiledType{Name: "person", SchemaName: "personal-memory", SchemaVersion: "1.0.0"})
	if derived == nil {
		t.Fatal("expected blueprint-derived match")
	}
	if derived.BlueprintID != "bp1" || derived.BlueprintName != "personal-memory" || derived.BlueprintVersion != "1.0.0" {
		t.Errorf("derived = %+v", derived)
	}

	if miss := provenanceFor(index, CompiledType{Name: "note", SchemaName: "agent-notes", SchemaVersion: "1.0.0"}); miss != nil {
		t.Errorf("project-authored type should have no provenance, got %+v", miss)
	}

	if vm := provenanceFor(index, CompiledType{Name: "person", SchemaName: "personal-memory", SchemaVersion: "2.0.0"}); vm != nil {
		t.Errorf("version mismatch should have no provenance, got %+v", vm)
	}

	if bare := provenanceFor(index, CompiledType{Name: "bare"}); bare != nil {
		t.Errorf("empty schema name should have no provenance, got %+v", bare)
	}
}

func TestBuildProvenanceIndexAmbiguous(t *testing.T) {
	f := provenanceFakeMemory(t,
		blueprintWithPack(t, "bp1", "blueprint-a", "1.0.0", "shared-pack", "1.0.0"),
		blueprintWithPack(t, "bp2", "blueprint-b", "1.0.0", "shared-pack", "1.0.0"),
	)
	s := &Server{memory: f}
	index := s.buildProvenanceIndex(context.Background())
	p := provenanceFor(index, CompiledType{Name: "person", SchemaName: "shared-pack", SchemaVersion: "1.0.0"})
	if p == nil {
		t.Fatal("expected a provenance entry")
	}
	if !p.Ambiguous {
		t.Errorf("expected Ambiguous=true, got %+v", p)
	}
	if p.BlueprintID != "bp1" {
		t.Errorf("first blueprint should win, got %+v", p)
	}
}

// --- effective-type manifest assembly (task 1.6) ---

func TestBuildDerivedManifestEffectiveTypes(t *testing.T) {
	compiled := &CompiledSchemaTypes{
		ObjectTypes: []CompiledType{
			{Name: "person", Label: "Person", Description: "a person", Properties: json.RawMessage(`{"name":{"type":"string"}}`), SchemaName: "personal-memory"},
			{Name: "person", Description: "shadowed until uuid", Shadowed: true},
			{Name: "task"},
		},
		RelationshipTypes: []CompiledType{
			{Name: "assigned_to", SourceType: "task", TargetType: "person"},
			{Name: "assigned_to", SourceType: "other", TargetType: "other", Shadowed: true},
		},
	}
	raw, err := buildDerivedManifest("derived", "1.0.0", "notes", compiled)
	if err != nil {
		t.Fatalf("buildDerivedManifest: %v", err)
	}
	var m blueprintManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("manifest decode: %v", err)
	}
	if len(m.Packs) != 1 {
		t.Fatalf("packs = %d, want 1", len(m.Packs))
	}
	pack := m.Packs[0]
	if pack.Name != "derived" || pack.Version != "1.0.0" {
		t.Errorf("pack identity = %s@%s", pack.Name, pack.Version)
	}
	if len(pack.ObjectTypes) != 2 {
		t.Fatalf("object types = %d, want 2 (person + task, no shadowed): %v", len(pack.ObjectTypes), pack.ObjectTypes)
	}
	if len(pack.RelationshipTypes) != 1 {
		t.Fatalf("relationship types = %d, want 1 (no shadowed): %v", len(pack.RelationshipTypes), pack.RelationshipTypes)
	}
	if got := strAny(pack.ObjectTypes[0]["label"]); got != "Person" {
		t.Errorf("person label = %q", got)
	}
	if _, ok := pack.ObjectTypes[0]["properties"]; !ok {
		t.Errorf("person properties missing: %v", pack.ObjectTypes[0])
	}
	if strAny(pack.RelationshipTypes[0]["sourceType"]) != "task" {
		t.Errorf("relationship source = %v", pack.RelationshipTypes[0])
	}
}

func TestBuildDerivedManifestNothing(t *testing.T) {
	_, err := buildDerivedManifest("x", "1.0.0", "", &CompiledSchemaTypes{
		ObjectTypes: []CompiledType{{Name: "only", Shadowed: true}},
	})
	if !errors.Is(err, errNothingToDerive) {
		t.Fatalf("err = %v, want errNothingToDerive", err)
	}
}

// TestObjectTypeMapFromEditUI covers the new-type (override pack) form: the
// type-level ui block is emitted only when an icon or color is set.
func TestObjectTypeMapFromEditUI(t *testing.T) {
	withUI := objectTypeMapFromEdit(ObjectTypeEdit{
		Name: "person", Icon: "lucide--user", Color: "#4F46E5",
		Properties: map[string]any{"name": map[string]any{"type": "string", "widget": "input"}},
	})
	ui, ok := withUI["ui"].(map[string]any)
	if !ok || ui["icon"] != "lucide--user" || ui["color"] != "#4F46E5" {
		t.Fatalf("ui = %v, want icon+color", withUI["ui"])
	}

	plain := objectTypeMapFromEdit(ObjectTypeEdit{Name: "person"})
	if _, ok := plain["ui"]; ok {
		t.Fatalf("ui present without icon/color: %v", plain)
	}
}

// TestApplyObjectTypeEditMergesUIPreservingExtras asserts an edit sets the ui
// icon, clears a blank color, keeps unrelated ui keys and the type's other
// keys, and writes the per-property widget.
func TestApplyObjectTypeEditMergesUIPreservingExtras(t *testing.T) {
	types := []map[string]any{
		{
			"name": "person", "label": "Person", "description": "old",
			"ui":         map[string]any{"color": "#111", "size": "lg"},
			"embedding":  map[string]any{"model": "m"},
			"properties": map[string]any{"name": map[string]any{"type": "string"}},
		},
		{"name": "task", "properties": map[string]any{"title": map[string]any{"type": "string"}}},
	}
	edit := ObjectTypeEdit{
		Name: "person", Description: "new", Icon: "lucide--user",
		Properties: map[string]any{"name": map[string]any{"type": "string", "widget": "input"}},
	}
	out := applyObjectTypeEdit(types, edit)
	if len(out) != 2 {
		t.Fatalf("types = %d, want 2 (unrelated preserved)", len(out))
	}

	var person map[string]any
	for _, m := range out {
		if strAny(m["name"]) == "person" {
			person = m
		}
	}
	if person == nil {
		t.Fatal("person missing")
	}
	if strAny(person["description"]) != "new" {
		t.Errorf("description = %q", person["description"])
	}
	if _, ok := person["embedding"].(map[string]any); !ok {
		t.Errorf("embedding not preserved: %v", person)
	}
	ui, _ := person["ui"].(map[string]any)
	if ui["icon"] != "lucide--user" {
		t.Errorf("ui icon = %v, want lucide--user", ui["icon"])
	}
	if _, ok := ui["color"]; ok {
		t.Errorf("blank color must clear the ui key: %v", ui)
	}
	if ui["size"] != "lg" {
		t.Errorf("unrelated ui key not preserved: %v", ui)
	}
	props, _ := person["properties"].(map[string]any)
	nameProp, _ := props["name"].(map[string]any)
	if nameProp["widget"] != "input" {
		t.Errorf("widget = %v, want input", nameProp["widget"])
	}
}

// TestApplyObjectTypeEditDropsEmptiedUI asserts clearing both icon and color
// removes the ui key entirely rather than leaving an empty block.
func TestApplyObjectTypeEditDropsEmptiedUI(t *testing.T) {
	types := []map[string]any{
		{"name": "person", "ui": map[string]any{"icon": "lucide--user", "color": "#111"}},
	}
	out := applyObjectTypeEdit(types, ObjectTypeEdit{Name: "person"})
	if _, ok := out[0]["ui"]; ok {
		t.Fatalf("ui should be dropped when emptied: %v", out[0])
	}
}

// TestApplyObjectTypeEditParent pins the map-level parent contract the pack
// write depends on, because the handler-level test can only see the edit struct:
// a submitted parent sets the key, a submitted empty parent is a clear that
// deletes the key (the pack merge would otherwise keep the stale edge), and an
// edit that omits the parent field must leave every stored edge alone — an
// absent parent_set is not a clear.
func TestApplyObjectTypeEditParent(t *testing.T) {
	base := func() []map[string]any {
		return []map[string]any{
			{"name": "Employee", "parent": "Person"},
			{"name": "Team", "parent": "Person"},
			{"name": "Person"},
		}
	}
	find := func(t *testing.T, types []map[string]any, name string) map[string]any {
		t.Helper()
		for _, m := range types {
			if strAny(m["name"]) == name {
				return m
			}
		}
		t.Fatalf("type %q missing from %v", name, types)
		return nil
	}

	// Set: the submitted parent replaces the stored edge.
	out := applyObjectTypeEdit(base(), ObjectTypeEdit{Name: "Employee", Parent: "Org", ParentSet: true})
	if got := strAny(find(t, out, "Employee")["parent"]); got != "Org" {
		t.Errorf("set: Employee parent = %q, want Org", got)
	}

	// Clear: an explicit empty parent deletes the key. It must not become an
	// empty string, which the server would not read as "no declared parent".
	out = applyObjectTypeEdit(base(), ObjectTypeEdit{Name: "Employee", Parent: "", ParentSet: true})
	if p, ok := find(t, out, "Employee")["parent"]; ok {
		t.Errorf("clear: Employee parent still present (%v), want the key deleted", p)
	}

	// Absent: no parent_set submitted leaves the stored edge and every other
	// type's edge untouched.
	out = applyObjectTypeEdit(base(), ObjectTypeEdit{Name: "Employee", Description: "new"})
	if got := strAny(find(t, out, "Employee")["parent"]); got != "Person" {
		t.Errorf("absent: Employee parent = %q, want Person preserved", got)
	}
	if got := strAny(find(t, out, "Team")["parent"]); got != "Person" {
		t.Errorf("absent: Team parent = %q, want Person preserved", got)
	}
}

// TestObjectTypeMapFromEditCarriesParent pins the new-type (override pack) form:
// a submitted parent is emitted, and an absent or emptied parent emits no key so
// the new type hangs at the top level instead of declaring a phantom parent.
func TestObjectTypeMapFromEditCarriesParent(t *testing.T) {
	withParent := objectTypeMapFromEdit(ObjectTypeEdit{Name: "Employee", Parent: "Person", ParentSet: true})
	if got := strAny(withParent["parent"]); got != "Person" {
		t.Errorf("parent = %q, want Person", got)
	}
	for _, edit := range []ObjectTypeEdit{
		{Name: "Employee"},
		{Name: "Employee", Parent: "", ParentSet: true},
	} {
		if _, ok := objectTypeMapFromEdit(edit)["parent"]; ok {
			t.Errorf("edit %+v emitted a parent key, want none", edit)
		}
	}
}

// TestCompiledTypeMapCarriesParent pins the derive/blueprint path: the compiled
// type's declared parent survives into the manifest map, and an unparented type
// emits no key.
func TestCompiledTypeMapCarriesParent(t *testing.T) {
	if got := strAny(compiledTypeMap(CompiledType{Name: "Employee", Parent: "Person"}, false)["parent"]); got != "Person" {
		t.Errorf("parent = %q, want Person", got)
	}
	if _, ok := compiledTypeMap(CompiledType{Name: "Person"}, false)["parent"]; ok {
		t.Error("an unparented type must emit no parent key")
	}
}

// mergePropertyEdits keeps the per-property JSON-Schema keys the schema editor
// does not render (enum, default, x-embedding-target, …) and applies the
// editor's own fields on top; the editor's property set is a full replacement,
// so a property dropped from the form disappears.
func TestMergePropertyEdits(t *testing.T) {
	raw := json.RawMessage(`{
		"topic":{"type":"string","enum":["a","b"],"default":"a","x-embedding-target":true,"title":"Old name"},
		"gone":{"type":"string","enum":["x"]},
		"plain":{"type":"string"}
	}`)
	edits := map[string]any{
		"topic": map[string]any{"type": "string", "title": "New name", "description": "why"},
		"plain": map[string]any{"type": "number"},
		"added": map[string]any{"type": "url"},
	}

	out := mergePropertyEdits(raw, edits)

	topic, _ := out["topic"].(map[string]any)
	if topic["title"] != "New name" || topic["description"] != "why" {
		t.Errorf("editor fields not applied: %v", topic)
	}
	if def, _ := topic["default"].(string); def != "a" {
		t.Errorf("unmanaged default not preserved: %v", topic)
	}
	if target, _ := topic["x-embedding-target"].(bool); !target {
		t.Errorf("x-embedding-target not preserved: %v", topic)
	}
	if enum, _ := topic["enum"].([]any); len(enum) != 2 {
		t.Errorf("enum not preserved: %v", topic)
	}

	if _, ok := out["gone"]; ok {
		t.Error("a property removed from the form must be dropped")
	}
	if plain, _ := out["plain"].(map[string]any); plain["type"] != "number" {
		t.Errorf("changed type = %v, want number", plain["type"])
	}
	if added, _ := out["added"].(map[string]any); added["type"] != "url" {
		t.Errorf("added property = %v", added["type"])
	}

	// A brand-new type has no existing definitions to carry over.
	if got := mergePropertyEdits(nil, edits); len(got) != len(edits) {
		t.Errorf("empty raw = %v, want edits unchanged", got)
	}

	// A nil edits map means "no properties submitted", so the type's properties
	// must be left alone (applyObjectTypeEdit only replaces a non-nil map); an
	// empty non-nil map is the "remove every property" case.
	if got := mergePropertyEdits(raw, nil); got != nil {
		t.Errorf("nil edits = %v, want nil", got)
	}
	if got := mergePropertyEdits(raw, map[string]any{}); got == nil || len(got) != 0 {
		t.Errorf("empty edits = %v, want an empty non-nil map", got)
	}
}

// formContext builds an echo context from a parsed form body.
func formContext(t *testing.T, target string, form url.Values) echo.Context {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	if err := req.ParseForm(); err != nil {
		t.Fatalf("parse form: %v", err)
	}
	return echo.New().NewContext(req, httptest.NewRecorder())
}

// The editor's label field persists as the property's JSON-Schema `title`, and
// an empty label persists no title at all.
func TestObjectTypeEditFormCarriesPropertyTitle(t *testing.T) {
	form := url.Values{
		"description":          {"a person"},
		"property_name":        {"owner_notes", "age"},
		"property_label":       {"Owner notes", "  "},
		"property_type":        {"string", "number"},
		"property_widget":      {"", ""},
		"property_description": {"", ""},
		"property_required":    {"", ""},
	}
	edit := objectTypeEditFromForm("person", formContext(t, "/schema/object-types/person", form))

	owner, _ := edit.Properties["owner_notes"].(map[string]any)
	if owner["title"] != "Owner notes" {
		t.Errorf("owner_notes title = %v, want Owner notes", owner["title"])
	}
	age, _ := edit.Properties["age"].(map[string]any)
	if _, ok := age["title"]; ok {
		t.Errorf("blank label must not persist a title: %v", age)
	}
}

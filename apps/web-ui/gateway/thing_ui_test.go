package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

func thingCompiled() *CompiledSchemaTypes {
	return &CompiledSchemaTypes{
		Root: &CompiledType{
			Name:        "Thing",
			Label:       "Thing",
			Description: "The general object.",
			Properties:  json.RawMessage(`{"name":{"type":"string"},"description":{"type":"string"},"url":{"type":"string"}}`),
			Required:    []string{"name"},
		},
		ObjectTypes: []CompiledType{
			{Name: "Person", Label: "Person", Properties: json.RawMessage(`{"name":{"type":"string"},"role":{"type":"string"}}`)},
		},
	}
}

func TestSchemaPageShowsThingRoot(t *testing.T) {
	f := &fakeMemory{compiled: thingCompiled()}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/schema", s.uiSchema)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/schema", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-schema-root-type="Thing"`,
		"General object — the implicit root type",
		"The general object.",
		`data-testid="schema-root-properties"`,
		"Validated core properties",
		"Any additional top-level property is allowed",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("schema page missing %q", want)
		}
	}
}

func TestBuildObjectTypeTreeWithRootPrefersDescriptor(t *testing.T) {
	root := &CompiledType{Name: "Thing"}
	tree := buildObjectTypeTreeWithRoot(root, nil)
	if tree.RootName != "Thing" {
		t.Errorf("RootName = %q, want Thing", tree.RootName)
	}
	if tree.Root == nil {
		t.Fatal("Root descriptor dropped")
	}
	// The legacy data-derived fallback must keep working when no descriptor is
	// sent (older server / fixture).
	legacy := buildObjectTypeTreeWithRoot(nil, []CompiledType{{Name: "A", Ancestors: []string{"Node"}}})
	if legacy.RootName != "Node" {
		t.Errorf("legacy RootName = %q, want Node", legacy.RootName)
	}
}

func TestObjectPickerOffersThingGeneralObject(t *testing.T) {
	types := objectPickerTypes(thingCompiled())
	if len(types) != 2 {
		t.Fatalf("picker types = %d, want 2 (Thing + Person)", len(types))
	}
	if types[0].Name != "Thing" || types[0].Label != "Thing — general object" {
		t.Errorf("first option = %+v, want Thing — general object", types[0])
	}
}

func TestUIObjectNewThingShowsCoreAndFreeProperties(t *testing.T) {
	f := &fakeMemory{compiled: thingCompiled()}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/objects/new", s.uiObjectNew)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/objects/new?type=Thing", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Thing — general object",
		`value="Thing"`,
		`name="prop_name"`,
		`name="prop_description"`,
		`name="prop_url"`,
		`data-testid="object-free-property-fields"`,
		`name="new_prop_key"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("new Thing form missing %q", want)
		}
	}
}

func TestUIObjectCreateThingAcceptsFreeProperty(t *testing.T) {
	f := &fakeMemory{compiled: thingCompiled(), createObjectResult: &GraphObject{ID: "o-new"}}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/objects", s.uiObjectCreate)

	form := url.Values{}
	form.Set("type", "Thing")
	form.Set("name", "Ada")
	form.Set("prop_description", "A person")
	form.Set("new_prop_key", "role")
	form.Set("new_prop_value", "engineer")
	req := httptest.NewRequest(http.MethodPost, "/objects", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/objects/o-new" {
		t.Fatalf("status=%d location=%q, want 303 /objects/o-new", rec.Code, rec.Header().Get("Location"))
	}
	got := f.lastCreateObjectReq
	if got == nil || got.Type != "Thing" {
		t.Fatalf("create request = %+v, want type Thing", got)
	}
	if got.Properties["role"] != "engineer" {
		t.Errorf("role = %v, want engineer", got.Properties["role"])
	}
	if got.Properties["description"] != "A person" {
		t.Errorf("description = %v, want A person", got.Properties["description"])
	}
	if got.Properties["name"] != "Ada" {
		t.Errorf("name = %v, want Ada", got.Properties["name"])
	}
}

func TestUIObjectSpecialise(t *testing.T) {
	f := &fakeMemory{specialiseResult: &GraphObject{ID: "o-v2", Type: "Person"}}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.POST("/objects/:id/specialise", s.uiObjectSpecialise)

	form := url.Values{}
	form.Set("type", "Person")
	req := httptest.NewRequest(http.MethodPost, "/objects/o1/specialise", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/objects/o-v2?updated=1" {
		t.Fatalf("status=%d location=%q, want 303 /objects/o-v2?updated=1", rec.Code, rec.Header().Get("Location"))
	}
	if f.lastSpecialiseID != "o1" || f.lastSpecialiseType != "Person" {
		t.Errorf("specialise call = (%q, %q), want (o1, Person)", f.lastSpecialiseID, f.lastSpecialiseType)
	}

	// A failure redirects back with the error, never the updated flag.
	f2 := &fakeMemory{specialiseErr: echo.NewHTTPError(http.StatusBadRequest, "unknown target type")}
	s2 := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f2}
	e2 := echo.New()
	e2.POST("/objects/:id/specialise", s2.uiObjectSpecialise)
	rec = httptest.NewRecorder()
	e2.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("failure status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "err=") {
		t.Errorf("failure location = %q, want an err redirect", loc)
	}
}

func TestUIObjectThingDetailShowsSpecialiseAndReviewMetadata(t *testing.T) {
	obj := GraphObject{
		ID:          "o1",
		CanonicalID: "o1",
		Type:        "Thing",
		Key:         "ada",
		Properties: map[string]any{
			"name": "Ada",
			"role": "engineer",
			"_unclassified": map[string]any{
				"proposed_type":       "Person",
				"reason":              "unknown type",
				"job_id":              "job-1",
				"document_id":         "doc-1",
				"proposed_properties": map[string]any{"legacy": "value"},
			},
			"_schema_violations": []any{map[string]any{"field": "url", "message": "url must be a string"}},
		},
	}
	f := &fakeMemory{objects: []GraphObject{obj}, compiled: thingCompiled()}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/objects/:id", s.uiObject)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/objects/o1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-testid="object-specialise-panel"`,
		"Specialise",
		`action="/objects/o1/specialise"`,
		"Thing Properties",
		`data-testid="object-legacy-review"`,
		"Proposed type",
		"Person",
		"Legacy proposed properties",
		`data-testid="object-schema-violations"`,
		"url must be a string",
		`data-testid="object-free-property-fields"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("Thing detail missing %q", want)
		}
	}
	// Internal markers are not leaked into the editable property card.
	if strings.Contains(body, `name="prop__unclassified"`) || strings.Contains(body, `name="prop__schema_violations"`) {
		t.Error("internal markers leaked into editable property inputs")
	}
}

func TestReviewParentLabelUsesImplicitTopLevel(t *testing.T) {
	if got := reviewParentLabel(""); got != "top level (implicit root)" {
		t.Errorf("reviewParentLabel(\"\") = %q", got)
	}
	if got := reviewParentLabel("Person"); got != "Person" {
		t.Errorf("reviewParentLabel(Person) = %q", got)
	}
}

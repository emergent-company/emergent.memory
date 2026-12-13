package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

const cardObjectID = "11111111-1111-1111-1111-111111111111"

// newObjectCardEcho registers the device object-card routes against a fake
// backend, mirroring newAgentObjectsEcho.
func newObjectCardEcho(f MemoryBackend) *echo.Echo {
	s := &Server{cfg: Config{}, memory: f}
	e := echo.New()
	e.GET("/api/objects/:id/card", s.getObjectCard)
	e.GET("/api/objects/:id/history", s.getObjectCardHistory)
	return e
}

func cardFixture() *fakeMemory {
	return &fakeMemory{
		objects: []GraphObject{{
			ID:          cardObjectID,
			CanonicalID: "22222222-2222-2222-2222-222222222222",
			Type:        "person",
			Key:         "sam",
			Status:      "active",
			Version:     3,
			Labels:      []string{"colleague"},
			Properties: map[string]any{
				"first_name": "Sam",
				"nickname":   "",
				"_internal":  "hidden",
			},
		}},
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{{
			Name:       "person",
			Label:      "Person",
			UI:         json.RawMessage(`{"icon":"user","color":"#3b82f6"}`),
			Properties: json.RawMessage(`{"first_name":{"type":"string","title":"First name","description":"Given name."}}`),
		}}},
		relns: []GraphRelationship{{ID: "r1", Type: "works_at", SrcID: cardObjectID, DstID: "x"}},
	}
}

func getCard(t *testing.T, e *echo.Echo, path string) (int, objectCard) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var card objectCard
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil {
			t.Fatalf("decode: %v (%s)", err, rec.Body.String())
		}
	}
	return rec.Code, card
}

func TestObjectCardMirrorsPreviewDrawer(t *testing.T) {
	e := newObjectCardEcho(cardFixture())
	code, card := getCard(t, e, "/api/objects/"+cardObjectID+"/card?rel=r1")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}

	if card.Title != "sam" || card.CopyID != "22222222-2222-2222-2222-222222222222" {
		t.Errorf("title/copy = %q/%q", card.Title, card.CopyID)
	}
	if card.Type != (objectCardType{Name: "person", Label: "Person", Icon: "user", Color: "#3b82f6"}) {
		t.Errorf("type = %+v", card.Type)
	}
	// A type without a workflow keeps the status as the header badge.
	if card.Workflow != nil || card.Status == nil || card.Status.Label != "Active" || card.Status.Tone != "neutral" {
		t.Errorf("status = %+v workflow = %+v", card.Status, card.Workflow)
	}
	if card.ReferencedVia != "works at" {
		t.Errorf("referenced_via = %q", card.ReferencedVia)
	}
	if len(card.Labels) != 1 || card.Labels[0] != "colleague" {
		t.Errorf("labels = %v", card.Labels)
	}

	// Sections are the drawer's: platform fields, then "<Type> Properties"
	// with the schema title and description, then undeclared stored keys.
	if len(card.Sections) != 2 || card.Sections[0].Title != "Properties" || card.Sections[1].Title != "Person Properties" {
		t.Fatalf("sections = %+v", card.Sections)
	}
	var builtinLabels []string
	for _, f := range card.Sections[0].Fields {
		builtinLabels = append(builtinLabels, f.Label)
	}
	if want := []string{"Key", "Version", "Created", "ID"}; !equalStrings(builtinLabels, want) {
		t.Errorf("builtin labels = %v, want %v", builtinLabels, want)
	}
	typed := card.Sections[1].Fields
	if len(typed) != 2 {
		t.Fatalf("type fields = %+v", typed)
	}
	if typed[0] != (objectCardField{Label: "First name", Name: "first_name", Description: "Given name.", Value: "Sam"}) {
		t.Errorf("first field = %+v", typed[0])
	}
	if typed[1].Label != "Nickname" || !typed[1].Empty {
		t.Errorf("undeclared empty field = %+v", typed[1])
	}
	for _, f := range typed {
		if f.Name == "_internal" {
			t.Errorf("internal property leaked: %+v", f)
		}
	}
}

func TestObjectCardWorkflowTypeMovesStatus(t *testing.T) {
	f := cardFixture()
	f.objects[0].Status = "in_progress"
	f.objects[0].Assignee = "diane"
	f.compiled.ObjectTypes[0].BoardEnabled = true
	_, card := getCard(t, newObjectCardEcho(f), "/api/objects/"+cardObjectID+"/card")

	if card.Status != nil {
		t.Errorf("header status = %+v, want nil for a workflow type", card.Status)
	}
	if card.Workflow == nil || card.Workflow.Assignee != "diane" ||
		card.Workflow.Status == nil || card.Workflow.Status.Label != "In progress" || card.Workflow.Status.Tone != "info" {
		t.Errorf("workflow = %+v", card.Workflow)
	}
}

func TestObjectCardResolvesKeyRefs(t *testing.T) {
	f := cardFixture()
	f.lookupObjects = []GraphObject{f.objects[0]}
	code, card := getCard(t, newObjectCardEcho(f), "/api/objects/sam/card")
	if code != http.StatusOK || card.ID != cardObjectID {
		t.Fatalf("status = %d card = %+v", code, card)
	}
	if f.lastLookupKey != "sam" || f.lastLookupType != "" {
		t.Errorf("lookup = (%q, %q)", f.lastLookupType, f.lastLookupKey)
	}
}

func TestObjectCardDegradesWithoutSchema(t *testing.T) {
	f := cardFixture()
	f.blueprintErr = errors.New("schema down")
	code, card := getCard(t, newObjectCardEcho(f), "/api/objects/"+cardObjectID+"/card")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if card.Type != (objectCardType{Name: "person", Label: "person", Icon: "box"}) {
		t.Errorf("type = %+v", card.Type)
	}
	if len(card.Sections) != 2 || card.Sections[1].Title != "person Properties" {
		t.Errorf("sections = %+v", card.Sections)
	}
}

func TestObjectCardErrors(t *testing.T) {
	missing := cardFixture()
	missing.objects = nil
	if code, _ := getCard(t, newObjectCardEcho(missing), "/api/objects/"+cardObjectID+"/card"); code != http.StatusNotFound {
		t.Errorf("missing uuid: status = %d, want 404", code)
	}
	if code, _ := getCard(t, newObjectCardEcho(missing), "/api/objects/nobody/card"); code != http.StatusNotFound {
		t.Errorf("missing key: status = %d, want 404", code)
	}

	down := cardFixture()
	down.docErr = errors.New("connection refused")
	if code, _ := getCard(t, newObjectCardEcho(down), "/api/objects/"+cardObjectID+"/card"); code != http.StatusBadGateway {
		t.Errorf("backend down: status = %d, want 502", code)
	}
}

func TestObjectCardHistory(t *testing.T) {
	f := cardFixture()
	f.objectHistory = []GraphObject{
		{ID: cardObjectID, Version: 2, Status: "done", Key: "sam", CreatedAt: "2026-09-02T10:00:00Z",
			ChangeSummary: map[string]any{"updated": map[string]any{"first_name": map[string]any{"from": "S", "to": "Sam"}}}},
		{ID: cardObjectID, Version: 1, Key: "sam"},
	}
	rec := httptest.NewRecorder()
	newObjectCardEcho(f).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/objects/"+cardObjectID+"/history", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Versions []objectCardVersion `json:"versions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Versions) != 2 {
		t.Fatalf("versions = %+v", got.Versions)
	}
	v2 := got.Versions[0]
	if v2.Label != "v2" || v2.Status == nil || v2.Status.Tone != "success" {
		t.Errorf("v2 = %+v", v2)
	}
	if len(v2.Changes) != 1 || v2.Changes[0] != (objectCardChange{Kind: "update", Label: "first_name", From: "S", To: "Sam"}) {
		t.Errorf("v2 changes = %+v", v2.Changes)
	}
	// The oldest version has nothing to diff against: the drawer's note.
	if c := got.Versions[1].Changes; len(c) != 1 || c[0].Kind != "note" {
		t.Errorf("v1 changes = %+v", c)
	}

	f.objectHistoryErr = errors.New("boom")
	rec = httptest.NewRecorder()
	newObjectCardEcho(f).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/objects/"+cardObjectID+"/history", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("history down: status = %d, want 502", rec.Code)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestObjectCardWorkflowCarriesPickerOptions pins the contract the iOS pickers
// read (issue #454): allowed_statuses in the type's declared board order, plus
// the assignee candidates for a work item (agents, then members). A keyless
// workflow object keeps the status options but offers no assignee candidates:
// the write routes require a key, so the strip stays read-only there.
func TestObjectCardWorkflowCarriesPickerOptions(t *testing.T) {
	t.Run("work item", func(t *testing.T) {
		f := cardFixture()
		f.objects[0].Status = "review"
		f.compiled.ObjectTypes[0].AllowedStatuses = []string{"ready", "review", "done"}
		f.scheduledAgents = []ScheduledAgent{{Name: "agent-a"}}
		f.members = []ProjectMemberDto{{DisplayName: "Alice"}}
		_, card := getCard(t, newObjectCardEcho(f), "/api/objects/"+cardObjectID+"/card")

		if card.Workflow == nil {
			t.Fatal("workflow = nil, want the work strip")
		}
		want := []string{"ready", "review", "done"}
		if len(card.Workflow.AllowedStatuses) != len(want) {
			t.Fatalf("allowed_statuses = %+v, want %v", card.Workflow.AllowedStatuses, want)
		}
		for i, v := range want {
			if card.Workflow.AllowedStatuses[i].Value != v {
				t.Errorf("allowed_statuses[%d] = %q, want %q", i, card.Workflow.AllowedStatuses[i].Value, v)
			}
		}
		if got := card.Workflow.AllowedStatuses[1]; got.Label != "Review" || got.Tone != "warning" {
			t.Errorf("review option = %+v, want the board label and tone", got)
		}
		if len(card.Workflow.Assignees) != 2 ||
			card.Workflow.Assignees[0].Value != "agent-a" ||
			card.Workflow.Assignees[1].Value != "Alice" {
			t.Errorf("assignees = %+v, want agent-a then Alice", card.Workflow.Assignees)
		}
	})

	t.Run("keyless workflow object", func(t *testing.T) {
		f := cardFixture()
		f.objects[0].Key = ""
		f.compiled.ObjectTypes[0].AllowedStatuses = []string{"ready", "done"}
		f.scheduledAgents = []ScheduledAgent{{Name: "agent-a"}}
		_, card := getCard(t, newObjectCardEcho(f), "/api/objects/"+cardObjectID+"/card")

		if card.Workflow == nil {
			t.Fatal("workflow = nil, want the work strip")
		}
		if len(card.Workflow.AllowedStatuses) != 2 {
			t.Errorf("allowed_statuses = %+v, want the type's two statuses", card.Workflow.AllowedStatuses)
		}
		if len(card.Workflow.Assignees) != 0 {
			t.Errorf("assignees = %+v, want none for a keyless object", card.Workflow.Assignees)
		}
	})
}

// TestObjectCardMarksProseFields pins the device card's parity with the drawer's
// markdown rule (#814): a long-form body arrives flagged markdown so a native
// client can render it, while an ordinary text field stays plain.
func TestObjectCardMarksProseFields(t *testing.T) {
	f := &fakeMemory{
		objects: []GraphObject{{
			ID:   cardObjectID,
			Type: "GitHubIssue",
			Key:  "issue-814",
			Properties: map[string]any{
				"title": "A title",
				"body":  "## What landed\n\nText.",
				"_raw":  "hidden",
			},
		}},
	}
	e := newObjectCardEcho(f)
	code, card := getCard(t, e, "/api/objects/"+cardObjectID+"/card")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if len(card.Sections) != 2 {
		t.Fatalf("sections = %+v", card.Sections)
	}
	byName := map[string]objectCardField{}
	for _, field := range card.Sections[1].Fields {
		byName[field.Name] = field
	}
	if !byName["body"].Markdown {
		t.Errorf("body field must be flagged markdown: %+v", byName["body"])
	}
	if byName["title"].Markdown {
		t.Errorf("title field must stay plain text: %+v", byName["title"])
	}
}

// cardWithView builds a fixture whose one type declares the given ui.view
// layout, so a test can assert on the resolved view payload.
func cardWithView(typ string, viewJSON string, props map[string]any) *fakeMemory {
	return &fakeMemory{
		objects: []GraphObject{{
			ID:         cardObjectID,
			Type:       typ,
			Key:        "dana",
			Name:       "Dana Whitfield",
			Status:     "active",
			Properties: props,
		}},
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{{
			Name:       typ,
			Label:      "Person",
			UI:         json.RawMessage(`{"icon":"user","color":"#3b82f6","view":` + viewJSON + `}`),
			Properties: json.RawMessage(`{"role":{"type":"string","title":"Role"},"email":{"type":"string"},"born":{"type":"string"},"capacity_mwh":{"type":"number","title":"Capacity"},"capacity_unit":{"type":"string"}}`),
		}}},
	}
}

// TestObjectCardCarriesDeclarationDrivenView pins the payload the iOS renderer
// draws its three layouts from: a type that declares ui.view.layout arrives as
// a resolved `view`, and every card also carries the flattened `entity` fallback.
func TestObjectCardCarriesDeclarationDrivenView(t *testing.T) {
	t.Run("media", func(t *testing.T) {
		_, card := getCard(t, newObjectCardEcho(cardWithView("person", `{"layout":"media","subtitle":"role","inline":["email","born"]}`,
			map[string]any{"role": "Director of Platform", "email": "dana.whitfield@acme.dev", "born": "1984-03-11"})),
			"/api/objects/"+cardObjectID+"/card")

		if card.View == nil || card.View.Kind != "media" {
			t.Fatalf("view = %+v, want a media layout", card.View)
		}
		if card.View.Subtitle == nil || card.View.Subtitle.Value != "Director of Platform" || card.View.Subtitle.Label != "Role" {
			t.Errorf("subtitle = %+v, want Role / Director of Platform", card.View.Subtitle)
		}
		if len(card.View.Facts) != 2 {
			t.Fatalf("facts = %+v, want email and born", card.View.Facts)
		}
		if card.View.Facts[0] != (objectCardField{Label: "Email", Value: "dana.whitfield@acme.dev"}) {
			t.Errorf("first fact = %+v, want Email / dana.whitfield@acme.dev", card.View.Facts[0])
		}
		if card.View.Facts[1] != (objectCardField{Label: "Born", Value: "1984-03-11"}) {
			t.Errorf("second fact = %+v, want Born / 1984-03-11", card.View.Facts[1])
		}

		if card.Entity == nil || card.Entity.Title != "Dana Whitfield" || card.Entity.Type.Label != "Person" {
			t.Fatalf("entity = %+v, want the flattened fallback", card.Entity)
		}
		if len(card.Entity.Facts) != 2 {
			t.Errorf("entity facts = %+v, want the same two declared facts", card.Entity.Facts)
		}
	})

	t.Run("teaser", func(t *testing.T) {
		_, card := getCard(t, newObjectCardEcho(cardWithView("decision", `{"layout":"teaser","date":"decided_on","text":"summary"}`,
			map[string]any{"decided_on": "2026-11-18", "summary": "Deploy on Railway."})),
			"/api/objects/"+cardObjectID+"/card")

		if card.View == nil || card.View.Kind != "teaser" {
			t.Fatalf("view = %+v, want a teaser layout", card.View)
		}
		if card.View.Status == nil || card.View.Status.Label != "Active" {
			t.Errorf("status = %+v, want the object's status badge", card.View.Status)
		}
		if card.View.Date == nil || card.View.Date.Value != "2026-11-18" {
			t.Errorf("date = %+v, want 2026-11-18", card.View.Date)
		}
		if card.View.Text == nil || card.View.Text.Value != "Deploy on Railway." {
			t.Errorf("text = %+v, want the clamped text", card.View.Text)
		}
	})

	t.Run("stat", func(t *testing.T) {
		_, card := getCard(t, newObjectCardEcho(cardWithView("storage", `{"layout":"stat","number":"capacity_mwh","unit":"capacity_unit","subtitle":"technology"}`,
			map[string]any{"capacity_mwh": "100", "capacity_unit": "MWh", "technology": "molten iron"})),
			"/api/objects/"+cardObjectID+"/card")

		if card.View == nil || card.View.Kind != "stat" {
			t.Fatalf("view = %+v, want a stat layout", card.View)
		}
		if card.View.Number == nil || card.View.Number.Value != "100" {
			t.Errorf("number = %+v, want 100", card.View.Number)
		}
		if card.View.Unit == nil || card.View.Unit.Value != "MWh" {
			t.Errorf("unit = %+v, want MWh", card.View.Unit)
		}
		if card.View.Subtitle == nil || card.View.Subtitle.Value != "molten iron" {
			t.Errorf("subtitle = %+v, want molten iron", card.View.Subtitle)
		}
	})

	t.Run("no layout omits the view and keeps the entity", func(t *testing.T) {
		f := cardFixture() // a person type with icon/color but no ui.view.layout
		_, card := getCard(t, newObjectCardEcho(f), "/api/objects/"+cardObjectID+"/card")
		if card.View != nil {
			t.Errorf("view = %+v, want nil when the type declares no layout", card.View)
		}
		if card.Entity == nil {
			t.Fatal("entity = nil, want the fallback on every card")
		}
	})
}

// TestObjectCardMarksURLFields pins the device twin of the preview link rule
// (#2043): the card's JSON flags an http(s) value with url=true so a native
// client renders it as a link, and the value itself stays the href.
func TestObjectCardMarksURLFields(t *testing.T) {
	f := cardFixture()
	f.objects[0].Properties["homepage"] = "https://example.com/sam"
	f.compiled.ObjectTypes[0].Properties = json.RawMessage(`{"first_name":{"type":"string","title":"First name"},"homepage":{"type":"url","title":"Homepage"}}`)

	code, card := getCard(t, newObjectCardEcho(f), "/api/objects/"+cardObjectID+"/card")
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	var homepage *objectCardField
	for i := range card.Sections {
		for j := range card.Sections[i].Fields {
			if card.Sections[i].Fields[j].Name == "homepage" {
				homepage = &card.Sections[i].Fields[j]
			}
		}
	}
	if homepage == nil {
		t.Fatalf("homepage field missing from card: %+v", card.Sections)
	}
	if !homepage.URL || homepage.Value != "https://example.com/sam" {
		t.Errorf("homepage field = %+v, want URL true with the value as href", *homepage)
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"url":true`) {
		t.Errorf("card JSON does not carry url:true: %s", raw)
	}
	for _, section := range card.Sections {
		for _, field := range section.Fields {
			if field.Name == "first_name" && field.URL {
				t.Errorf("plain first_name flagged as a link: %+v", field)
			}
		}
	}
}

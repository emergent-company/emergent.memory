package main

import (
	"context"
	stdhtml "html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	xhtml "golang.org/x/net/html"
)

// wantObjectTypesMigrationNotice is the exact copy 7.5 renders for a legacy
// reserved-root definition. Pinned literally (templ HTML-escapes the apostrophe,
// so the comparison unescapes first): a rewording is then a deliberate test
// change, not a silent one.
const wantObjectTypesMigrationNotice = "This agent's stored object types still include Thing, the reserved root. Thing means every object type, so the agent is currently unrestricted on the object axis, and Thing can no longer be saved as a selection: the picker below no longer offers it. Saving this page rewrites the stored object types from the boxes below — leave them all unchecked to keep the agent unrestricted, or select the types it should be limited to."

// TestWorkAgentDefaultsFormReportsLegacyRootMigration pins 7.5's web-UI half.
// The notice renders on the form that rewrites the allowlist — Work settings →
// Agent defaults, whose "Visible object types" picker saves through
// applyAgentGraphSection; the old /agents/:id/settings/graph subpage
// 308-redirects here.
//
// The positive fixture is the legacy shape the signal exists for: memory
// reports objectTypesNeedsMigration and Config["objectTypes"] names the exact
// root, while the compiled types the picker renders from no longer include it
// (the server drops it: dropReservedRootObjectType, #1571). Both halves are
// asserted: the notice renders, and no Thing checkbox is offered — so the copy
// cannot drift back to telling the reader to uncheck a box this page cannot
// show. `data.ObjectTypes` here mirrors what
// loadWorkSettings → loadWorkSchema → GetCompiledTypes returns, which is why
// the fixture lists only Person.
//
// The negative fixture stores a non-root type and carries no flag, and must
// render no notice.
func TestWorkAgentDefaultsFormReportsLegacyRootMigration(t *testing.T) {
	legacy := &AgentDefinition{
		ID:                        "a1",
		Name:                      "diane",
		Config:                    map[string]any{"objectTypes": []string{"Thing"}},
		ObjectTypesNeedsMigration: true,
	}
	rendered := renderHTML(t, workAgentDefaultsForm(
		AgentDefinitionSummary{ID: "a1", Name: "diane"},
		legacy,
		workData{ObjectTypes: []CompiledType{{Name: "Person", Label: "Person"}}},
	))
	if !strings.Contains(stdhtml.UnescapeString(rendered), wantObjectTypesMigrationNotice) {
		t.Errorf("a definition needing migration must render the notice:\n%s", rendered)
	}
	if !strings.Contains(rendered, `role="alert"`) {
		t.Error("the migration notice must render through the page's alert component")
	}
	if strings.Contains(rendered, `value="Thing"`) {
		t.Error("the picker must not offer the reserved root; the compiled view drops it (#1571)")
	}

	current := &AgentDefinition{
		ID:     "a1",
		Name:   "diane",
		Config: map[string]any{"objectTypes": []string{"Person"}},
	}
	rendered = renderHTML(t, workAgentDefaultsForm(
		AgentDefinitionSummary{ID: "a1", Name: "diane"},
		current,
		workData{ObjectTypes: []CompiledType{{Name: "Person", Label: "Person"}}},
	))
	if strings.Contains(rendered, "needs migration") || strings.Contains(rendered, "reserved root") {
		t.Errorf("a definition not needing migration must render no notice:\n%s", rendered)
	}
}

// detailsOpen reports whether the <details> carrying id=id renders the open
// attribute — i.e. whether that group's contents (the notice included) are
// visible on arrival rather than hidden behind a click.
func detailsOpen(t *testing.T, html, id string) bool {
	t.Helper()
	marker := `id="` + id + `"`
	i := strings.Index(html, marker)
	if i < 0 {
		t.Fatalf("no element carries %s", marker)
	}
	start := strings.LastIndex(html[:i], "<details")
	if start < 0 {
		t.Fatalf("%s is not on a <details> element", marker)
	}
	end := strings.Index(html[start:], ">")
	if end < 0 {
		t.Fatalf("unterminated <details> tag carrying %s", marker)
	}
	for _, field := range strings.Fields(html[start : start+end]) {
		if field == "open" || field == `open=""` {
			return true
		}
	}
	return false
}

// TestWorkSettingsViewOpensAgentDefaultsWithLegacyNotice pins the visibility
// half of 7.5's notice: Agent defaults renders one collapsed <details> per
// agent, so a notice inside an unopened one is invisible to the reader it is
// addressed to. The page opens the group named by ?agent= — which is how the
// /agents/:id/settings/graph 308 hands the agent over — and any group whose
// definition needs migration, and leaves ordinary groups collapsed.
func TestWorkSettingsViewOpensAgentDefaultsWithLegacyNotice(t *testing.T) {
	data := workData{
		Section:        workSettingsSection,
		FocusedAgentID: "a2",
		Agents: []AgentDefinitionSummary{
			{ID: "a1", Name: "diane"},
			{ID: "a2", Name: "liam"},
			{ID: "a3", Name: "mo"},
		},
		Definitions: map[string]*AgentDefinition{
			"a1": {ID: "a1", Name: "diane", Config: map[string]any{"objectTypes": []string{"Thing"}}, ObjectTypesNeedsMigration: true},
			"a2": {ID: "a2", Name: "liam"},
			"a3": {ID: "a3", Name: "mo"},
		},
	}
	rendered := renderHTML(t, workSettingsView(data))

	if !detailsOpen(t, rendered, "work-agent-a1") {
		t.Error("a legacy definition's group must be open, or its notice is hidden behind a click")
	}
	if !detailsOpen(t, rendered, "work-agent-a2") {
		t.Error("?agent= must open that agent's group (the settings/graph 308 carries it)")
	}
	if detailsOpen(t, rendered, "work-agent-a3") {
		t.Error("an ordinary, unfocused group must stay collapsed")
	}
	if !strings.Contains(stdhtml.UnescapeString(rendered), wantObjectTypesMigrationNotice) {
		t.Error("the opened legacy group must carry the notice")
	}
}

// formBody serializes a rendered form the way a browser submits it: every named
// input's value, with checkboxes and radios only when they carry `checked`. It
// parses the real markup rather than scanning for `name=` strings, so a control
// the form forgot to render is a missing form value — which is exactly the
// #1574 defect (the handler read agentId, the form never sent one, and the
// request looked up the empty id and 404'd before any field was applied).
func formBody(t *testing.T, rendered string) string {
	t.Helper()
	doc, err := xhtml.Parse(strings.NewReader(rendered))
	if err != nil {
		t.Fatalf("parse rendered form: %v", err)
	}
	values := url.Values{}
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode {
			switch n.Data {
			case "input":
				var name, value, typ string
				checked := false
				for _, a := range n.Attr {
					switch a.Key {
					case "name":
						name = a.Val
					case "value":
						value = a.Val
					case "type":
						typ = a.Val
					case "checked":
						checked = true
					}
				}
				if (typ == "checkbox" || typ == "radio") && !checked {
					break
				}
				if name != "" {
					values.Add(name, value)
				}
			case "select", "textarea":
				t.Fatalf("formBody: %s is not supported; extend the helper", n.Data)
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	return values.Encode()
}

// TestWorkAgentDefaultsSaveRewritesStoredObjectTypesFromPicker pins the promise
// 7.5's notice makes: "Saving this page rewrites the stored object types from
// the boxes below — leave them all unchecked to keep the agent unrestricted, or
// select the types it should be limited to." The save path itself (route id,
// guardrails, scope persistence) is pinned by TestUIWorkAgentDefaultsRoute, so
// this asserts only what that test does not: an unchecked save drops a stored
// reserved root, and a checked type replaces it. It posts the rendered markup,
// parsed so the template's own fields are what travel, and adds nothing but the
// value a browser adds when the reader ticks Person.
func TestWorkAgentDefaultsSaveRewritesStoredObjectTypesFromPicker(t *testing.T) {
	rendered := renderHTML(t, workAgentDefaultsForm(
		AgentDefinitionSummary{ID: "a1", Name: "diane"},
		&AgentDefinition{
			ID:                        "a1",
			Name:                      "diane",
			Config:                    map[string]any{"objectTypes": []string{"Thing"}},
			ObjectTypesNeedsMigration: true,
		},
		workData{ObjectTypes: []CompiledType{{Name: "Person", Label: "Person"}}},
	))

	tests := []struct {
		name string
		// add models a box the reader ticks: the browser appends the checked
		// input's value after the hidden blank one the form always submits.
		add  string
		want []string // stored objectTypes after the save; nil means deleted
	}{
		{name: "as rendered, nothing checked", add: "", want: nil},
		{name: "Person checked", add: "&objectType=Person", want: []string{"Person"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeMemory{
				defs: map[string]*AgentDefinition{"a1": {
					ID:                        "a1",
					Name:                      "diane",
					Config:                    map[string]any{"objectTypes": []string{"Thing"}},
					ObjectTypesNeedsMigration: true,
				}},
				agents: []AgentDefinitionSummary{{ID: "a1", Name: "diane"}},
			}
			s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
			e := echo.New()
			e.POST("/work/settings/agents/:id", s.uiWorkAgentDefaults)

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/work/settings/agents/a1", strings.NewReader(formBody(t, rendered)+tc.add))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			e.ServeHTTP(rec, req)

			if f.updatedAgent == nil {
				t.Fatalf("save did not reach UpdateAgentDefinition (status %d, redirect %q)", rec.Code, rec.Header().Get("Location"))
			}
			got := f.updatedAgent.Config["objectTypes"]
			if tc.want == nil {
				if got != nil {
					t.Fatalf("stored objectTypes = %#v, want the key dropped (unrestricted)", got)
				}
				return
			}
			var names []string
			switch v := got.(type) {
			case []string:
				names = v
			case []any:
				for _, item := range v {
					if str, ok := item.(string); ok {
						names = append(names, str)
					}
				}
			}
			if strings.Join(names, ",") != strings.Join(tc.want, ",") {
				t.Errorf("stored objectTypes = %v, want %v", names, tc.want)
			}
		})
	}
}

// TestGetAgentDefinitionDecodesObjectTypesNeedsMigration exercises the
// memory→gateway read path, not a hand-set struct: renaming the json tag on
// AgentDefinition.ObjectTypesNeedsMigration must fail this test. The absent case
// proves the field decodes to false rather than failing the request, which is
// what an ordinary (non-legacy) definition returns.
func TestGetAgentDefinitionDecodesObjectTypesNeedsMigration(t *testing.T) {
	tests := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "legacy",
			body: `{"success":true,"data":{"id":"a1","name":"diane","projectId":"proj-1","config":{"objectTypes":["Thing"]},"objectTypesNeedsMigration":true}}`,
			want: true,
		},
		{
			name: "explicit false",
			body: `{"success":true,"data":{"id":"a1","name":"diane","projectId":"proj-1","config":{"objectTypes":["Person"]},"objectTypesNeedsMigration":false}}`,
			want: false,
		},
		{
			name: "absent",
			body: `{"success":true,"data":{"id":"a1","name":"diane","projectId":"proj-1","config":{"objectTypes":["Person"]}}}`,
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			m := NewMemoryClient(srv.URL, "fallback")
			def, err := m.GetAgentDefinition(
				withSessionContext(context.Background(), &sessionContext{Token: "sess", ProjectID: "proj-1"}),
				"a1",
			)
			if err != nil {
				t.Fatal(err)
			}
			if want := "/api/projects/proj-1/agent-definitions/a1"; gotPath != want {
				t.Errorf("request path = %q, want %q", gotPath, want)
			}
			if def.ObjectTypesNeedsMigration != tc.want {
				t.Errorf("ObjectTypesNeedsMigration = %v, want %v", def.ObjectTypesNeedsMigration, tc.want)
			}
		})
	}
}

// TestUpdateAgentDefinitionDoesNotEchoObjectTypesNeedsMigration proves the
// write path clears the server-computed flag on the wire, for the same reason
// toolGroups is cleared: memory derives both from the stored definition, so a
// PATCH that echoes a stale value writes state the caller never chose. The
// assertion is on the serialized body, so deleting the clearing line in
// sanitizeAgentWrite fails it even though the in-memory struct looks fine.
func TestUpdateAgentDefinitionDoesNotEchoObjectTypesNeedsMigration(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{"id":"a1","name":"diane"}}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "fallback")
	_, err := m.UpdateAgentDefinition(
		withSessionContext(context.Background(), &sessionContext{Token: "sess", ProjectID: "proj-1"}),
		"a1",
		&AgentDefinition{
			ID:                        "a1",
			Name:                      "diane",
			ObjectTypesNeedsMigration: true,
			ToolGroups:                []ToolGroup{{ID: "g", Tools: []string{"t"}}},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPatch || gotPath != "/api/projects/proj-1/agent-definitions/a1" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	// The body must be the definition, so the absence checks below are not
	// satisfied by an empty payload.
	if !strings.Contains(string(gotBody), `"name":"diane"`) {
		t.Fatalf("request body missing the definition: %s", gotBody)
	}
	if strings.Contains(string(gotBody), "objectTypesNeedsMigration") {
		t.Errorf("write body must not echo objectTypesNeedsMigration: %s", gotBody)
	}
	if strings.Contains(string(gotBody), "toolGroups") {
		t.Errorf("write body must not echo toolGroups: %s", gotBody)
	}
}

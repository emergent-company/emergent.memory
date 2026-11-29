package schemas

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// TestCaseVariantTypeDeclarations pins the grouping rule: declarations that fold
// to one name are reported together, in declaration order, while an identical
// repeated declaration is not a collision (one spelling is one registry row, so
// last-wins is deterministic for it).
func TestCaseVariantTypeDeclarations(t *testing.T) {
	tests := []struct {
		name string
		data json.RawMessage
		want [][]string
	}{
		{
			name: "distinct names",
			data: json.RawMessage(`[{"name":"Person"},{"name":"Note"}]`),
			want: nil,
		},
		{
			name: "identical repeat is not a collision",
			data: json.RawMessage(`[{"name":"Person"},{"name":"Person"}]`),
			want: nil,
		},
		{
			name: "array case variant keeps declaration order",
			data: json.RawMessage(`[{"name":"person"},{"name":"Note"},{"name":"Person"}]`),
			want: [][]string{{"person", "Person"}},
		},
		{
			name: "array all three spellings are named in order",
			data: json.RawMessage(`[{"name":"PERSON"},{"name":"person"},{"name":"Person"},{"name":"PERSON"}]`),
			want: [][]string{{"PERSON", "person", "Person"}},
		},
		{
			name: "two independent collisions keep first-seen order",
			data: json.RawMessage(`[{"name":"Person"},{"name":"Note"},{"name":"person"},{"name":"note"}]`),
			want: [][]string{{"Person", "person"}, {"Note", "note"}},
		},
		{
			name: "map format folds sorted keys",
			data: json.RawMessage(`{"person":{},"Person":{}}`),
			want: [][]string{{"Person", "person"}},
		},
		{
			name: "case variants that differ by more than case are distinct",
			data: json.RawMessage(`[{"name":"Person"},{"name":"Persons"}]`),
			want: nil,
		},
		{
			name: "invalid input declares nothing",
			data: json.RawMessage(`not-json`),
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := caseVariantTypeDeclarations(tc.data)
			if len(got) != len(tc.want) {
				t.Fatalf("caseVariantTypeDeclarations(%s) = %v, want %v", tc.data, got, tc.want)
			}
			for i := range got {
				if !slices.Equal(got[i], tc.want[i]) {
					t.Fatalf("caseVariantTypeDeclarations(%s) = %v, want %v", tc.data, got, tc.want)
				}
			}
		})
	}
}

// TestRefuseCaseVariantTypeDeclarations pins the install-path refusal: it names
// every colliding spelling and returns the pack-definition 400, so a caller
// fixing the pack has both spellings and the rule in one message.
func TestRefuseCaseVariantTypeDeclarations(t *testing.T) {
	t.Run("array format", func(t *testing.T) {
		err := refuseCaseVariantTypeDeclarations(json.RawMessage(
			`[{"name":"Person","properties":{"name":{"type":"string"}}},{"name":"person","properties":{"email":{"type":"string"}}}]`))
		if err == nil {
			t.Fatal("a pack declaring Person and person must be refused")
		}
		msg := err.Error()
		for _, want := range []string{"invalid schema definitions", `"Person"`, `"person"`, "ignoring case", "single spelling"} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal %q does not mention %q", msg, want)
			}
		}
		if status, _ := apperror.ToHTTPError(err); status != http.StatusBadRequest {
			t.Errorf("refusal status = %d, want 400", status)
		}
	})

	t.Run("map format", func(t *testing.T) {
		err := refuseCaseVariantTypeDeclarations(json.RawMessage(`{"Person":{},"person":{}}`))
		if err == nil {
			t.Fatal("a map declaring Person and person must be refused")
		}
		for _, want := range []string{`"Person"`, `"person"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal %q does not mention %q", err, want)
			}
		}
	})

	t.Run("names that share more than case are accepted", func(t *testing.T) {
		if err := refuseCaseVariantTypeDeclarations(json.RawMessage(`[{"name":"Person"},{"name":"Persons"}]`)); err != nil {
			t.Fatalf("unrelated names were refused: %v", err)
		}
	})

	t.Run("an identical repeated name is accepted", func(t *testing.T) {
		if err := refuseCaseVariantTypeDeclarations(json.RawMessage(`[{"name":"Person"},{"name":"Person"}]`)); err != nil {
			t.Fatalf("an identical repeat was refused: %v", err)
		}
	})
}

// TestValidatePackDefinitionsRefusesCaseVariantDeclarations covers the pack write
// path: CreatePack/UpdatePack and the MCP create-schema tool run this shared
// guard, so a colliding pack is rejected when it is written, not only when it is
// installed.
func TestValidatePackDefinitionsRefusesCaseVariantDeclarations(t *testing.T) {
	obj := json.RawMessage(`[
		{"name":"Person","properties":{"name":{"type":"string"}}},
		{"name":"person","properties":{"email":{"type":"string"}}}
	]`)
	err := ValidatePackDefinitions(obj, nil)
	if err == nil {
		t.Fatal("ValidatePackDefinitions accepted a pack declaring Person and person")
	}
	for _, want := range []string{"invalid schema definitions", `"Person"`, `"person"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err, want)
		}
	}
}

// TestValidatePackDefinitionMapRefusesCaseVariantDeclarations covers the map form
// the MCP create-schema tool and the discovery path persist: the map is
// normalised into the array the shared guard reads, so the collision survives
// that conversion and is still refused.
func TestValidatePackDefinitionMapRefusesCaseVariantDeclarations(t *testing.T) {
	err := ValidatePackDefinitionMap(map[string]json.RawMessage{
		"Person": json.RawMessage(`{"properties":{"name":{"type":"string"}}}`),
		"person": json.RawMessage(`{"properties":{"email":{"type":"string"}}}`),
	}, nil)
	if err == nil {
		t.Fatal("ValidatePackDefinitionMap accepted Person and person")
	}
	for _, want := range []string{`"Person"`, `"person"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err, want)
		}
	}
}

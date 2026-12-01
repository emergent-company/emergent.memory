package graph

import (
	"reflect"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

func marker(proposedType string, props map[string]any) map[string]any {
	return map[string]any{
		UnclassifiedMarkerKey: map[string]any{
			UnclassifiedProposedTypeKey:       proposedType,
			"reason":                          "unknown_type",
			UnclassifiedProposedPropertiesKey: props,
		},
	}
}

// TestParseUnclassifiedProposal pins that the marker graph's reclassify action
// reads is the one the extraction fallback writes: only a complete marker with
// a proposed type is actionable.
func TestParseUnclassifiedProposal(t *testing.T) {
	t.Run("complete marker", func(t *testing.T) {
		props := map[string]any{"name": "Ada"}
		for k, v := range marker("Personage", map[string]any{"role": "analyst"}) {
			props[k] = v
		}
		got, ok := parseUnclassifiedProposal(props)
		if !ok {
			t.Fatal("complete marker was not parsed")
		}
		if got.Type != "Personage" {
			t.Errorf("type = %q, want Personage", got.Type)
		}
		if !reflect.DeepEqual(got.Properties, map[string]any{"role": "analyst"}) {
			t.Errorf("properties = %v, want the proposed map", got.Properties)
		}
	})

	t.Run("no marker", func(t *testing.T) {
		if _, ok := parseUnclassifiedProposal(map[string]any{"name": "Ada"}); ok {
			t.Error("an ordinary object parsed as unclassified")
		}
	})

	t.Run("malformed marker", func(t *testing.T) {
		props := map[string]any{UnclassifiedMarkerKey: "not-a-map"}
		if _, ok := parseUnclassifiedProposal(props); ok {
			t.Error("a string marker parsed as unclassified")
		}
	})

	t.Run("no proposed type", func(t *testing.T) {
		props := map[string]any{
			UnclassifiedMarkerKey: map[string]any{UnclassifiedProposedPropertiesKey: map[string]any{}},
		}
		if _, ok := parseUnclassifiedProposal(props); ok {
			t.Error("a marker with no proposed type parsed as unclassified")
		}
	})

	t.Run("blank proposed type", func(t *testing.T) {
		props := map[string]any{
			UnclassifiedMarkerKey: map[string]any{UnclassifiedProposedTypeKey: "   "},
		}
		if _, ok := parseUnclassifiedProposal(props); ok {
			t.Error("a blank proposed type parsed as unclassified")
		}
	})
}

// TestReclassifiedProperties pins the property half of the retype: the marker
// is bookkeeping and never survives, the proposal's undeclared keys are lifted
// back into the object, and an edited top-level value wins over the older
// proposal.
func TestReclassifiedProperties(t *testing.T) {
	props := map[string]any{
		"name":                      "Ada",
		"description":               "reviewed description",
		"_extraction_job_id":        "job-1",
		UnclassifiedMarkerKey:       map[string]any{UnclassifiedProposedTypeKey: "Personage"},
		UnclassifiedMarkerKey + "x": "unrelated",
	}
	proposal := UnclassifiedProposal{
		Type: "Personage",
		Properties: map[string]any{
			"name":               "Ada (extracted)",
			"role":               "analyst",
			"employer":           "Babbage & Co",
			"_extraction_job_id": "job-0",
		},
	}
	got := reclassifiedProperties(props, proposal)

	if _, ok := got[UnclassifiedMarkerKey]; ok {
		t.Error("the marker survived the retype")
	}
	if got["name"] != "Ada" {
		t.Errorf("name = %v, want the top-level value to win", got["name"])
	}
	if got["description"] != "reviewed description" {
		t.Errorf("description = %v, want it preserved", got["description"])
	}
	if got["role"] != "analyst" || got["employer"] != "Babbage & Co" {
		t.Errorf("proposed keys were not lifted: %v", got)
	}
	if got["_extraction_job_id"] != "job-1" {
		t.Errorf("internal provenance = %v, want the object's own value", got["_extraction_job_id"])
	}
	if _, ok := got[UnclassifiedMarkerKey+"x"]; !ok {
		t.Error("an unrelated property was dropped")
	}
}

// TestReclassifiedKey pins the key rebase: the fallback's type suffix is
// removed so the retyped object is addressable by its natural key, while a key
// that does not end in exactly that suffix is left alone.
func TestReclassifiedKey(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name         string
		key          *string
		proposedType string
		want         *string
	}{
		{"scoped key is rebased", str("Ada [Personage]"), "Personage", str("Ada")},
		{"name with brackets kept", str("A [B] C [Personage]"), "Personage", str("A [B] C")},
		{"other type suffix kept", str("Ada [Personage]"), "Person", str("Ada [Personage]")},
		{"bare key kept", str("ada"), "Personage", str("ada")},
		{"nil key", nil, "Personage", nil},
		{"suffix only is nil", str(" [Personage]"), "Personage", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reclassifiedKey(tc.key, tc.proposedType)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("key = %q, want nil", *got)
				}
				return
			}
			if got == nil || *got != *tc.want {
				t.Fatalf("key = %v, want %q", got, *tc.want)
			}
		})
	}
}

// TestReclassifyChangeSummary names the type move in history even when the
// property diff is otherwise empty.
func TestReclassifyChangeSummary(t *testing.T) {
	summary := reclassifyChangeSummary(
		map[string]any{"name": "Ada", UnclassifiedMarkerKey: map[string]any{}},
		map[string]any{"name": "Ada", "role": "analyst"},
		catalog.RootTypeName,
		"Personage",
	)
	updated, ok := summary["updated"].(map[string]any)
	if !ok {
		t.Fatalf("updated = %T, want a map", summary["updated"])
	}
	typeChange, ok := updated["/type"].(map[string]any)
	if !ok {
		t.Fatalf("/type entry = %v, want the type move", updated["/type"])
	}
	if typeChange["from"] != catalog.RootTypeName || typeChange["to"] != "Personage" {
		t.Errorf("/type = %v, want %s -> Personage", typeChange, catalog.RootTypeName)
	}
	paths, _ := summary["paths"].([]string)
	found := false
	for _, p := range paths {
		if p == "/type" {
			found = true
		}
	}
	if !found {
		t.Errorf("paths = %v, want /type", paths)
	}
	added, ok := summary["added"].(map[string]any)
	if !ok {
		t.Fatalf("added = %T, want a map", summary["added"])
	}
	if _, ok := added["/role"]; !ok {
		t.Error("lifted proposed property is missing from the change summary")
	}
}

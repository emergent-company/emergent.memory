package main

import (
	"strings"
	"testing"
)

// object_local_edits_test.go covers the UI half of #1750: the edit surface says
// out loud that a mirrored record's edit is pinned, and which fields already
// are. Without it the server behaviour is invisible where the edit is made.

func localEditsObj() *GraphObject {
	return &GraphObject{
		ID:        "o1",
		Type:      "GitHubIssue",
		Name:      "Fix the thing",
		DataClass: "source",
		Properties: map[string]any{
			"body": "edited by a person",
			"_local_edits": map[string]any{
				"properties": []any{"body", "labels"},
				"title":      true,
			},
		},
	}
}

func TestObjectDetailPageShowsLocalEditNote(t *testing.T) {
	obj := localEditsObj()
	html := renderHTML(t, ObjectDetailPage(objectDetailShellData{Obj: obj}, nil, nil))

	if !strings.Contains(html, `data-testid="object-local-edit-note"`) {
		t.Fatalf("a source-owned object's edit page must carry the local-edit note:\n%s", html)
	}
	for _, want := range []string{"mirrored from a data source", "Pinned: body, labels, title."} {
		if !strings.Contains(html, want) {
			t.Errorf("local-edit note missing %q:\n%s", want, html)
		}
	}
}

func TestObjectDetailPageOmitsLocalEditNoteForUnmirroredObject(t *testing.T) {
	obj := &GraphObject{ID: "o1", Type: "Note", Name: "Hand entered"}
	html := renderHTML(t, ObjectDetailPage(objectDetailShellData{Obj: obj}, nil, nil))
	if strings.Contains(html, `data-testid="object-local-edit-note"`) {
		t.Errorf("an unmirrored object must not claim its edits are pinned:\n%s", html)
	}
}

func TestObjectMirroredFromSource(t *testing.T) {
	if objectMirroredFromSource(GraphObject{DataClass: "synthesized"}) {
		t.Error("a synthesized object with no external reference is not mirrored")
	}
	if !objectMirroredFromSource(GraphObject{DataClass: "source"}) {
		t.Error("a source-classified object is mirrored")
	}
	if !objectMirroredFromSource(GraphObject{DataClass: "adopted"}) {
		t.Error("an adopted object is mirrored")
	}
	if !objectMirroredFromSource(GraphObject{Properties: map[string]any{
		"source_id":   "src",
		"external_id": "acme/repo#1",
	}}) {
		t.Error("an external-reference row is mirrored even while synthesized")
	}
	// One half of the reference is not an identity.
	if objectMirroredFromSource(GraphObject{Properties: map[string]any{"source_id": "src"}}) {
		t.Error("an object with only source_id is not mirrored")
	}
}

func TestObjectLocalEditPinsToleratesShapes(t *testing.T) {
	pins := objectLocalEditPins(GraphObject{Properties: map[string]any{
		"_local_edits": map[string]any{"properties": []string{"labels", "body"}},
	}})
	if strings.Join(pins, ",") != "body,labels" {
		t.Errorf("pins = %v, want sorted [body labels]", pins)
	}
	if pins := objectLocalEditPins(GraphObject{Properties: map[string]any{"body": "x"}}); len(pins) != 0 {
		t.Errorf("an object with no record must pin nothing, got %v", pins)
	}
	if pins := objectLocalEditPins(GraphObject{Properties: map[string]any{"_local_edits": "nonsense"}}); len(pins) != 0 {
		t.Errorf("a malformed record must pin nothing, got %v", pins)
	}
}

func TestObjectLocalEditNoteWithoutPins(t *testing.T) {
	note := objectLocalEditNote(nil)
	if strings.Contains(note, "Pinned:") {
		t.Errorf("a record with no pins must not list any: %q", note)
	}
	if !strings.Contains(note, "pinned as local edits") {
		t.Errorf("note must state what an edit does: %q", note)
	}
}

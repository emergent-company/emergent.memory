package graph

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// local_edits_test.go covers the pure half of #1750: the record that pins a
// person's edit of a source-mirrored object, and the overlay a source push
// applies over it. The database half (a real patch followed by a real sync)
// lives in local_edits_db_test.go.

// TestRecordAndParseLocalEdits pins the stored shape: a sorted, deduped list of
// property names plus a title flag, with internal keys and work state never
// recorded.
func TestRecordAndParseLocalEdits(t *testing.T) {
	props := recordLocalPropertyEdits(nil, []string{"body", "body", "status", "_sources", "title", "assignee"})
	pinned := parseLocalEdits(props)
	assert.Equal(t, []string{"assignee", "body", "title"}, pinned.Properties,
		"pinned keys are sorted and deduped; status and internal keys are never pinned")
	assert.False(t, pinned.Title)

	props = recordLocalTitleEdit(props)
	pinned = parseLocalEdits(props)
	assert.True(t, pinned.Title, "the title is pinned separately from the property list")
	assert.Equal(t, []string{"assignee", "body", "title"}, pinned.Properties,
		"pinning the title must not disturb the property list")
}

// TestRecordLocalEditsIsIdempotent guards the content hash: re-recording the
// same edits must return the identical map so an unrelated write is a no-op.
func TestRecordLocalEditsIsIdempotent(t *testing.T) {
	props := recordLocalPropertyEdits(nil, []string{"body"})
	again := recordLocalPropertyEdits(props, []string{"body"})
	assert.Equal(t, props, again)

	titled := recordLocalTitleEdit(props)
	assert.Equal(t, titled, recordLocalTitleEdit(titled))
}

// TestParseLocalEditsToleratesJSONShape: after a JSONB round-trip the list is
// []any of strings, not []string. A malformed record reads as nothing pinned.
func TestParseLocalEditsToleratesJSONShape(t *testing.T) {
	props := map[string]any{localEditsKey: map[string]any{
		"properties": []any{"body", "labels", 7},
		"title":      true,
	}}
	pinned := parseLocalEdits(props)
	assert.Equal(t, []string{"body", "labels"}, pinned.Properties)
	assert.True(t, pinned.Title)

	for _, malformed := range []any{nil, "nonsense", []any{"body"}, map[string]any{"title": "yes"}} {
		assert.True(t, parseLocalEdits(map[string]any{localEditsKey: malformed}).empty(),
			"malformed record %v must read as nothing pinned", malformed)
	}
}

// TestPreserveLocalEditsKeepsPersonValue is the core overlay: the source's push
// replaces everything it owns, but a pinned key keeps the person's value, an
// unpinned key takes the source's, and a key the person deleted stays deleted.
func TestPreserveLocalEditsKeepsPersonValue(t *testing.T) {
	head := map[string]any{
		"body":        "edited by a person",
		"labels":      "person labels",
		"head_sha":    "aaa",
		"source_id":   "src",
		"external_id": "acme/repo#1",
		localEditsKey: map[string]any{
			"properties": []string{"body", "labels"},
		},
	}
	incoming := map[string]any{
		"body":        "from the source",
		"labels":      "source labels",
		"head_sha":    "bbb",
		"source_id":   "src",
		"external_id": "acme/repo#1",
	}

	out := preserveLocalEdits(head, incoming)

	assert.Equal(t, "edited by a person", out["body"], "a pinned property keeps the person's value")
	assert.Equal(t, "person labels", out["labels"], "a pinned property keeps the person's value")
	assert.Equal(t, "bbb", out["head_sha"], "an unpinned property takes the source's value")
	assert.Equal(t, head[localEditsKey], out[localEditsKey], "the pin record is carried forward")

	// A pinned key the person deleted must not come back on the next push.
	deleted := preserveLocalEdits(
		map[string]any{localEditsKey: map[string]any{"properties": []string{"body"}}},
		map[string]any{"body": "from the source", "head_sha": "bbb"},
	)
	_, present := deleted["body"]
	assert.False(t, present, "a pinned deletion survives the push")
	assert.Equal(t, "bbb", deleted["head_sha"])
}

// TestPreserveLocalEditsNoPinsIsANoOp: an unpinned object is written exactly as
// the source sent it, and the incoming map is not mutated when nothing is
// pinned (it may alias the caller's request).
func TestPreserveLocalEditsNoPinsIsANoOp(t *testing.T) {
	incoming := map[string]any{"body": "from the source"}
	out := preserveLocalEdits(map[string]any{"body": "old"}, incoming)
	assert.Equal(t, incoming, out)
}

// TestCarryLocalEditsSurvivesUnrelatedWrite: upsert replaces the property map,
// so an unrelated write must re-attach the record instead of dropping it.
func TestCarryLocalEditsSurvivesUnrelatedWrite(t *testing.T) {
	head := map[string]any{localEditsKey: map[string]any{"properties": []string{"body"}}}
	out := carryLocalEdits(head, map[string]any{"head_sha": "bbb"})
	assert.Equal(t, head[localEditsKey], out[localEditsKey])
	assert.Equal(t, "bbb", out["head_sha"])
}

// TestChangedPropertyKeys covers the record trigger: changed values, deleted
// keys, and the exclusion of internal keys and work state.
func TestChangedPropertyKeys(t *testing.T) {
	oldProps := map[string]any{
		"body":        "old",
		"labels":      "old",
		"head_sha":    "aaa",
		"gone":        "was here",
		"status":      "open",
		"_sources":    []any{"provenance"},
		"source_id":   "src",
		"external_id": "acme/repo#1",
	}
	newProps := map[string]any{
		"body":        "old",
		"labels":      "new",
		"head_sha":    "aaa",
		"status":      "in_progress",
		"_sources":    []any{"other provenance"},
		"source_id":   "src",
		"external_id": "acme/repo#1",
	}

	got := changedPropertyKeys(oldProps, newProps)
	assert.Equal(t, []string{"gone", "labels"}, got,
		"only pinnable, genuinely changed (or removed) keys are pinned")
}

// TestSourceMirrored covers both ways a record is mirrored: source ownership and
// the external-reference identity a GitHub-synced row carries.
func TestSourceMirrored(t *testing.T) {
	sourceID := uuid.New()
	assert.False(t, sourceMirrored(nil))
	assert.False(t, sourceMirrored(&GraphObject{DataClass: DataClassSynthesized}),
		"an ordinary synthesized object is not mirrored")
	assert.True(t, sourceMirrored(&GraphObject{DataClass: DataClassSource, OwnerSourceID: &sourceID}))
	assert.True(t, sourceMirrored(&GraphObject{DataClass: DataClassAdopted, OwnerSourceID: &sourceID}))
	assert.True(t, sourceMirrored(&GraphObject{
		DataClass: DataClassSynthesized,
		Properties: map[string]any{
			ExternalRefSourceIDProperty:   sourceID.String(),
			ExternalRefExternalIDProperty: "acme/repo#1",
		},
	}), "an external-ref row is mirrored even while it is still synthesized")
}

// TestLocalEditsRecordDoesNotChangeUnpinnedObject: recording nothing must leave
// the map exactly as it was, so a read-only path is never credited with a write.
func TestLocalEditsRecordDoesNotChangeUnpinnedObject(t *testing.T) {
	props := map[string]any{"body": "x"}
	require.Equal(t, props, recordLocalPropertyEdits(props, nil))
	require.Equal(t, props, recordLocalPropertyEdits(props, []string{"status", "_local_edits"}))
}

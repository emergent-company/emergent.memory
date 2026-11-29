package graph

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestWorkObjectLockKeyPrefersTheExternalRef pins the precedence the writer
// depends on: a source-synced object is upserted by CreateOrUpdateByExternalRef
// under the reference lock, so a work-status transition on the same row must
// take that same lock. If it preferred the key, a row carrying both a key and
// an external reference could be written under two different locks at once — and
// the key-based unique index is partial on `key IS NOT NULL`, so it would not
// notice the second HEAD.
func TestWorkObjectLockKeyPrefersTheExternalRef(t *testing.T) {
	sourceID := uuid.New()
	ref := NewExternalRef(sourceID, "acme/repo#7", "security")

	key := "legacy-key"
	both := &GraphObject{Key: &key, Properties: map[string]any{
		ExternalRefSourceIDProperty:   ref.SourceID,
		ExternalRefExternalIDProperty: ref.ExternalID,
		ExternalRefLaneProperty:       ref.Lane,
	}}
	require.Equal(t, ref.LockKey(), workObjectLockKey(both),
		"an object with an external reference must lock on it, not on its key")

	keyed := &GraphObject{Key: &key, Properties: map[string]any{"title": "no ref"}}
	require.Equal(t, "legacy-key", workObjectLockKey(keyed),
		"an object with no external reference still locks on its key")

	require.Empty(t, workObjectLockKey(&GraphObject{Properties: map[string]any{"title": "no handle"}}),
		"an object with neither falls back to the per-object lock")

	// A partially stamped identity is not an identity: the lock key must not be
	// built from a missing coordinate, or two different objects would share it.
	partial := &GraphObject{Properties: map[string]any{ExternalRefSourceIDProperty: ref.SourceID}}
	require.Empty(t, workObjectLockKey(partial))
}

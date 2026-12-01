package extraction

// #1586: a type's registry `enabled` flag is the toggle an operator flips on the
// type itself, and the Schema page hides a disabled row (the list defaults to
// enabled_only). It has to mean the same thing to extraction, which used to
// build its offered set from the packs alone — so "off" removed the type from
// the list while extraction kept emitting it. These are the hermetic halves of
// that rule; schema_provider_disabled_db_test.go covers the live-registry read.

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDropDisabledOfferedTypeNames(t *testing.T) {
	t.Run("no disabled names leaves the offer untouched", func(t *testing.T) {
		offered := map[string]struct{}{"Person": {}, "Movie": {}}

		dropDisabledOfferedTypeNames(offered, map[string]struct{}{})

		assert.Equal(t, map[string]struct{}{"Person": {}, "Movie": {}}, offered,
			"a project with no disabled row must keep offering every declared type")
	})

	t.Run("a disabled name is removed from the offer", func(t *testing.T) {
		offered := map[string]struct{}{"Person": {}, "Movie": {}}

		dropDisabledOfferedTypeNames(offered, map[string]struct{}{"movie": {}})

		assert.Equal(t, map[string]struct{}{"Person": {}}, offered)
	})

	t.Run("matching folds case like the registry's uniqueness index", func(t *testing.T) {
		offered := map[string]struct{}{"Person": {}, "creativework": {}}

		// The registry row's spelling is what the disabled read folds; a row
		// written as `CreativeWork` disables a pack declaration spelled
		// `creativework` because the registry's unique index folds
		// lower(type_name) and the write paths treat them as one type.
		dropDisabledOfferedTypeNames(offered, map[string]struct{}{"creativework": {}, "person": {}})

		assert.Empty(t, offered)
	})

	t.Run("a disabled name that is not offered costs nothing", func(t *testing.T) {
		offered := map[string]struct{}{"Person": {}}

		dropDisabledOfferedTypeNames(offered, map[string]struct{}{"ghost": {}})

		assert.Equal(t, map[string]struct{}{"Person": {}}, offered)
	})
}

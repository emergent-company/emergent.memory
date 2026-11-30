package blueprints

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/skills"
)

// A server-side apply that supplies no provenance is itself the provenance:
// skills it creates must carry source=blueprint, the value the CLI applier
// stamps. An explicit override (the marketplace install path) must win.
func TestSkillProvenanceOrDefault(t *testing.T) {
	t.Parallel()

	t.Run("nil defaults to blueprint", func(t *testing.T) {
		t.Parallel()

		got := skillProvenanceOrDefault(nil)
		require.NotNil(t, got)
		assert.Equal(t, skills.SourceBlueprint, got.Source)
		assert.Empty(t, got.SourceURL)
	})

	t.Run("explicit marketplace override is preserved", func(t *testing.T) {
		t.Parallel()

		prov := &SkillProvenance{
			Source:    skills.SourceMarketplace,
			SourceURL: "https://market.example/listings/demo",
		}
		assert.Same(t, prov, skillProvenanceOrDefault(prov))
	})
}

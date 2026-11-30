package blueprints

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/skills"
)

func writeSkillBlueprintDir(t *testing.T, name, skillName string) string {
	t.Helper()
	dir := t.TempDir()
	manifest := BlueprintManifest{
		Skills: []SkillManifest{{
			Name:        skillName,
			Description: "A blueprint skill",
			Content:     "# blueprint skill",
		}},
	}
	raw, err := json.Marshal(blueprintDescriptor{
		Name:              name,
		Version:           "1.0.0",
		Description:       "local blueprint",
		Author:            "Acme",
		BlueprintManifest: manifest,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blueprint.json"), raw, 0o644))
	return dir
}

func TestImportFromLocalDirRecordsMarketOriginAndSkillProvenance(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	name := uniqueName("market-local")
	skillName := "market-skill-" + uuid.NewString()[:8]
	dir := writeSkillBlueprintDir(t, name, skillName)
	sourceURL := "https://market.example/listings/demo"

	bp, err := svc.ImportFromLocalDir(ctx, projectID, &LocalImportRequest{
		Root:            dir,
		Apply:           true,
		Origin:          OriginMarket,
		SourceKind:      "market",
		SourceURL:       sourceURL,
		SkillProvenance: &SkillProvenance{Source: "marketplace", SourceURL: sourceURL},
	})
	require.NoError(t, err)
	assert.Equal(t, OriginMarket, bp.Origin)
	assert.Equal(t, sourceURL, bp.SourceURL)

	got, err := svc.GetBlueprint(ctx, projectID, bp.ID)
	require.NoError(t, err)
	assert.Equal(t, OriginMarket, got.Origin)

	skillsList, err := svc.skillsRepo.FindAll(ctx, nil, nil)
	require.NoError(t, err)
	var found bool
	for _, sk := range skillsList {
		if sk.Name != skillName {
			continue
		}
		found = true
		require.NotNil(t, sk.Metadata)
		assert.Equal(t, "marketplace", sk.Metadata.Source)
		assert.Equal(t, sourceURL, sk.Metadata.SourceURL)
	}
	assert.True(t, found, "created skill not found")

	// A repeat import of the same content is idempotent: same blueprint row,
	// no duplicate.
	again, err := svc.ImportFromLocalDir(ctx, projectID, &LocalImportRequest{
		Root:            dir,
		Apply:           true,
		Origin:          OriginMarket,
		SourceKind:      "market",
		SourceURL:       sourceURL,
		SkillProvenance: &SkillProvenance{Source: "marketplace", SourceURL: sourceURL},
	})
	require.NoError(t, err)
	assert.Equal(t, bp.ID, again.ID)
}

// TestImportFromLocalDirDefaultsSkillProvenanceToBlueprint pins the server-side
// direction: a directory import applied without an explicit provenance stamps
// source=blueprint on the skills it creates, matching the CLI applier. The
// marketplace override direction is pinned by
// TestImportFromLocalDirRecordsMarketOriginAndSkillProvenance.
func TestImportFromLocalDirDefaultsSkillProvenanceToBlueprint(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	name := uniqueName("blueprint-local")
	skillName := "blueprint-skill-" + uuid.NewString()[:8]
	dir := writeSkillBlueprintDir(t, name, skillName)

	bp, err := svc.ImportFromLocalDir(ctx, projectID, &LocalImportRequest{Root: dir, Apply: true})
	require.NoError(t, err)
	assert.Equal(t, OriginImport, bp.Origin)

	skillsList, err := svc.skillsRepo.FindAll(ctx, nil, nil)
	require.NoError(t, err)
	sk := findSkillByName(t, skillsList, skillName)
	require.NotNil(t, sk.Metadata)
	assert.Equal(t, skills.SourceBlueprint, sk.Metadata.Source)
	assert.Empty(t, sk.Metadata.SourceURL)
}

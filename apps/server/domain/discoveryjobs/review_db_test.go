package discoveryjobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// reviewHarness builds a project with one live declaration and a pending
// discovery pack, which is the state the review page reads.
type reviewHarness struct {
	ctx       context.Context
	repo      *Repository
	svc       *Service
	projectID uuid.UUID
}

func newReviewHarness(t *testing.T) *reviewHarness {
	t.Helper()
	ctx := context.Background()
	testDB := testdb.SetupTestDBOrFail(t, ctx, "discoveryjobs_review")
	t.Cleanup(testDB.Close)

	orgID := uuid.NewString()
	projectID := uuid.New()
	_, err := testDB.DB.NewRaw(
		`INSERT INTO kb.orgs (id, name, created_at, updated_at) VALUES (?, 'T', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = testDB.DB.NewRaw(
		`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at) VALUES (?, 'T', ?, now(), now())`,
		projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	repo := NewRepository(testDB.DB, quietLogger())
	return &reviewHarness{
		ctx:       ctx,
		repo:      repo,
		svc:       &Service{repo: repo, log: quietLogger()},
		projectID: projectID,
	}
}

// registerType writes one live registry row, the way a project reviewing a pack
// earlier (or the registry API) leaves it.
func (h *reviewHarness) registerType(t *testing.T, typeName, definition string) {
	t.Helper()
	_, err := h.repo.db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled)
		VALUES (?, ?, 'custom', 1, ?::jsonb, true)
	`, h.projectID, typeName, definition).Exec(h.ctx)
	require.NoError(t, err)
}

// pendingPack writes the pack a discovery run leaves behind and returns its id.
func (h *reviewHarness) pendingPack(t *testing.T, objectTypes JSONMap, jobID *uuid.UUID) uuid.UUID {
	t.Helper()
	packID, err := h.repo.CreateMemorySchema(h.ctx, CreateMemorySchemaParams{
		Name:              "Proposed Pack",
		Version:           "1.0.0",
		Description:       "From a discovery run",
		ObjectTypeSchemas: objectTypes,
		Source:            "discovered",
		DiscoveryJobID:    jobID,
		PendingReview:     true,
		ProjectID:         &h.projectID,
	})
	require.NoError(t, err)
	return packID
}

// TestReviewPackDescribesTheInstall pins the review answer for a pack whose
// types are placed, reused and projected: the parent, the ancestor chain, the
// materialised ancestors and the reuse marker are the install's own, and the
// button is enabled because the install accepts the pack.
func TestReviewPackDescribesTheInstall(t *testing.T) {
	h := newReviewHarness(t)
	h.registerType(t, "Person", `{"type":"object","properties":{"name":{"type":"string"}}}`)

	packID := h.pendingPack(t, JSONMap{
		// A new type under a live parent.
		"Engineer": JSONMap{
			"parent":     "Person",
			"properties": JSONMap{"team": JSONMap{"type": "string"}},
		},
		// A type the project already declares: the install refreshes it.
		"Person": JSONMap{
			"properties": JSONMap{"nickname": JSONMap{"type": "string"}},
		},
		// A catalogue-only parent chain: the install materialises both ancestors.
		"Documentary": JSONMap{"parent": "Movie"},
	}, nil)

	review, err := h.svc.ReviewPack(h.ctx, h.projectID, packID)
	require.NoError(t, err)
	require.True(t, review.Installable, "a provable pack must be installable")
	require.Empty(t, review.Blocked)
	require.Empty(t, review.Refusal)
	require.Equal(t, "Proposed Pack", review.PackName)
	require.Len(t, review.Types, 3)

	byName := map[string]PackReviewType{}
	for _, entry := range review.Types {
		byName[entry.Name] = entry
	}

	engineer := byName["Engineer"]
	require.Equal(t, "Person", engineer.Parent)
	require.Equal(t, []string{"Person"}, engineer.Ancestors)
	require.Empty(t, engineer.ProjectedAncestors)
	require.False(t, engineer.Reused, "a name the project does not hold is not reused")
	require.Equal(t, "install", engineer.Action)

	person := byName["Person"]
	require.True(t, person.Reused, "a live declaration is not created by this install")
	require.Equal(t, "skip", person.Action,
		"the project's own type is not this pack's to replace, so the install leaves it alone")

	documentary := byName["Documentary"]
	require.Equal(t, "Movie", documentary.Parent)
	require.Equal(t, []string{"Movie", "CreativeWork"}, documentary.Ancestors)
	require.Equal(t, []string{"Movie", "CreativeWork"}, documentary.ProjectedAncestors,
		"both ancestors are uninstalled, so the install materialises both")

	require.Equal(t, []string{"CreativeWork", "Movie"}, review.Projected,
		"the install writes ancestors first")
}

// TestReviewPackBlocksAnUnresolvedParent pins the one state the page must
// disable: the install gate refuses a parent that resolves neither in the
// project nor in the catalogue, so the page names the type and the parent rather
// than offering a button that would fail.
func TestReviewPackBlocksAnUnresolvedParent(t *testing.T) {
	h := newReviewHarness(t)

	packID := h.pendingPack(t, JSONMap{
		"Engineer": JSONMap{"parent": "Staff"},
	}, nil)

	review, err := h.svc.ReviewPack(h.ctx, h.projectID, packID)
	require.NoError(t, err)
	require.False(t, review.Installable, "an install the gate refuses must not be offered")
	require.Len(t, review.Blocked, 1)
	require.Equal(t, "Engineer", review.Blocked[0].TypeName)
	require.Contains(t, review.Blocked[0].Reason, `"Staff"`)
	require.Contains(t, review.Blocked[0].Reason, `"Engineer"`)
	require.Empty(t, review.Types, "a refused pack has no install to describe")
}

// TestReviewPackNamesAPropertyConflict pins the per-type attribution a property
// conflict gets. The ancestor here is catalogue-only — the pack does not carry
// CreativeWork, the install projection materialises it from the shipped
// catalogue — which is the state that used to reach the page as one whole-set
// refusal with no type to fix.
func TestReviewPackNamesAPropertyConflict(t *testing.T) {
	h := newReviewHarness(t)

	packID := h.pendingPack(t, JSONMap{
		"Report": JSONMap{
			"parent":     "CreativeWork",
			"properties": JSONMap{"author_name": JSONMap{"type": "array"}},
		},
	}, nil)

	review, err := h.svc.ReviewPack(h.ctx, h.projectID, packID)
	require.NoError(t, err)
	require.False(t, review.Installable, "an install the gate refuses must not be offered")
	require.Empty(t, review.Refusal, "a property conflict is attributed to the declaring type")
	require.Len(t, review.Blocked, 1)
	require.Equal(t, "Report", review.Blocked[0].TypeName)
	require.Contains(t, review.Blocked[0].Reason, `"Report"`)
	require.Contains(t, review.Blocked[0].Reason, `"author_name"`)
	require.Contains(t, review.Blocked[0].Reason, "type=array")
	require.Contains(t, review.Blocked[0].Reason, "type=string")
	require.Empty(t, review.Types, "a refused pack has no install to describe")
}

// TestReviewPackRefusesAnInstalledPack pins that the review is a read of a
// proposal: a pack the project already installed is not offered for review
// again.
func TestReviewPackRefusesAnInstalledPack(t *testing.T) {
	h := newReviewHarness(t)

	packID := h.pendingPack(t, JSONMap{"Engineer": JSONMap{"parent": "Person"}}, nil)
	_, err := h.repo.db.NewRaw(
		`UPDATE kb.graph_schemas SET pending_review = false WHERE id = ?`, packID).Exec(h.ctx)
	require.NoError(t, err)

	_, err = h.svc.ReviewPack(h.ctx, h.projectID, packID)
	require.Error(t, err)
}

// TestReviewPackSplitsExtensionCandidates pins the added/changed split: the
// candidate row stores only the parts of a proposal the registered type does not
// carry, so the page compares each proposed property with the registered
// declaration to say which side it falls on — and a property that matches the
// declaration appears on neither.
func TestReviewPackSplitsExtensionCandidates(t *testing.T) {
	h := newReviewHarness(t)
	h.registerType(t, "Organization",
		`{"type":"object","properties":{"name":{"type":"string"},"title":{"type":"string"}}}`)

	// The job's organization must exist for the insert to satisfy its foreign key.
	var orgID uuid.UUID
	require.NoError(t, h.repo.db.NewRaw(
		`SELECT organization_id FROM kb.projects WHERE id = ?`, h.projectID).Scan(h.ctx, &orgID))
	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: orgID,
		ProjectID:      h.projectID,
		Status:         StatusCompleted,
	}
	require.NoError(t, h.repo.Create(h.ctx, job))

	h.svc.recordCandidateExtensions(h.ctx, job.ID, []TypeExtension{
		{
			ProposedName: "Organisation",
			ExtendsType:  "Organization",
			// founded is absent from the declaration (added); name carries a
			// narrower definition (changed); title matches (neither).
			ProposedProperties: map[string]any{
				"founded": map[string]any{"type": "number"},
				"name":    map[string]any{"type": "string", "maxLength": float64(80)},
				"title":   map[string]any{"type": "string"},
			},
			AddedProperties:   []string{"founded"},
			ChangedProperties: []string{"name"},
			MissingRequired:   []string{"email"},
			Confidence:        0.9,
		},
	})

	packID := h.pendingPack(t, JSONMap{"Organization": JSONMap{"properties": JSONMap{}}}, &job.ID)

	review, err := h.svc.ReviewPack(h.ctx, h.projectID, packID)
	require.NoError(t, err)
	require.Len(t, review.Extensions, 1, "one row per extended type")
	extension := review.Extensions[0]
	require.Equal(t, "Organization", extension.TypeName)
	require.Equal(t, []string{"founded"}, extension.Added)
	require.Equal(t, []string{"name"}, extension.Changed)
	require.Equal(t, []string{"email"}, extension.Required)
	require.False(t, extension.DefinitionOnly)
	require.Equal(t, float32(0.9), extension.Confidence)
	// The run's own sentence travels with the split, so the page can name the
	// proposal the run refused without re-deriving it from the properties.
	require.Len(t, extension.Reasons, 1)
	require.Contains(t, extension.Reasons[0], `proposal "Organisation"`)
	require.Contains(t, extension.Reasons[0], "adds properties founded")
}

// TestReviewPackMarksADefinitionOnlyExtension pins the honest fallback: a
// proposal that differed only at the type level leaves a row with no property
// difference, and the page says so rather than rendering an empty extension.
func TestReviewPackMarksADefinitionOnlyExtension(t *testing.T) {
	h := newReviewHarness(t)
	h.registerType(t, "Organization", `{"type":"object","properties":{}}`)

	var orgID uuid.UUID
	require.NoError(t, h.repo.db.NewRaw(
		`SELECT organization_id FROM kb.projects WHERE id = ?`, h.projectID).Scan(h.ctx, &orgID))
	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: orgID,
		ProjectID:      h.projectID,
		Status:         StatusCompleted,
	}
	require.NoError(t, h.repo.Create(h.ctx, job))

	h.svc.recordCandidateExtensions(h.ctx, job.ID, []TypeExtension{{
		ProposedName:       "Organisation",
		ExtendsType:        "Organization",
		ProposedProperties: map[string]any{},
		ChangedDefinition:  []string{"additionalProperties"},
		Confidence:         0.5,
	}})

	packID := h.pendingPack(t, JSONMap{"Organization": JSONMap{"properties": JSONMap{}}}, &job.ID)

	review, err := h.svc.ReviewPack(h.ctx, h.projectID, packID)
	require.NoError(t, err)
	require.Len(t, review.Extensions, 1)
	require.True(t, review.Extensions[0].DefinitionOnly,
		"a type-level-only change carries no property difference and must say so")
}

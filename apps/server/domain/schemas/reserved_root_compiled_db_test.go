package schemas_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestCompiledTypesByProjectDropsTheStaleReservedRoot covers #1570 against a live
// database: a project whose object-type pack was installed before #1515 still
// declares the reserved root (the stored pack is not rewritten), so the compiled
// read used to surface `Thing` as an ordinary selectable type. A picker then
// offered it and saving the picker was a 400, because the allowlist write refuses
// the exact reserved spelling.
//
// The filter runs after the tree resolves, so the real types keep the parent and
// ancestors the pack declared — including the root as the terminal ancestor —
// and only the root's own entry disappears. A case variant of the root is a
// project type of its own (design D3/D8) and must stay.
//
// Requires Postgres; testutil.SetupTestDBOrFail skips when the database is
// unreachable.
func TestCompiledTypesByProjectDropsTheStaleReservedRoot(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "schemas_stale_root")
	defer testDB.Close()

	db := testDB.GetDB()
	repo := schemas.NewRepository(db, slog.Default())

	orgID := uuid.NewString()
	if err := testutil.CreateTestOrganization(ctx, db, orgID, "Stale Root Test Org"); err != nil {
		t.Fatalf("create org: %v", err)
	}
	projectID := uuid.NewString()
	if err := testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Stale Root Project",
	}, testutil.AdminUser.ID); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// The shape a pre-#1515 catalogue install left behind: the stored pack
	// declares the root beside the types below it. Inserted directly because
	// CreatePack refuses a pack that declares the root (reserved_root_
	// declaration.go) and this fixture predates that guard by construction.
	now := time.Now()
	pack := &schemas.GraphMemorySchema{
		ID:        uuid.NewString(),
		Name:      "pre-1515-pack-" + uuid.NewString(),
		Version:   "1.0.0",
		ProjectID: &projectID,
		ObjectTypeSchemas: json.RawMessage(`[
			{"name":"Thing","properties":{}},
			{"name":"CreativeWork","parent":"Thing","properties":{}},
			{"name":"Movie","parent":"CreativeWork","properties":{}},
			{"name":"thing","properties":{}}
		]`),
		RelationshipTypeSchemas: json.RawMessage(`[]`),
		UIConfigs:               json.RawMessage(`{}`),
		ExtractionPrompts:       json.RawMessage(`{}`),
		PublishedAt:             &now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if _, err := db.NewInsert().Model(pack).Exec(ctx); err != nil {
		t.Fatalf("insert pack: %v", err)
	}
	if _, err := db.NewInsert().Model(&schemas.ProjectMemorySchema{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		SchemaID:    pack.ID,
		Active:      true,
		InstalledAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}).Exec(ctx); err != nil {
		t.Fatalf("insert project schema assignment: %v", err)
	}

	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	if err != nil {
		t.Fatalf("GetCompiledTypesByProject: %v", err)
	}

	byName := make(map[string]schemas.ObjectTypeSchema, len(compiled.ObjectTypes))
	for _, tp := range compiled.ObjectTypes {
		byName[tp.Name] = tp
	}
	if _, offered := byName[schemas.RootTypeName]; offered {
		t.Fatalf("the reserved root must not be a compiled type, got %+v", compiled.ObjectTypes)
	}
	if _, kept := byName["thing"]; !kept {
		t.Fatalf("a case variant of the root is a type of its own and must stay, got %+v", compiled.ObjectTypes)
	}

	movie, ok := byName["Movie"]
	if !ok {
		t.Fatalf("Movie missing from the compiled set: %+v", compiled.ObjectTypes)
	}
	if movie.Parent != "CreativeWork" {
		t.Errorf("Movie parent = %q, want CreativeWork", movie.Parent)
	}
	wantAncestors := []string{"CreativeWork", schemas.RootTypeName}
	if len(movie.Ancestors) != len(wantAncestors) ||
		movie.Ancestors[0] != wantAncestors[0] || movie.Ancestors[1] != wantAncestors[1] {
		t.Errorf("Movie ancestors = %v, want %v: dropping the root entry must not rewrite the chain",
			movie.Ancestors, wantAncestors)
	}
}

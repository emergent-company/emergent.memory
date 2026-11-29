package schemas_test

import (
	"testing"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestAssignPackWithTypesMatchesExistingTypeCaseInsensitively is the install
// half of the case-folded lookup. Type names are unique per project without
// regard to case (uq_object_schema_registry_project_type_lower), so an install
// whose pack declares `Person` in a project that already holds `person` must
// resolve the existing row and report it, not attempt a second insert and abort
// the whole install on the unique index.
func TestAssignPackWithTypesMatchesExistingTypeCaseInsensitively(t *testing.T) {
	ctx, repo, db, projectID, _ := setupRollbackTest(t)

	// A user-created type, owned by no pack, spelled in lower case.
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled)
		VALUES (?, 'person', 'custom', 1,
		        '{"type":"object","properties":{"name":{"type":"string"}}}'::jsonb, true)
	`, projectID).Exec(ctx); err != nil {
		t.Fatalf("seed lower-case type: %v", err)
	}

	pack := insertRollbackPack(t, ctx, db, "Case Fold Pack", "1.0.0",
		`[{"name":"Person","properties":{"name":{"type":"string"}}}]`)

	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	if err != nil {
		t.Fatalf("install must not fail when the project already holds the name in another case: %v", err)
	}
	if len(res.SkippedTypes) != 1 || res.SkippedTypes[0] != "Person" {
		t.Fatalf("skipped types = %v, want the cross-pack [Person]: the existing custom type is not this pack's to replace", res.SkippedTypes)
	}

	var folded int
	if err := db.NewRaw(`
		SELECT COUNT(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = 'person' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &folded); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if folded != 1 {
		t.Fatalf("rows spelling person = %d, want the one seeded row", folded)
	}
}

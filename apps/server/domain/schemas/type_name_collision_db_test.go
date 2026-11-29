package schemas_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// TestAssignPackRefusesCaseVariantTypeDeclarations is the #1289 install gate: a
// pack declaring "Person" and "person" folds to one registry row, so the install
// loop would store whichever declaration map iteration reached last. The install
// must refuse and name both spellings instead of picking one, and it must refuse
// the dry run too — a preview of a plan the install will not apply is not a
// preview of anything.
func TestAssignPackRefusesCaseVariantTypeDeclarations(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	tests := []struct {
		name          string
		objectSchemas string
	}{
		{
			name: "array format",
			objectSchemas: `[
				{"name":"Person","properties":{"name":{"type":"string"}}},
				{"name":"person","properties":{"email":{"type":"string"}}}
			]`,
		},
		{
			name:          "map format",
			objectSchemas: `{"Person":{"properties":{"name":{"type":"string"}}},"person":{"properties":{"email":{"type":"string"}}}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pack := insertRollbackPack(t, ctx, db, "case-variant-"+strings.ReplaceAll(tc.name, " ", "-"), "1.0.0", tc.objectSchemas)

			for _, dryRun := range []bool{true, false} {
				_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
					&schemas.AssignPackRequest{SchemaID: pack.ID, DryRun: dryRun})
				if err == nil {
					t.Fatalf("dryRun=%v: install accepted a pack declaring Person and person", dryRun)
				}
				for _, want := range []string{"invalid schema definitions", `"Person"`, `"person"`, "ignoring case"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("dryRun=%v: refusal %q does not mention %q", dryRun, err, want)
					}
				}
				if status, _ := apperror.ToHTTPError(err); status != http.StatusBadRequest {
					t.Errorf("dryRun=%v: refusal status = %d, want 400", dryRun, status)
				}
			}

			var registered int
			if err := db.NewRaw(`
				SELECT COUNT(*) FROM kb.project_object_schema_registry WHERE project_id = ?
			`, projectID).Scan(ctx, &registered); err != nil {
				t.Fatalf("count registry rows: %v", err)
			}
			if registered != 0 {
				t.Errorf("refused install left %d registry row(s), want none", registered)
			}

			var assignments int
			if err := db.NewRaw(`
				SELECT COUNT(*) FROM kb.project_schemas
				WHERE project_id = ? AND schema_id = ? AND removed_at IS NULL
			`, projectID, pack.ID).Scan(ctx, &assignments); err != nil {
				t.Fatalf("count assignments: %v", err)
			}
			if assignments != 0 {
				t.Errorf("refused install created %d assignment(s), want none", assignments)
			}
		})
	}
}

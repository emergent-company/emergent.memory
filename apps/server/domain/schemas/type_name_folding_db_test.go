package schemas_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// TestAssignPackWithTypesRefusesCaseFoldedDuplicateDeclarations is #1259's
// install-time guard: a pack that declares both `Person` and `person` plans two
// installs against the pre-install state, and the second insert aborts the whole
// install with a raw 23505 from the case-insensitive uniqueness index. The pack
// must be refused before any row is written, naming both declarations.
func TestAssignPackWithTypesRefusesCaseFoldedDuplicateDeclarations(t *testing.T) {
	ctx, repo, db, projectID, _ := setupRollbackTest(t)

	pack := insertRollbackPack(t, ctx, db, "Case Collision Pack", "1.0.0",
		`[{"name":"Person","properties":{"name":{"type":"string"}}},{"name":"person","properties":{"name":{"type":"string"}}}]`)

	_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	if err == nil {
		t.Fatal("the install must be refused when two declarations differ only in case")
	}

	apErr, ok := errors.AsType[*apperror.Error](err)
	if !ok {
		t.Fatalf("expected *apperror.Error, got %T: %v", err, err)
	}
	if apErr.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %v", apErr.HTTPStatus, http.StatusBadRequest, apErr.Message)
	}
	for _, declared := range []string{`"Person"`, `"person"`} {
		if !strings.Contains(apErr.Message, declared) {
			t.Errorf("message must name both declarations, missing %s: %s", declared, apErr.Message)
		}
	}

	// Refused up front means nothing was written: no assignment, no registry
	// row, so a retry after fixing the pack starts from a clean project.
	var assignments int
	if err := db.NewRaw(`SELECT COUNT(*) FROM kb.project_schemas WHERE project_id = ? AND schema_id = ?`,
		projectID, pack.ID).Scan(ctx, &assignments); err != nil {
		t.Fatalf("count assignments: %v", err)
	}
	if assignments != 0 {
		t.Errorf("assignments = %d, want 0", assignments)
	}
	var registryRows int
	if err := db.NewRaw(`SELECT COUNT(*) FROM kb.project_object_schema_registry WHERE project_id = ?`,
		projectID).Scan(ctx, &registryRows); err != nil {
		t.Fatalf("count registry rows: %v", err)
	}
	if registryRows != 0 {
		t.Errorf("registry rows = %d, want 0", registryRows)
	}
}

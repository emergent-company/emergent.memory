package schemaregistry

// Discovery of retired rows (issue #1328).
//
// Before this read, a retired type's row was addressable by exactly one string:
// the archived spelling `RetireType` returned in its response. The type list
// deliberately excludes retired rows, and the definition read resolves live
// rows only, so an operator who did not capture that spelling — or who reads the
// registry months later — had no API route back to the row and had to reach for
// psql.
//
// This is a read of its own rather than a flag that loosens an existing one.
// `superseded_at IS NULL` is what makes a row unofferable, and every list, count
// and resolve relies on it (repository_query_lint_test.go enforces it on raw
// reads). A discovery surface therefore names the complement explicitly:
// `superseded_at IS NOT NULL`. It is opt-in at the route level, so no caller can
// stumble into retired rows, and no existing read's predicate is weakened.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// RetiredTypeEntry is one retired registry row as the discovery read reports it.
//
// ArchivedTypeName is the spelling the row holds now. It is the address the
// version-history read accepts (#1319) and the only string that resolves the
// row, so this read's job is to hand it back. SupersededAt is when the row was
// retired. Both are columns: nothing here is inferred from the spelling.
//
// An original-name field is deliberately absent. `RetireType` and migration
// 00330 embed the declared name in the archived spelling, so it can be parsed
// out, but that is an inference about the row rather than something the row
// stores, and it would break for any future retirement spelling that does not
// embed the name. Making it a fact is a column (and a migration), which is its
// own change (#1328); until then the search filter below lets an operator find
// a row by any substring of the spelling it actually holds.
//
// The JSON keys follow the retirement response's (`RetiredType`), not the
// type-list DTO's, because a client that just retired a type already reads
// these names.
type RetiredTypeEntry struct {
	ID               string    `bun:"id" json:"id"`
	ArchivedTypeName string    `bun:"archived_type_name" json:"archivedTypeName"`
	SupersededAt     time.Time `bun:"superseded_at" json:"supersededAt"`
}

// ListRetiredTypes returns a project's retired registry rows, newest retirement
// first, optionally narrowed to spellings containing search.
//
// The read is deliberately not join-augmented like the type list: a retired row
// is not offered to anything, so object counts and relationships would be
// noise. The row's identity (id), the spelling that addresses it and when it was
// retired are the whole answer.
func (r *Repository) ListRetiredTypes(ctx context.Context, projectID, search string) ([]RetiredTypeEntry, error) {
	// Validate the project the same way the live type list does: an unknown
	// project is a bad request, not an empty list.
	var project Project
	if err := r.db.NewSelect().
		Model(&project).
		Where("id = ?", projectID).
		Scan(ctx); err != nil {
		return nil, fmt.Errorf("project not found: %s", projectID)
	}

	// One statement, so no clause can inherit a predicate from another: the
	// liveness predicate here is the deliberate complement, and the lint in
	// repository_query_lint_test.go reads it as such.
	sql := `
		SELECT id::text AS id, type_name AS archived_type_name, superseded_at
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
		  AND superseded_at IS NOT NULL
	`
	args := []interface{}{projectID}
	if search != "" {
		// A substring match over the stored spelling, which is what the operator
		// actually has when it is the archived name, and which still matches the
		// declared name a retirement embeds. It is a search, not a claim that the
		// stored spelling's prefix is the original name.
		sql += " AND type_name ILIKE ?"
		args = append(args, "%"+search+"%")
	}
	sql += `
		ORDER BY superseded_at DESC, type_name
	`

	rows := make([]RetiredTypeEntry, 0)
	if _, err := r.db.NewRaw(sql, args...).Exec(ctx, &rows); err != nil {
		return nil, fmt.Errorf("failed to query retired types: %w", err)
	}
	return rows, nil
}

// ListRetiredTypes handles GET /api/schema-registry/projects/:projectId/retired-types
// @Summary      List retired object types
// @Description  Returns the project's retired registry rows, newest retirement first. A retired row is never offered as a type: this read is the only route back to one, and each entry reports the archived spelling the version-history read accepts and when the row was retired. A row retired by RetireType or by the hierarchy migration embeds the name it was declared under in that spelling, so search can find it from the original name as well as the archived one.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        search query string false "Only rows whose archived spelling contains this substring (case-insensitive)"
// @Success      200 {array} RetiredTypeEntry "Retired rows, newest retirement first"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/retired-types [get]
// @Security     bearerAuth
func (h *Handler) ListRetiredTypes(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	retired, err := h.repo.ListRetiredTypes(c.Request().Context(), projectID, c.QueryParam("search"))
	if err != nil {
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		return apperror.NewInternal("failed to list retired types", err)
	}

	return c.JSON(http.StatusOK, retired)
}

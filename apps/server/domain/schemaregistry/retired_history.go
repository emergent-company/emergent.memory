package schemaregistry

// Reading the preserved version history of a retired type (issue #1319).
//
// Retiring a type renames its row to an archived spelling
// (`<name>~superseded-<id>`, retire.go) and stamps it superseded, so no live
// read resolves it — correctly, because a retired type must not be offered as a
// type. The versions it holds are kept, though, and the history read is the one
// operation that must reach them: they are the audit record of what the type
// looked like when we stopped offering it (design D14).
//
// The address is the row's own stored spelling, the one RetireType returned. The
// freed original name is deliberately not an address for a retired row: it may
// already belong to a new declaration with its own history, and answering both
// rows from one request would make `current_version` ambiguous. So the lookup
// below is an exact match on (project_id, type_name) with superseded_at IS NOT
// NULL, reached only by GetTypeVersionHistory after the live lookup reported the
// type absent. Every other read path keeps treating a retired row as absent.

import (
	"context"
	"fmt"
)

// retiredTypeRow is the part of a retired registry row the history read needs:
// the identity its version rows are keyed by, the spelling it now holds, and the
// version that was current when it was retired.
type retiredTypeRow struct {
	ID            string `bun:"id"`
	TypeName      string `bun:"type_name"`
	SchemaVersion int    `bun:"schema_version"`
}

// getRetiredTypeRow resolves a retired registry row by its exact archived
// spelling, or reports nil when the project holds no retired row spelled that
// way.
//
// The match is (project_id, type_name), the same project scoping as every other
// registry read, so one project's archived spelling can never answer another
// project's request. It is an equality on the stored spelling rather than a
// parse of the marker, so the collision forms 00330 and RetireType can produce —
// a lengthened id prefix, a nonce suffix — need no special handling and cannot
// be misread.
func (r *Repository) getRetiredTypeRow(ctx context.Context, projectID, typeName string) (*retiredTypeRow, error) {
	var rows []retiredTypeRow
	if _, err := r.db.NewRaw(`
		SELECT id, type_name, schema_version
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NOT NULL
	`, projectID, typeName).Exec(ctx, &rows); err != nil {
		return nil, fmt.Errorf("failed to query retired type: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

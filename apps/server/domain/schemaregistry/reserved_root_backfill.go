package schemaregistry

// Backfill of the synthetic root row an install materialised between #1433 and
// #1515, and of the stored pack declaration that produced it (design D3, task
// 2.14).
//
// The two halves are one state: an install in that window wrote the reserved root
// into its pack manifest and materialised a registry row for it (`source =
// 'template'`, `projected = false`, no parent, owned by that pack). The shipped
// catalogue was the install that did so in practice, but nothing here is
// catalogue-scoped: `source = 'template'` is the mark of *every*
// AssignPackWithTypes install and no pack name is checked, so a user-authored
// pack that declared the root is converged the same way. #1515 stopped the
// catalogue declaring the root, so a fresh install writes neither; but a project
// installed in the window keeps both, and nothing removes them. `planTypeActions`
// only walks the incoming pack's declarations, and the ancestry reconciliation
// validates a root row instead of deleting it, so every server start re-blesses
// the row and it keeps appearing in the registry-backed reads (discovery's
// existing-type list, the schema-registry list/get, the MCP type lists). The
// stored pack declaration outlives the row on every reader that takes pack JSON
// at face value — the extraction allowlist, which parses the assigned packs'
// declarations, and the pack editor's full definition read — so removing the row
// alone would not converge the project.
//
// The pass is the reconciler's first step, in the same per-project transaction
// and under the same tree lock, because that transaction is what already
// converges a project's registry at every server start and from
// `emergent-type-tree -apply`. Putting it elsewhere would need a second command
// nobody is prompted to run, or a second startup pass that could disagree with
// the tree assertion about the rows it is proving.
//
// It converges a *shape*, not an intent. The row cannot record whether a caller
// named the root or the ancestor closure implied it — every install in the
// window wrote the identical row — so there is no "legitimately installed" to
// classify; the pass reports the ids it changed. The root resolves as a parent,
// a terminal ancestor and a definition whether or not a row exists (design D3),
// so no flow needs the classification.
//
// Order is pack first, row second, generation last, all inside the caller's
// transaction: a project never commits a bumped generation over a row it still
// offers, and a failure rolls the whole step back so the next run repeats it
// from a state that still says "this row came from an install" (the row is the
// durable marker, because it is removed last).

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// legacyReservedRootRow is one live registry row an install wrote for the
// reserved root.
type legacyReservedRootRow struct {
	ID       string `bun:"id"`
	SchemaID string `bun:"schema_id"`
}

// legacyReservedRootRowSQL selects the exact shape an install wrote between
// #1433 and #1515.
//
// Every predicate is part of the shape, not a heuristic:
//   - `type_name` matches the reserved spelling exactly, so a row spelled in
//     another case is an ordinary project type adopted by the root (design D8)
//     and is never touched;
//   - `source = 'template'` and `projected = false` is the install writer's mark
//     (`planTypeActions`), which separates it from the reconciler's own root-row
//     cases — a root row seeded or written outside an install is `custom` — and
//     from an ancestor the reconcile pass projected. `source = 'template'` marks
//     every AssignPackWithTypes install, not only the catalogue's: the pass is
//     shape-scoped, and no pack name is checked;
//   - `parent_type IS NULL` is what the install wrote for a declaration with no
//     parent; a root row that declares one is the reconciler's repair case, not
//     this shape;
//   - `schema_id IS NOT NULL` is the pack the install owned the row from, which
//     is the declaration that has to be rewritten with it. The install always
//     sets it, so a row without one did not come from this path.
//
// Four of the clauses are pinned on their own by
// TestTreeReconcileLeavesRowsExcludedByEachPredicateClause, which seeds a row that
// matches the shape but for one clause: the clauses mask one another on real rows,
// so a deleted clause would otherwise land green. The exact-spelling clause is
// pinned by TestTreeReconcileLeavesARootRowThatDidNotComeFromAnInstall.
const legacyReservedRootRowSQL = `
	SELECT id, schema_id
	FROM kb.project_object_schema_registry
	WHERE project_id = ?
	  AND type_name = ?
	  AND superseded_at IS NULL
	  AND source = 'template'
	  AND projected = false
	  AND parent_type IS NULL
	  AND schema_id IS NOT NULL
	ORDER BY created_at, id
`

// backfillReservedRoot converges the pre-#1515 synthetic root for one project:
// refresh the stored pack declaration through the ordinary UpdatePack path,
// remove the registry row, then bump the schema generation so the resolver and
// compiled caches invalidate. It reports every id it changed on result.
func (r *TreeReconciler) backfillReservedRoot(
	ctx context.Context,
	tx bun.Tx,
	projectID string,
	result *TreeReconcileResult,
) error {
	var rows []legacyReservedRootRow
	if err := tx.NewRaw(legacyReservedRootRowSQL, projectID, catalog.RootTypeName).Scan(ctx, &rows); err != nil {
		return fmt.Errorf("read the legacy reserved root rows: %w", err)
	}
	for _, row := range rows {
		refreshed, err := r.refreshStoredPackDeclaration(ctx, tx, projectID, row.SchemaID)
		if err != nil {
			return err
		}
		if refreshed {
			result.ReservedRootPacksRefreshed = append(result.ReservedRootPacksRefreshed, row.SchemaID)
		}
		res, err := tx.NewRaw(`
			DELETE FROM kb.project_object_schema_registry
			WHERE id = ? AND project_id = ? AND superseded_at IS NULL
		`, row.ID, projectID).Exec(ctx)
		if err != nil {
			return fmt.Errorf("delete the legacy reserved root registry row %s: %w", row.ID, err)
		}
		if written, _ := res.RowsAffected(); written > 0 {
			result.ReservedRootRowsRemoved = append(result.ReservedRootRowsRemoved, row.ID)
		}
	}
	if len(result.ReservedRootRowsRemoved) == 0 {
		return nil
	}
	return bumpSchemaGeneration(ctx, tx, projectID)
}

// refreshStoredPackDeclaration rewrites one stored pack so it no longer
// declares the reserved root, whatever the pack is called. Everything else —
// description, the other object-type declarations, the relationship declarations
// and the UI configs — is written back through the ordinary UpdatePack path
// unchanged, so the pack's checksum and updated_at move with the content it now
// describes.
//
// A pack that no longer declares the root is left alone (nothing to write): that
// is a project whose row is the only remaining half of the state, reachable when
// someone has already edited the declaration away. A pack row that no longer
// exists is also left alone — there is no declaration to rewrite — and the
// caller still removes the row, which is the defect either way.
//
// The read takes the pack row's lock. Nothing about this pass is on a request
// path, and the alternative is a write based on a row that a concurrent
// UpdatePack committed over: the pack writer is last-writer-wins on the whole
// column, so reading it under `FOR UPDATE` is what keeps this pass from
// reverting an edit that landed between the read and the write.
func (r *TreeReconciler) refreshStoredPackDeclaration(
	ctx context.Context,
	tx bun.Tx,
	projectID, packID string,
) (bool, error) {
	var pack struct {
		Description             *string         `bun:"description"`
		ObjectTypeSchemas       json.RawMessage `bun:"object_type_schemas"`
		RelationshipTypeSchemas json.RawMessage `bun:"relationship_type_schemas"`
		UIConfigs               json.RawMessage `bun:"ui_configs"`
	}
	err := tx.NewRaw(`
		SELECT description, object_type_schemas, relationship_type_schemas, ui_configs
		FROM kb.graph_schemas
		WHERE id = ? AND project_id = ?
		FOR UPDATE
	`, packID, projectID).Scan(ctx, &pack)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the stored pack %s: %w", packID, err)
	}

	refreshed, changed, err := withoutReservedRootDeclaration(pack.ObjectTypeSchemas)
	if err != nil {
		return false, fmt.Errorf("refresh the stored pack %s: %w", packID, err)
	}
	if !changed {
		return false, nil
	}

	// UpdatePack is the writer an install and an API edit use, so the backfill
	// cannot reach a stored shape the ordinary path would not. It runs on the
	// backfill's transaction: the pack and the row it produced converge together.
	if _, err := schemas.NewRepository(tx, r.log).UpdatePack(ctx, packID, projectID, &schemas.UpdatePackRequest{
		Description:             pack.Description,
		ObjectTypeSchemas:       refreshed,
		RelationshipTypeSchemas: pack.RelationshipTypeSchemas,
		UIConfigs:               pack.UIConfigs,
	}); err != nil {
		return false, fmt.Errorf("refresh the stored pack %s: %w", packID, err)
	}
	return true, nil
}

// withoutReservedRootDeclaration removes the reserved root's declaration from a
// stored object-type payload, preserving the stored shape and every other
// declaration byte for byte.
//
// Both storage shapes are handled: the array of definitions the install,
// blueprint and HTTP writers produce, and the map keyed by type name the MCP and
// discovery writers produce. The match is the exact reserved spelling, the same
// rule the row predicate uses: a case variant is a project type (D8), and a
// declaration is only removed when it is the name the install wrote.
func withoutReservedRootDeclaration(data json.RawMessage) (json.RawMessage, bool, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return data, false, nil
	}
	switch trimmed[0] {
	case '[':
		var entries []json.RawMessage
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, false, fmt.Errorf("decode the stored object-type declarations: %w", err)
		}
		kept := make([]json.RawMessage, 0, len(entries))
		for _, entry := range entries {
			var declared struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(entry, &declared); err != nil {
				return nil, false, fmt.Errorf("decode a stored object-type declaration: %w", err)
			}
			if declared.Name == catalog.RootTypeName {
				continue
			}
			kept = append(kept, entry)
		}
		if len(kept) == len(entries) {
			return data, false, nil
		}
		out, err := json.Marshal(kept)
		if err != nil {
			return nil, false, fmt.Errorf("encode the refreshed object-type declarations: %w", err)
		}
		return out, true, nil
	case '{':
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, false, fmt.Errorf("decode the stored object-type declarations: %w", err)
		}
		changed := false
		for name := range entries {
			if name == catalog.RootTypeName {
				delete(entries, name)
				changed = true
			}
		}
		if !changed {
			return data, false, nil
		}
		out, err := json.Marshal(entries)
		if err != nil {
			return nil, false, fmt.Errorf("encode the refreshed object-type declarations: %w", err)
		}
		return out, true, nil
	default:
		return nil, false, fmt.Errorf("the stored object-type declarations are neither an array nor an object")
	}
}

// bumpSchemaGeneration advances the project's schema_generation, the cache key
// the compiled view's resolver invalidates on (schemas/type_tree.go). It is the
// same single-column bump projects.Repository.BumpSchemaGeneration runs; it
// cannot call that helper because domain/projects imports this package, and a
// backfill that skipped the bump would leave the resolver answering for a type
// set the project no longer holds.
func bumpSchemaGeneration(ctx context.Context, tx bun.Tx, projectID string) error {
	if _, err := tx.NewRaw(`
		UPDATE kb.projects
		SET schema_generation = schema_generation + 1
		WHERE id = ?
	`, projectID).Exec(ctx); err != nil {
		return fmt.Errorf("bump the project schema generation after removing the legacy reserved root row: %w", err)
	}
	return nil
}

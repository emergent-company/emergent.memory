package schemaregistry

// The retire side of the object-type tree (design D14, plan task 3.6, issue
// #1314).
//
// A delete removes the row, and `registry_versions.registry_id` cascades, so it
// takes the type's definition history with it. That is the honest meaning of a
// delete. A leaf whose history must survive is instead RETIRED in place, which is
// the same mechanism the hierarchy migration (`00330`) uses to collapse exact
// duplicate names: the row keeps its id (and therefore every version row that
// points at it), loses the live spelling for an archived one, and is stamped
// `superseded_at`, so it is no longer listed, counted or resolved as a live type.
//
// Retirement is a tree write for the same reason a delete is: a retired type is
// gone from the live set, so every child that resolves its parent edge to it
// would be left pointing at a type no live row holds — and the next
// reconciliation would repair those orphans (re-projecting a catalogue ancestor
// or adopting them under the root), silently changing the children's effective
// property set. So the child set is answered by liveChildrenOf, the same
// resolution the delete guard uses, and the refusal is the same 409.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/uptrace/bun"
)

// The archived-spelling format, in one place.
//
// This is a faithful copy of the probe in migration
// `00330_add_object_type_hierarchy.sql` (step 3), which is the other copy and the
// reason this one exists at all: a row retired here and a row retired by the
// migration must be indistinguishable, or a later migration or consistency check
// has to special-case two formats. Both start at eight hex characters of the
// row's id (dashes removed), lengthen by four up to the full 32, and only then
// start appending a nonce, until the candidate collides with nothing on
// `lower(type_name)`. Keep the two in step.
const (
	archivedSpellingMarker = "~superseded-"
	archivedInitialLength  = 8
	archivedLengthStep     = 4
	archivedMaxHexLength   = 32
	archivedMaxNonce       = 1000
)

// archivedSpelling is the candidate spelling for a row, at one point of the
// probe: `<name>~superseded-<first n hex of id>`, with `-<nonce>` appended once
// the hex suffix has run out of length.
//
// `~` is reserved from declared names (schemas.TypeNameArchiveMarker), so a
// spelling carrying it cannot be declared by a caller and the marker stays
// unambiguous.
func archivedSpelling(typeName, id string, hexLen, nonce int) string {
	flat := strings.ReplaceAll(id, "-", "")
	if hexLen > len(flat) {
		hexLen = len(flat)
	}
	candidate := typeName + archivedSpellingMarker + flat[:hexLen]
	if nonce > 0 {
		candidate += "-" + strconv.Itoa(nonce)
	}
	return candidate
}

// nextArchivedSpelling runs the migration's probe: the shortest id suffix that
// collides with nothing the project holds, then a nonce.
//
// `taken` is every folded spelling in the project, live and retired alike: the
// unique index is on `(project_id, lower(type_name))` over the whole table, so a
// retired spelling is not reusable either. Walks through it the way the
// migration's loop does, and returns the same error shape when it runs out, so an
// unreachable-but-possible failure reads the same from either side.
func nextArchivedSpelling(typeName, id string, taken map[string]struct{}) (string, error) {
	hexLen := archivedInitialLength
	nonce := 0
	for {
		candidate := archivedSpelling(typeName, id, hexLen, nonce)
		if _, collides := taken[strings.ToLower(candidate)]; !collides {
			return candidate, nil
		}
		if hexLen < archivedMaxHexLength {
			hexLen += archivedLengthStep
			continue
		}
		nonce++
		if nonce > archivedMaxNonce {
			return "", fmt.Errorf(
				"cannot find a free archived spelling for type %q (id %s) in project: rename it by hand, then retire it",
				typeName, id,
			)
		}
	}
}

// projectSpellings reads every type spelling the project holds, folded, with
// nothing excluded.
//
// This is deliberately not a live read: the probe has to see retired rows too,
// because the unique index covers them. `superseded_at IS NULL` is therefore
// absent on purpose — one of the two allowlisted exceptions to
// TestDomainRegistryReadsCarryTheSupersededPredicate, and the only read in this
// package that must see the whole table.
func projectSpellings(ctx context.Context, q bun.IDB, projectID string) (map[string]struct{}, error) {
	var names []string
	if err := q.NewRaw(`
		SELECT type_name
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
	`, projectID).Scan(ctx, &names); err != nil {
		return nil, fmt.Errorf("read the project's type spellings: %w", err)
	}
	taken := make(map[string]struct{}, len(names))
	for _, name := range names {
		taken[strings.ToLower(name)] = struct{}{}
	}
	return taken, nil
}

// RetireType retires a live type in place, keeping its definition history.
//
// The row is stamped `superseded_at`, renamed to the free archived spelling,
// disabled, and pointed at itself: a type retired without a replacement is
// superseded by nothing but its own live self, and NULL would be indistinguishable
// from the state `superseded_by ON DELETE SET NULL` leaves behind when the row a
// retirement pointed at is later deleted.
//
// Only a live row is retirable, by its live spelling. A retired row is addressed
// by its archived spelling, and a second retire of the name finds no live row:
// the same 404 the delete path returns for a retired row. That is not a
// limitation but the shape of the thing — a name can be retired more than once
// over its life (re-create the type, retire it again), so "already retired" has
// no single answer and no action behind it; the state a caller wants is the
// project's live type list, which already excludes retired rows.
//
// A type that still has live children is refused with the delete path's 409 and
// the same child list, in the same transaction and under the same per-project
// advisory lock the create/update/delete paths take.
func (r *Repository) RetireType(ctx context.Context, projectID, typeName string) (*ProjectObjectSchemaRegistry, error) {
	var retired ProjectObjectSchemaRegistry

	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := r.requireProject(ctx, tx, projectID); err != nil {
			return err
		}
		if err := takeTreeLock(ctx, tx, projectID); err != nil {
			return err
		}

		rows, err := loadLiveTreeRows(ctx, tx, projectID)
		if err != nil {
			return err
		}
		live := make(map[string]string, len(rows))
		var target *treeRow
		for i := range rows {
			live[rows[i].Folded] = rows[i].TypeName
			if rows[i].TypeName == typeName {
				target = &rows[i]
			}
		}
		if target == nil {
			return fmt.Errorf("type not found: %s", typeName)
		}

		children := liveChildrenOf(*target, rows, live, r.catalogue.Spelling)
		if len(children) > 0 {
			return childRefusal("retire", target.TypeName, children)
		}

		taken, err := projectSpellings(ctx, tx, projectID)
		if err != nil {
			return err
		}
		spelling, err := nextArchivedSpelling(target.TypeName, target.ID, taken)
		if err != nil {
			return err
		}

		// One statement sets the archived spelling and `superseded_at` together:
		// the `~` reservation is a CHECK on the new row state, so a retirement
		// that renamed before stamping would be refused mid-transaction.
		//
		// Nothing here manufactures a version row: type_name, superseded_at and
		// enabled are all outside the snapshot trigger's condition (00330 step 2),
		// which is what keeps the history the retirement exists for from doubling.
		if err := tx.NewRaw(`
			UPDATE kb.project_object_schema_registry
			SET type_name = ?, superseded_by = ?, superseded_at = now(), enabled = false
			WHERE project_id = ? AND id = ? AND superseded_at IS NULL
			RETURNING *
		`, spelling, target.ID, projectID, target.ID).Scan(ctx, &retired); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("type not found: %s", typeName)
			}
			return fmt.Errorf("retire type %q: %w", typeName, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &retired, nil
}

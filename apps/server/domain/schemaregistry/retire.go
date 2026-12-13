package schemaregistry

// Retirement of a single object type (design D14, issue #1314).
//
// Deleting a leaf takes its definition history with it: every version row
// references the registry row with ON DELETE CASCADE (00149). An operator who
// has to stop offering a type while keeping that history therefore retires it
// instead: the row is renamed to an archived spelling, stamped superseded and
// disabled, and never deleted, so the versions survive and the original
// spelling is freed for a new declaration.
//
// The archived spelling is the one migration 00330 already uses for exact
// duplicates -- `<name>~superseded-<first 8 of id>`, lengthened and finally
// nonce-suffixed until it collides with nothing on lower(type_name) -- because
// the `~` marker is reserved from declared names and the unique index folds case.
// This file is the same retirement, driven by an explicit request rather than by
// a migration.
//
// Retiring a type that still has live children is refused for the same reason
// deleting one is (tree_delete.go): the children's parent edges would name a
// type no live row holds, and the next reconciliation would silently re-project
// or adopt the orphans.
//
// A pack-contributed type is retired the same way, even though the pack keeps
// declaring it in kb.graph_schemas.object_type_schemas. Every reader that takes
// the pack's JSON at face value filters the declaration against this retirement
// record (pkg/typeretirement), and a pack re-install skips a retired
// declaration, so retirement still stops the type being offered (#1327).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/typeretirement"
)

// archiveInfix is the retirement marker 00330 writes between a type's declared
// spelling and the start of its id. It is not a public name fragment: `~` is
// reserved from declared names (schemas.TypeNameArchiveMarker), so a live type
// can never be spelled this way. The writer and the readers share the definition
// through pkg/typeretirement so a format change cannot leave one behind (#1327).
const archiveInfix = typeretirement.Infix

// archivedSpellingNonceLimit mirrors 00330's bound on nonce-suffixed candidates.
// Reaching it means the project's name space is exhausted for this type, which
// is a hard failure rather than an unretirable type served as if it were gone.
const archivedSpellingNonceLimit = 1000

// RetiredType is the archived form a retirement leaves behind. The original
// spelling is no longer a live type; ArchivedTypeName is the spelling the row
// now holds and under which its preserved history is stored.
type RetiredType struct {
	TypeName         string    `json:"typeName"`
	ArchivedTypeName string    `json:"archivedTypeName"`
	SupersededAt     time.Time `json:"supersededAt"`
}

// RetireType retires one live type in place, preserving its definition history.
//
// It refuses a type that still has live children (the same state conflict the
// delete path raises), and it reports an already-retired type as a conflict
// naming the archived spelling the row now holds, so a retried request can tell
// "already done" from "unknown type" without a second write.
//
// The child check, the archived-spelling probe, and the write run in one
// transaction under the per-project advisory lock the create/update/delete paths
// take, so a child cannot be created between the probe and the write and two
// concurrent retirements cannot both claim the same archived spelling.
func (r *Repository) RetireType(ctx context.Context, projectID, typeName string) (*RetiredType, error) {
	var retired *RetiredType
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

		// Every spelling the project holds, retired rows included. The
		// uniqueness index now folds lower(type_name) over live rows only
		// (00352), so a candidate matching a retired spelling is not a database
		// collision. It is still avoided: alreadyRetiredSpelling recognises an
		// archive by its prefix, and two retired rows sharing one folded
		// spelling would make that lookup ambiguous.
		spellings, err := loadRegistrySpellings(ctx, tx, projectID)
		if err != nil {
			return err
		}

		if target == nil {
			if archived, ok := alreadyRetiredSpelling(spellings, typeName); ok {
				return apperror.NewConflict(fmt.Sprintf(
					"type %q is already retired (archived as %q)", typeName, archived,
				))
			}
			return fmt.Errorf("type not found: %s", typeName)
		}

		// Take the row lock before deciding anything, so a create under this
		// spelling serialises against the retirement instead of committing in
		// the window between this read and the archive. The graph_objects
		// insert trigger (migration 00358) takes FOR SHARE on this same row;
		// the type-tree lock above serialises registry writers, and this row
		// lock serialises object creators, which do not take that lock.
		if err := lockRegistryRowForUpdate(ctx, tx, projectID, target.ID); err != nil {
			if errors.Is(err, errTypeRowAlreadyRetired) {
				return apperror.NewConflict(fmt.Sprintf(
					"type %q was retired by another request while the retirement ran; retry to see its current state",
					typeName,
				))
			}
			return err
		}

		children := liveChildrenOf(*target, rows, live, r.catalogue.Spelling)
		if len(children) > 0 {
			return retireRefusal(target.TypeName, children)
		}

		// superseded_by names the row itself: a plain retirement has no
		// replacement, and the column is the one place a reader looks to answer
		// "what replaced this type?". A merge overwrites it with the target row.
		archived, retiredAt, err := archiveTypeRow(ctx, tx, projectID, *target, target.ID, spellings)
		if err != nil {
			return err
		}

		retired = &RetiredType{
			TypeName:         target.TypeName,
			ArchivedTypeName: archived,
			SupersededAt:     retiredAt,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return retired, nil
}

// errTypeRowAlreadyRetired reports that the row archiveTypeRow was told to
// archive is no longer live: it was retired inside the same window, which the
// per-project type-tree lock should have made impossible. Callers turn it into
// the race it is instead of reporting a missing type.
var errTypeRowAlreadyRetired = errors.New("type row is no longer live")

// lockRegistryRowForUpdate takes the registry row a retirement is about to
// archive, before it decides anything, so an object creation racing the
// retirement serialises against it.
//
// A new object takes FOR SHARE on the same row in the
// kb.guard_graph_object_type_not_retired trigger (migration 00358). Both take
// the registry row before any object row, so a create that starts first commits
// before this lock is granted and the retirement then works on an object that
// already existed (the case every retirement has: it never retypes objects),
// while a create that starts after this lock is granted waits for the archive
// and is refused when its locking read follows the row to the archived spelling.
// Without the lock a create could commit after the retirement read the row but
// before it archived it, and be stranded under the spelling the retirement just
// took out of the registry (issue #2086).
//
// The caller must hold the per-project type-tree lock: that serialises registry
// writers, and this row lock is what serialises object creators, which do not
// take the tree lock. Returns errTypeRowAlreadyRetired when the row is no
// longer live.
func lockRegistryRowForUpdate(ctx context.Context, q bun.IDB, projectID, id string) error {
	var lockedID string
	err := q.NewRaw(`
		SELECT id::text
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND id = ?::uuid AND superseded_at IS NULL
		FOR UPDATE
	`, projectID, id).Scan(ctx, &lockedID)
	if errors.Is(err, sql.ErrNoRows) {
		return errTypeRowAlreadyRetired
	}
	if err != nil {
		return fmt.Errorf("lock the type row: %w", err)
	}
	return nil
}

// archiveTypeRow takes a live row out of the registry: it renames it to the
// archived spelling a retirement stores, stamps superseded_at and superseded_by,
// and disables it. It is the one write both the retirement entry point and a
// merge use, so the two cannot diverge on the spelling or on the guard.
//
// The caller reads the row inside its own transaction and holds the per-project
// type-tree lock, so the `superseded_at IS NULL` guard can only miss if the lock
// is not doing its job; that miss is reported rather than ignored.
func archiveTypeRow(
	ctx context.Context,
	q bun.IDB,
	projectID string,
	target treeRow,
	supersededBy string,
	spellings []registrySpelling,
) (string, time.Time, error) {
	taken := make(map[string]struct{}, len(spellings))
	for _, spelling := range spellings {
		taken[strings.ToLower(spelling.TypeName)] = struct{}{}
	}
	archived, err := archivedTypeName(target.TypeName, target.ID, func(candidate string) bool {
		_, exists := taken[strings.ToLower(candidate)]
		return exists
	})
	if err != nil {
		return "", time.Time{}, err
	}

	retiredAt := time.Now().UTC()
	result, err := q.NewUpdate().
		Model((*ProjectObjectSchemaRegistry)(nil)).
		Set("type_name = ?", archived).
		Set("superseded_by = ?", supersededBy).
		Set("superseded_at = ?", retiredAt).
		Set("enabled = false").
		Set("updated_at = ?", retiredAt).
		Where("project_id = ?", projectID).
		Where("id = ?", target.ID).
		Where("superseded_at IS NULL").
		Exec(ctx)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to retire %s: %w", target.TypeName, err)
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return "", time.Time{}, fmt.Errorf("%w: %s", errTypeRowAlreadyRetired, target.TypeName)
	}
	return archived, retiredAt, nil
}

// registrySpelling is one row's spelling and whether it has been retired, and
// what it was retired in favour of. It exists so the retirement can answer all
// of those questions with one read.
type registrySpelling struct {
	TypeName     string     `bun:"type_name"`
	SupersededAt *time.Time `bun:"superseded_at"`
	// SupersededBy is the id of the live row that replaced this one. A plain
	// retirement names the row itself (there is no replacement); a merge names
	// the target row.
	SupersededBy *string `bun:"superseded_by"`
}

// loadRegistrySpellings reads every type spelling a project holds, live and
// retired. It is deliberately broader than the live-row reads: the archived
// spelling has to avoid collisions with retired spellings too, and an already
// retired type is not visible through any live read.
//
// The broad read is the one documented exception to
// TestDomainRegistryReadsCarryTheSupersededPredicate (see the allowlist in
// repository_query_lint_test.go).
func loadRegistrySpellings(ctx context.Context, q bun.IDB, projectID string) ([]registrySpelling, error) {
	var rows []registrySpelling
	if err := q.NewRaw(`
		SELECT type_name, superseded_at, superseded_by::text AS superseded_by
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
		ORDER BY created_at, id
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read the project's type spellings: %w", err)
	}
	return rows, nil
}

// alreadyRetiredSpelling reports the archived spelling a retirement of typeName
// left behind, if any. A row retired before this endpoint existed (by 00330, or
// by hand) is recognised the same way: its archived spelling derives from the
// declared name and the marker.
//
// The archived spelling the caller passes is recognised as well, so a retry that
// reads the archived name back does not report an unknown type.
func alreadyRetiredSpelling(spellings []registrySpelling, typeName string) (string, bool) {
	row, ok := retiredSpellingRow(spellings, typeName)
	return row.TypeName, ok
}

// retiredSpellingRow is alreadyRetiredSpelling with the whole row, so a caller
// that has to say *what* a retired type became can read superseded_by from the
// same answer.
func retiredSpellingRow(spellings []registrySpelling, typeName string) (registrySpelling, bool) {
	folded := strings.ToLower(typeName)
	for _, row := range spellings {
		if row.SupersededAt == nil {
			continue
		}
		archived := strings.ToLower(row.TypeName)
		if archived == folded || strings.HasPrefix(archived, folded+archiveInfix) {
			return row, true
		}
	}
	return registrySpelling{}, false
}

// archivedTypeName returns the free archived spelling a retirement stores:
// `<name>~superseded-<first 8 hex of id>`, lengthened by four hex characters at
// a time -- then nonce-suffixed -- until taken reports it free. It is the probe
// 00330 uses, so a retirement and the migration cannot disagree about the shape
// of an archived spelling.
//
// taken folds case, like the unique index it must satisfy: two spellings that
// differ only in case are one name to the registry.
func archivedTypeName(typeName, id string, taken func(string) bool) (string, error) {
	hexID := strings.ReplaceAll(id, "-", "")
	if hexID == "" {
		return "", fmt.Errorf("cannot archive type %q: its row has no id", typeName)
	}

	suffixLen := 8
	nonce := 0
	for {
		if suffixLen > len(hexID) {
			suffixLen = len(hexID)
		}
		candidate := typeName + archiveInfix + hexID[:suffixLen]
		if nonce > 0 {
			candidate = fmt.Sprintf("%s-%d", candidate, nonce)
		}
		if !taken(candidate) {
			return candidate, nil
		}
		if suffixLen < len(hexID) {
			suffixLen += 4
			continue
		}
		nonce++
		if nonce > archivedSpellingNonceLimit {
			return "", fmt.Errorf(
				"cannot find a free archived spelling for type %q in this project; rename it by hand, then retry",
				typeName,
			)
		}
	}
}

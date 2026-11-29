// Package typeretirement reads the object-type spellings a project has retired
// and the declared names those retirements still hide.
//
// Retiring a type (POST /api/schema-registry/projects/:projectId/types/:typeName/retire)
// keeps its definition history by renaming its registry row to the archived
// spelling `<name>~superseded-<id>` and stamping superseded_at, instead of
// deleting it. Every read backed by kb.project_object_schema_registry filters
// `superseded_at IS NULL` and therefore drops the row. But a schema pack still
// declares the type in kb.graph_schemas.object_type_schemas, and any reader that
// takes the pack's JSON at face value would keep offering it (#1327).
//
// This package is the one place that answers "which declared names does this
// project's retirement record still hide". Readers that compile or validate a
// pack's declarations filter them through HiddenNames, so the retirement wins
// over the declaration while the pack's JSON is left untouched.
package typeretirement

import (
	"context"
	"fmt"
	"strings"

	"github.com/uptrace/bun"
)

// Marker is the character retirement writes between a declared type spelling
// and the archived suffix. It is reserved from declared names
// (schemas.ValidateTypeName), so a live type can never be spelled like an
// archived one.
const Marker = "~"

// Infix is the segment retirement writes between the declared spelling and the
// first characters of the row's id: `<name>~superseded-<id8>`. Migration 00330
// uses the same shape when it retires an exact duplicate, and the retire
// endpoint reuses it so an archive written by either path is recognised here.
const Infix = Marker + "superseded-"

// DeclaredName returns the declared type spelling an archived spelling stands
// for. It reports false for a spelling that does not carry the archive infix
// (a live name, or a malformed name written by hand).
//
// The infix is unambiguous because Marker is reserved from declared names, so a
// declared spelling can never contain it and the first occurrence is the
// boundary.
func DeclaredName(archivedSpelling string) (string, bool) {
	declared, _, found := strings.Cut(archivedSpelling, Infix)
	if !found || declared == "" {
		return "", false
	}
	// A padded spelling is not a declared name the write path accepts, so it is
	// not something a reader should be asked to hide.
	if strings.TrimSpace(declared) != declared {
		return "", false
	}
	return declared, true
}

// hiddenNamesFromSpellings folds retired spellings into the declared names they
// hide, keyed by the folded (lower-case) declared name and valued by the archived
// spelling the row now holds.
//
// A name the project has declared live again is not returned. Retirement frees
// the original spelling for a new declaration, so a live row is the current
// declaration and a pack's older declaration must not keep hiding it.
// liveSpellings is therefore subtracted case-insensitively, matching the
// registry's unique index.
func hiddenNamesFromSpellings(retiredSpellings, liveSpellings []string) map[string]string {
	hidden := make(map[string]string, len(retiredSpellings))
	for _, archived := range retiredSpellings {
		declared, ok := DeclaredName(archived)
		if !ok {
			continue
		}
		hidden[strings.ToLower(declared)] = archived
	}
	if len(hidden) == 0 {
		return hidden
	}
	for _, live := range liveSpellings {
		delete(hidden, strings.ToLower(live))
	}
	return hidden
}

// HiddenNames returns the declared type names a project's retirement record
// still hides, keyed by folded (lower-case) spelling and valued by the archived
// spelling. Pass the result to a pack-JSON reader to filter the declarations the
// project has retired.
//
// A declared name the project now holds live is absent: retirement frees the
// spelling for a new declaration, and the live row is the current one.
//
// The retired read runs first and the live read only when there is something to
// subtract, so a project that has never retired a type pays one small indexed
// query rather than two.
func HiddenNames(ctx context.Context, db bun.IDB, projectID string) (map[string]string, error) {
	retired, err := retiredTypeSpellings(ctx, db, projectID)
	if err != nil {
		return nil, err
	}
	if len(retired) == 0 {
		return map[string]string{}, nil
	}
	live, err := liveTypeSpellings(ctx, db, projectID)
	if err != nil {
		return nil, err
	}
	return hiddenNamesFromSpellings(retired, live), nil
}

// retiredTypeSpellings reads every archived spelling the project holds. The
// `superseded_at IS NOT NULL` predicate is deliberate: this is the retirement
// record, not a live-type read.
func retiredTypeSpellings(ctx context.Context, db bun.IDB, projectID string) ([]string, error) {
	var rows []struct {
		TypeName string `bun:"type_name"`
	}
	if err := db.NewRaw(`
		SELECT type_name
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NOT NULL
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read retired type spellings: %w", err)
	}
	return typeNames(rows), nil
}

// liveTypeSpellings reads the project's live spellings, which are subtracted
// from the retired set so a re-declared name is not hidden.
func liveTypeSpellings(ctx context.Context, db bun.IDB, projectID string) ([]string, error) {
	var rows []struct {
		TypeName string `bun:"type_name"`
	}
	if err := db.NewRaw(`
		SELECT type_name
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read live type spellings: %w", err)
	}
	return typeNames(rows), nil
}

func typeNames(rows []struct {
	TypeName string `bun:"type_name"`
}) []string {
	names := make([]string, len(rows))
	for i := range rows {
		names[i] = rows[i].TypeName
	}
	return names
}

package schemaregistry

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// registryReadAllowlist names files whose raw registry reads may legitimately
// include retired rows, with the reason. Keep it short: the live-row predicate
// is the default, and every entry is a deliberate, reviewed exception.
var registryReadAllowlist = map[string]string{
	"domain/schemaregistry/collision.go": "the case-collision repair runs against the PRE-hierarchy schema, which has no superseded_at column to filter on (see the comment on plan)",
	"domain/schemaregistry/retire.go":    "the archived-spelling probe must include retired rows: the unique index folds lower(type_name) over the whole table, so a candidate that matches a retired spelling is a real collision, and the same read answers \"already retired\"",
	"domain/blueprints/repository.go":    "the orphaned-pack check is referential integrity, not a live-type read: a pack still referenced only by a retired row must not be treated as orphaned, or deleting it would cascade the preserved definitions away",
}

// sqlStatementEnd returns where the SQL statement that starts at offset stops.
// offset must be inside a raw string literal. The window runs to the literal's
// closing backtick, extended across `+ identifier +` concatenations — the shape
// a query takes when a clause is spliced in (`... FROM t ` + namespaceClause +
// ` WHERE ...`) — so a query is checked as one statement and never inherits the
// predicate of the query below it in the same file.
//
// Bounding by statement rather than by a fixed character window is what keeps
// the detector from passing a broken query on borrowed text.
func sqlStatementEnd(text string, offset int) int {
	pos := offset
	for {
		closing := strings.IndexByte(text[pos:], '`')
		if closing < 0 {
			return len(text)
		}
		closing += pos

		// Only `+ identifier +` followed by another literal continues the
		// statement past the closing backtick.
		i := skipSpace(text, closing+1)
		if i >= len(text) || text[i] != '+' {
			return closing
		}
		i = skipSpace(text, i+1)
		identStart := i
		for i < len(text) && isSQLIdentByte(text[i]) {
			i++
		}
		if i == identStart {
			return closing
		}
		i = skipSpace(text, i)
		if i >= len(text) || text[i] != '+' {
			return closing
		}
		i = skipSpace(text, i+1)
		if i >= len(text) || text[i] != '`' {
			return closing
		}
		pos = i + 1 // inside the next literal
	}
}

func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	return i
}

func isSQLIdentByte(c byte) bool {
	return c == '_' || c == '.' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// readsLiveOrDeliberatelyRetiredRows reports whether a statement names the
// live-row predicate or its deliberate complement. `superseded_at IS NOT NULL`
// is not a missing filter: it selects retired rows on purpose, which is exactly
// what the version-history read of a retired type's archived spelling does
// (#1319). Anything else is a live-row read that forgot the predicate.
func readsLiveOrDeliberatelyRetiredRows(statement string) bool {
	return strings.Contains(statement, "superseded_at IS NULL") ||
		strings.Contains(statement, "superseded_at IS NOT NULL")
}

// TestRegistryReadPredicateAcceptsTheDeliberateRetiredRead pins the distinction
// the walk below relies on: a statement that names the complement is a retired
// read, not a live read with the filter dropped.
func TestRegistryReadPredicateAcceptsTheDeliberateRetiredRead(t *testing.T) {
	for _, statement := range []string{
		"SELECT ... FROM kb.project_object_schema_registry WHERE superseded_at IS NULL",
		"SELECT ... FROM kb.project_object_schema_registry WHERE superseded_at IS NOT NULL",
	} {
		if !readsLiveOrDeliberatelyRetiredRows(statement) {
			t.Errorf("statement should pass the predicate check:\n%s", statement)
		}
	}
	if readsLiveOrDeliberatelyRetiredRows("SELECT ... FROM kb.project_object_schema_registry WHERE project_id = ?") {
		t.Error("a statement with no liveness predicate must fail the check")
	}
}

// TestDomainRegistryReadsCarryTheSupersededPredicate is task 2.11's lint half:
// a raw query in the server's domain code that reads kb.project_object_schema_registry
// must exclude retired rows, so a new list/count/resolve cannot silently offer a
// `~superseded` spelling as a live type.
//
// The scan covers every domain package, not one file: review of the first
// version found enumerations the file-scoped version could not see
// (discoveryjobs' registered-type names and the MCP schema tools), which is
// exactly the miss a single-file lint invites. It reads source rather than a
// database because its subject is the set of queries, including ones no test data
// happens to exercise.
//
// Only reads are checked: an INSERT/UPDATE/DELETE has nothing to exclude, and
// the versions table is historical by design (a version row keeps the spelling
// in force when it was written, so `_versions` is deliberately not matched). The
// scan fails explicitly when it stops finding queries at all, so a refactor
// cannot quietly disable it, and a stale allowlist entry fails too.
func TestDomainRegistryReadsCarryTheSupersededPredicate(t *testing.T) {
	// `go test` runs with the package directory as the working directory.
	serverRoot := filepath.Join("..", "..")

	read := regexp.MustCompile(`(?i)\b(?:from|join)\s+kb\.project_object_schema_registry(?:_versions)?([^_]|$)`)
	writeHead := regexp.MustCompile(`(?i)\b(?:delete|insert\s+into|update)\s*$`)
	selectHead := regexp.MustCompile(`(?i)\bselect\b`)

	// Raw string literal bounds: a match outside one is prose (a doc comment
	// naming the table), not a query.
	literalAt := func(text string, offset int) bool {
		return strings.Count(text[:offset], "`")%2 == 1
	}

	checked := 0
	err := filepath.WalkDir(filepath.Join(serverRoot, "domain"), func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, relErr := filepath.Rel(serverRoot, path)
		if relErr != nil {
			return relErr
		}
		if reason, allowed := registryReadAllowlist[rel]; allowed {
			if reason == "" {
				t.Errorf("allowlist entry %q has no reason", rel)
			}
			return nil
		}
		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		text := string(src)

		for _, loc := range read.FindAllStringIndex(text, -1) {
			if !literalAt(text, loc[0]) {
				continue
			}
			// Skip a match that belongs to a write statement: `DELETE FROM
			// table WHERE ...` and `INSERT INTO table (...)` have nothing to
			// exclude. A statement whose head contains SELECT is a read nested
			// in a write (a NOT EXISTS guard), so it stays subject to the rule.
			head := text[max(0, loc[0]-400):loc[0]]
			if writeHead.MatchString(head) && !selectHead.MatchString(head) {
				continue
			}
			// `_versions` is the historical table; only the live table is
			// subject to the predicate.
			if strings.Contains(text[loc[0]:loc[1]], "_versions") {
				continue
			}
			checked++
			window := text[loc[0]:sqlStatementEnd(text, loc[0])]
			if readsLiveOrDeliberatelyRetiredRows(window) {
				continue
			}
			line := 1 + strings.Count(text[:loc[0]], "\n")
			t.Errorf("%s:%d reads kb.project_object_schema_registry without a liveness predicate (superseded_at IS NULL, or the deliberate IS NOT NULL retired read) in the same statement:\n%s", rel, line, strings.TrimSpace(window))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk domain packages: %v", err)
	}
	if checked == 0 {
		t.Fatal("detector found no raw registry read in the domain tree; update the lint to match the current query shape")
	}

	for rel, reason := range registryReadAllowlist {
		if _, statErr := os.Stat(filepath.Join(serverRoot, rel)); statErr != nil {
			t.Errorf("allowlist names %q (%s) but the file does not exist; remove the entry", rel, reason)
		}
	}
}

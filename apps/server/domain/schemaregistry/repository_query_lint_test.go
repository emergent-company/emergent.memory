package schemaregistry

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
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

const registryTableName = "kb.project_object_schema_registry"

var (
	// rawRegistryRead matches the table in a raw SQL FROM/JOIN. The trailing
	// capture keeps `_versions` out of the live-table match: the suffix is
	// checked separately so the historical table stays recognisable.
	rawRegistryRead = regexp.MustCompile(`(?i)\b(?:from|join)\s+kb\.project_object_schema_registry(?:_versions)?([^_]|$)`)
	// builderReadHead matches the start of a bun select chain. Builder reads
	// carry no SQL text to scan, which is how the query that motivated this
	// lint (a `.Table(...)` chain in discoveryjobs) slipped past a lint that
	// only looked inside backticks.
	builderReadHead = regexp.MustCompile(`\.NewSelect\(\)`)
	// builderTableRef matches the registry named as a builder's table. Only a
	// string literal matches: `.Table(name)` for a constant or variable holding
	// the name is invisible (pinned in repository_query_lint_shapes_test.go).
	builderTableRef = regexp.MustCompile(`\bTable\(\s*"` + regexp.QuoteMeta(registryTableName) + `"\s*\)`)
	// builderModelRef matches a bun model of the registry entity, the shape the
	// schemaregistry repository's existence/fetch reads use.
	builderModelRef = regexp.MustCompile(`\bModel\(\s*(?:\(\*ProjectObjectSchemaRegistry\)\(nil\)|&ProjectObjectSchemaRegistry\{)`)
	// builderModelVar matches `.Model(&x)` for a local declared as the registry
	// entity; registryVarDecl finds those declarations. Neither follows
	// `.Model(p)` for a p declared *ProjectObjectSchemaRegistry, which stays
	// invisible (pinned in repository_query_lint_shapes_test.go).
	builderModelVar = regexp.MustCompile(`\bModel\(&([A-Za-z_]\w*)\)`)
	registryVarDecl = regexp.MustCompile(`(?m)\bvar\s+([A-Za-z_]\w*)\s+ProjectObjectSchemaRegistry\b`)
)

// registryReadFinding is one unfiltered registry read: the line it starts on,
// the statement (or builder chain) it was found in, and whether it came from a
// builder rather than raw SQL.
type registryReadFinding struct {
	line      int
	statement string
	builder   bool
}

// TestDomainRegistryReadsCarryTheSupersededPredicate is task 2.11's lint half:
// a registry read in the server's domain code must exclude retired rows, so a
// new list/count/resolve cannot silently offer a `~superseded` spelling as a
// live type.
//
// The scan covers every domain package, not one file: review of the first
// version found enumerations the file-scoped version could not see
// (discoveryjobs' registered-type names and the MCP schema tools), which is
// exactly the miss a single-file lint invites. It reads source rather than a
// database because its subject is the set of queries, including ones no test
// data happens to exercise.
//
// Only reads are checked: an INSERT/UPDATE/DELETE has nothing to exclude, and
// the versions table is historical by design (a version row keeps the spelling
// in force when it was written, so `_versions` is deliberately not matched). The
// scan fails explicitly when it stops finding reads at all, so a refactor
// cannot quietly disable it, and a stale allowlist entry fails too.
func TestDomainRegistryReadsCarryTheSupersededPredicate(t *testing.T) {
	// `go test` runs with the package directory as the working directory.
	serverRoot := filepath.Join("..", "..")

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
		findings, n := findUnfilteredRegistryReads(string(src))
		checked += n
		for _, f := range findings {
			shape := "reads"
			if f.builder {
				shape = "builds a read of"
			}
			t.Errorf("%s:%d %s %s without superseded_at IS NULL in the same statement:\n%s", rel, f.line, shape, registryTableName, f.statement)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk domain packages: %v", err)
	}
	if checked == 0 {
		t.Fatal("detector found no registry read in the domain tree; update the lint to match the current query shape")
	}

	for rel, reason := range registryReadAllowlist {
		if _, statErr := os.Stat(filepath.Join(serverRoot, rel)); statErr != nil {
			t.Errorf("allowlist names %q (%s) but the file does not exist; remove the entry", rel, reason)
		}
	}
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
// the detector relies on: a statement that names the complement is a retired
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

// findUnfilteredRegistryReads returns the registry reads in src that do not
// carry `superseded_at IS NULL` in their own statement, together with the count
// of reads inspected (so the caller can fail when the detector goes blind).
func findUnfilteredRegistryReads(src string) ([]registryReadFinding, int) {
	// Comments are blanked, not removed: offsets and line numbers stay the
	// same, so prose that names the table cannot be mistaken for a query and a
	// comment that mentions the predicate cannot satisfy it.
	text := stripGoComments(src)

	registryVars := make(map[string]bool)
	for _, m := range registryVarDecl.FindAllStringSubmatch(text, -1) {
		registryVars[m[1]] = true
	}

	var findings []registryReadFinding
	checked := 0

	// Raw SQL reads. A match outside a raw string literal is prose, not a
	// query; a match on `_versions` is the historical table, which keeps the
	// spelling in force when each version was written.
	for _, loc := range rawRegistryRead.FindAllStringIndex(text, -1) {
		if !literalAt(text, loc[0]) {
			continue
		}
		if strings.Contains(text[loc[0]:loc[1]], "_versions") {
			continue
		}
		// Classify the whole statement, not the text just before the match: a
		// CTE delete and a literal holding a SELECT followed by a DELETE are
		// writes, and have nothing to exclude. Splitting by statement keeps
		// the SELECT in a literal from making the following DELETE look like a
		// read.
		stmtStart := sqlStatementStart(text, loc[0])
		stmt := text[stmtStart:sqlStatementEnd(text, stmtStart)]
		if isWriteStatement(stmt) {
			continue
		}
		checked++
		window := text[loc[0]:sqlStatementEnd(text, loc[0])]
		if readsLiveOrDeliberatelyRetiredRows(window) {
			continue
		}
		findings = append(findings, registryReadFinding{
			line:      1 + strings.Count(text[:loc[0]], "\n"),
			statement: strings.TrimSpace(window),
		})
	}

	// Builder reads. A bun chain has no SQL text to match, so the read is
	// identified by the table/model it names; only `NewSelect` chains are
	// reads (an update/delete/insert builder is a write).
	for _, loc := range builderReadHead.FindAllStringIndex(text, -1) {
		chain := builderChain(text, loc[0])
		if !builderChainReadsRegistry(chain, registryVars) {
			continue
		}
		checked++
		if readsLiveOrDeliberatelyRetiredRows(chain) {
			continue
		}
		findings = append(findings, registryReadFinding{
			line:      1 + strings.Count(text[:loc[0]], "\n"),
			statement: strings.TrimSpace(chain),
			builder:   true,
		})
	}

	sort.Slice(findings, func(i, j int) bool { return findings[i].line < findings[j].line })
	return findings, checked
}

// literalAt reports whether offset sits inside a raw string literal. A match
// outside one is prose (a comment naming the table), not a query.
func literalAt(text string, offset int) bool {
	return strings.Count(text[:offset], "`")%2 == 1
}

// stripGoComments blanks // and /* */ comments, preserving every other byte so
// offsets and line numbers are unchanged. String and raw string literals are
// skipped, so a `//` inside a URL or SQL text is not a comment.
func stripGoComments(src string) string {
	out := []byte(src)
	for i := 0; i < len(out); i++ {
		switch out[i] {
		case '"', '\'':
			quote := out[i]
			i++
			for i < len(out) && out[i] != quote {
				if out[i] == '\\' {
					i++
				}
				i++
			}
		case '`':
			i++
			for i < len(out) && out[i] != '`' {
				i++
			}
		case '/':
			if i+1 >= len(out) {
				continue
			}
			switch out[i+1] {
			case '/':
				for i < len(out) && out[i] != '\n' {
					out[i] = ' '
					i++
				}
			case '*':
				out[i], out[i+1] = ' ', ' '
				i += 2
				// Blank the body of the /* … */ comment, stopping at its
				// closing */ (or the end of the text). Written as a break
				// rather than a negated three-part conjunction, which
				// staticcheck's QF1001 reports.
				for i < len(out) {
					if out[i] == '*' && i+1 < len(out) && out[i+1] == '/' {
						break
					}
					if out[i] != '\n' {
						out[i] = ' '
					}
					i++
				}
				if i < len(out) {
					out[i] = ' '
				}
				if i+1 < len(out) {
					out[i+1] = ' '
				}
				i++
			}
		}
	}
	return string(out)
}

// sqlStatementStart returns where the SQL statement containing offset starts:
// the previous semicolon at paren depth 0 inside the raw literal, or the
// literal's opening. offset must be inside a raw string literal.
func sqlStatementStart(text string, offset int) int {
	litStart := strings.LastIndexByte(text[:offset], '`') + 1
	depth := 0
	inQuote := false
	start := litStart
	for i := litStart; i < offset; i++ {
		c := text[i]
		if inQuote {
			if c == '\'' {
				inQuote = false
			}
			continue
		}
		switch c {
		case '\'':
			inQuote = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ';':
			if depth == 0 {
				start = i + 1
			}
		}
	}
	return start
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

// isWriteStatement reports whether the statement is a write: its first
// top-level verb is INSERT, UPDATE or DELETE, after skipping any leading WITH
// CTE definitions. A CTE delete is therefore a write, while a CTE that ends in
// SELECT is still a read. Keyword scanning ignores parenthesised subqueries and
// single-quoted SQL strings, so text inside them cannot decide the verb.
func isWriteStatement(stmt string) bool {
	depth := 0
	inQuote := false
	for i := 0; i < len(stmt); i++ {
		c := stmt[i]
		if inQuote {
			if c == '\'' {
				inQuote = false
			}
			continue
		}
		switch c {
		case '\'':
			inQuote = true
			continue
		case '(':
			depth++
			continue
		case ')':
			if depth > 0 {
				depth--
			}
			continue
		case '-':
			// SQL line comment: `-- ...` runs to the end of the line.
			if i+1 < len(stmt) && stmt[i+1] == '-' {
				for i < len(stmt) && stmt[i] != '\n' {
					i++
				}
			}
			continue
		}
		if depth != 0 || !isSQLWordStart(stmt, i) {
			continue
		}
		word := readSQLWord(stmt, i)
		switch strings.ToUpper(word) {
		case "INSERT", "UPDATE", "DELETE":
			return true
		case "SELECT":
			return false
		}
		i += len(word) - 1
	}
	return false
}

// builderChain returns the text of the bun builder chain that starts at start
// (a `.NewSelect()` match). It follows the chain across newlines and method
// calls, ending at the closing paren of the last call that is not followed by
// another `.method`. Quoted and raw strings inside arguments are skipped, and
// line comments have already been blanked by the caller.
func builderChain(text string, start int) string {
	depth := 0
	for i := start; i < len(text); i++ {
		switch text[i] {
		case '`':
			closing := strings.IndexByte(text[i+1:], '`')
			if closing < 0 {
				return text[start:]
			}
			i += closing + 1
		case '"', '\'':
			quote := text[i]
			i++
			for i < len(text) && text[i] != quote {
				if text[i] == '\\' {
					i++
				}
				i++
			}
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
			if depth == 0 {
				next := skipSpace(text, i+1)
				if next < len(text) && text[next] == '.' {
					i = next
					continue
				}
				return text[start : i+1]
			}
		}
	}
	return text[start:]
}

// builderChainReadsRegistry reports whether a select chain names the registry
// table or the registry entity model.
func builderChainReadsRegistry(chain string, registryVars map[string]bool) bool {
	if builderTableRef.MatchString(chain) || builderModelRef.MatchString(chain) {
		return true
	}
	for _, m := range builderModelVar.FindAllStringSubmatch(chain, -1) {
		if registryVars[m[1]] {
			return true
		}
	}
	return false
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

func isSQLWordStart(s string, i int) bool {
	if i >= len(s) || !isSQLIdentStartByte(s[i]) {
		return false
	}
	return i == 0 || !isSQLIdentByte(s[i-1])
}

func isSQLIdentStartByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func readSQLWord(s string, i int) string {
	j := i
	for j < len(s) && isSQLIdentByte(s[j]) {
		j++
	}
	return s[i:j]
}

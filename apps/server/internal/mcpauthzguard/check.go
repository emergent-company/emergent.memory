package mcpauthzguard

import (
	"fmt"
	"sort"
	"strings"
)

// skillRepoRule classifies one method reachable on the raw skills.Repository
// handle. The guard is fail-closed: any method on the handle that is not
// present in this map is unclassified and fails the guard, forcing the author
// to either add an Authorize* pairing or record an explicit, justified rule.
type skillRepoRule struct {
	// requiresAuthorizer lists the shared Authorize* methods, any one of which
	// must also be called in the same function.
	// Empty means the method is safe on its own (read-only, project-scoped, or
	// the authorizer itself).
	requiresAuthorizer []string
	// mutates marks a method that writes through the raw handle. For a mutating
	// method the matching Authorize* call must appear *before* it in source
	// order, not merely somewhere in the function: #1916 shipped CreateWithFiles
	// followed by AuthorizeSkillWrite, so an unauthorized caller was told the
	// create failed while the row survived. Presence-only pairing cannot tell
	// those two arrangements apart, which is why the read rules keep it and the
	// write rules do not.
	mutates bool
	// why records the classification rationale, printed in failures.
	why string
}

// skillRepoRules is the classification table for skills.Repository. It mirrors
// the shared-authorizer seam from #1054: the REST handlers and the MCP tools must
// both go through the same
// AuthorizeSkillAccess / AuthorizeSkillWrite helpers, so neither entrypoint can
// bypass the other's gate.
//
// Note: AuthorizeSkillWrite subsumes AuthorizeSkillAccess (it delegates to it),
// so a FindByID gated by AuthorizeSkillWrite is still a read-gated access.
//
// A method carrying mutates: true must be preceded by one of its
// requiresAuthorizer methods in the same function (#1928). A read method only
// needs the authorizer present.
var skillRepoRules = map[string]skillRepoRule{
	"AuthorizeSkillAccess": {why: "shared read authorizer (the anchor itself)"},
	"AuthorizeSkillWrite":  {why: "shared write authorizer (the anchor itself)"},
	"MaxContentSize":       {why: "pure config read, no data access"},
	"AgentDefinitionName":  {why: "read-only, project-scoped (project_id = the caller's project) agent-definition name for write provenance; a foreign-project definition resolves to no name"},
	"FindAll":              {why: "read-only, project-scoped list/name lookup"},
	"FindByID":             {requiresAuthorizer: []string{"AuthorizeSkillAccess", "AuthorizeSkillWrite"}, why: "by-UUID read can cross a project boundary; must be gated by an Authorize* helper"},
	"Create":               {requiresAuthorizer: []string{"AuthorizeSkillWrite"}, mutates: true, why: "project-scoped create (ProjectID forced to the caller's project), but still a write: it must be gated by AuthorizeSkillWrite before the row is inserted so a refused caller never leaves a row behind (#1916 shape)"},
	"CreateWithFiles":      {requiresAuthorizer: []string{"AuthorizeSkillWrite"}, mutates: true, why: "project-scoped atomic create and its bundle, but still a write: it must be gated by AuthorizeSkillWrite before the insert so a refused caller never leaves a skill behind (#1916 shape)"},
	"Update":               {requiresAuthorizer: []string{"AuthorizeSkillWrite"}, mutates: true, why: "by-UUID mutation can cross a project boundary; must be gated by AuthorizeSkillWrite before the write"},
	"UpdateWithFiles":      {requiresAuthorizer: []string{"AuthorizeSkillWrite"}, mutates: true, why: "by-UUID mutation, including the bundle replacement, can cross a project boundary; must be gated by AuthorizeSkillWrite before the write"},
	"Delete":               {requiresAuthorizer: []string{"AuthorizeSkillWrite"}, mutates: true, why: "by-UUID mutation can cross a project boundary; must be gated by AuthorizeSkillWrite before the delete"},
	"ReplaceFiles":         {requiresAuthorizer: []string{"AuthorizeSkillWrite"}, mutates: true, why: "replaces the whole bundle of a by-UUID skill, which can cross a project boundary; must be gated by AuthorizeSkillWrite before the replacement"},
	"ListFiles":            {requiresAuthorizer: []string{"AuthorizeSkillAccess", "AuthorizeSkillWrite"}, why: "lists one skill's file metadata by UUID, which can cross a project boundary; must be gated by an Authorize* helper in the same function"},
	"ListFilesWithContent": {requiresAuthorizer: []string{"AuthorizeSkillAccess", "AuthorizeSkillWrite"}, why: "reads a by-UUID skill's stored file bytes, which can cross a project boundary; must be gated by an Authorize* helper in the same function"},
	"GetFile":              {requiresAuthorizer: []string{"AuthorizeSkillAccess", "AuthorizeSkillWrite"}, why: "reads one stored file by UUID+path, which can cross a project boundary; must be gated by an Authorize* helper in the same function"},
	"RecordSkillPatch":     {why: "usage telemetry upsert (patch_count/last_patched_at); no content read or write"},
	// GetOrgIDForProject resolves the caller's project to its org so a load can
	// be attributed without crossing an org boundary. It reads only the project
	// row, but is paired with the read authorizer because its one caller uses it
	// after gating a skill that may live in another project.
	"GetOrgIDForProject": {requiresAuthorizer: []string{"AuthorizeSkillAccess", "AuthorizeSkillWrite"}, why: "resolves a project to its organization for load attribution; paired with the read authorizer that gated the served skill"},
	// RecordSkillLoad counts a load of a skill this same function just served.
	// It is paired with the read authorizer because the skill id comes from tool
	// arguments (get_skill accepts a name as well as a UUID): without the pairing
	// a caller could append load telemetry to a foreign skill's counter. It
	// writes one event + one rollup row + a counter, never content.
	"RecordSkillLoad": {requiresAuthorizer: []string{"AuthorizeSkillAccess", "AuthorizeSkillWrite"}, why: "load telemetry append for the skill this function already authorized; project_id is the skill's project (or the caller's project for a global/org skill) and the row carries no content"},
}

// Violation is a single guard failure.
type Violation struct {
	Kind   string // "unclassified-method", "missing-authorizer", "late-authorizer", "undeclared-raw-sql", "vanished-raw-sql"
	File   string
	Line   int
	Func   string
	Method string
	Detail string
}

// precedes reports whether a runs before b in source order. Calls arrive in
// (file, line, column) order, so this compares the line and then the column for
// two calls sharing a line.
func precedes(a, b RepositoryCall) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.Column < b.Column
}

// Check applies the method-level rules and the raw-SQL census. It returns the
// violations; an empty slice means the guard passes.
func Check(res *Result, table *Table) []Violation {
	var vs []Violation

	// Group repository calls by (file, func) so the authorizer-pairing rule can
	// see sibling calls in the same function.
	funcCalls := map[string][]RepositoryCall{}
	for _, c := range res.RepoCalls {
		key := c.File + "\x00" + c.Func
		funcCalls[key] = append(funcCalls[key], c)
	}

	for _, c := range res.RepoCalls {
		rule, ok := skillRepoRules[c.Method]
		if !ok {
			vs = append(vs, Violation{
				Kind:   "unclassified-method",
				File:   c.File,
				Line:   c.Line,
				Func:   c.Func,
				Method: c.Method,
				Detail: "a call on the raw skills.Repository handle uses a method that is not classified; classify it (with a justified rule, pairing it with the shared Authorize* helper where it can cross a project boundary) or route through the domain service",
			})
			continue
		}
		if len(rule.requiresAuthorizer) == 0 {
			continue
		}
		// The earliest matching authorizer decides ordering: a later second
		// Authorize* call cannot retroactively gate an earlier write.
		siblings := funcCalls[c.File+"\x00"+c.Func]
		authzIdx := -1
		for i := range siblings {
			if !containsString(rule.requiresAuthorizer, siblings[i].Method) {
				continue
			}
			if authzIdx < 0 || precedes(siblings[i], siblings[authzIdx]) {
				authzIdx = i
			}
		}
		if authzIdx < 0 {
			vs = append(vs, Violation{
				Kind:   "missing-authorizer",
				File:   c.File,
				Line:   c.Line,
				Func:   c.Func,
				Method: c.Method,
				Detail: fmt.Sprintf("skills.Repository.%s must be paired with %s in the same function (the shared authorizer REST also uses); this is the #1040 shape", c.Method, strings.Join(rule.requiresAuthorizer, "/")),
			})
			continue
		}
		// A write must be gated before it happens. Ordering by source position is
		// the whole point of #1928: an authorizer that runs after the mutation
		// satisfies presence but not the gate.
		if rule.mutates && !precedes(siblings[authzIdx], c) {
			vs = append(vs, Violation{
				Kind:   "late-authorizer",
				File:   c.File,
				Line:   c.Line,
				Func:   c.Func,
				Method: c.Method,
				Detail: fmt.Sprintf("skills.Repository.%s mutates but the shared %s call at line %d runs after it; move the authorizer before the write so a refused caller cannot leave a row behind (the #1916 shape)", c.Method, siblings[authzIdx].Method, siblings[authzIdx].Line),
			})
		}
	}

	// Raw-SQL census: every function that issues s.db.* raw SQL must be
	// declared in the table with a justification; an undeclared function is a
	// new, unreviewed raw-SQL access site.
	declaredRaw := map[string]string{}
	for _, e := range table.RawSQL {
		declaredRaw[e.File+"\x00"+e.Func] = e.Why
	}
	seen := map[string]bool{}
	for _, f := range res.RawSQLFuncs {
		key := f.File + "\x00" + f.Func
		seen[key] = true
		if _, ok := declaredRaw[key]; !ok {
			vs = append(vs, Violation{
				Kind:   "undeclared-raw-sql",
				File:   f.File,
				Func:   f.Func,
				Method: strings.Join(f.Methods, ", "),
				Detail: "a function in domain/mcp issues raw s.db.* SQL (against tables no import rule can see) and is not declared in mcp-authz.yaml; classify it with a justification, or route through the domain service",
			})
		}
	}
	for key := range declaredRaw {
		if !seen[key] {
			parts := strings.SplitN(key, "\x00", 2)
			vs = append(vs, Violation{
				Kind:   "vanished-raw-sql",
				File:   parts[0],
				Func:   parts[1],
				Detail: "declared raw-SQL function no longer issues raw SQL; remove the stale entry from mcp-authz.yaml",
			})
		}
	}

	sort.Slice(vs, func(i, j int) bool {
		if vs[i].File != vs[j].File {
			return vs[i].File < vs[j].File
		}
		if vs[i].Line != vs[j].Line {
			return vs[i].Line < vs[j].Line
		}
		if vs[i].Kind != vs[j].Kind {
			return vs[i].Kind < vs[j].Kind
		}
		return vs[i].Method < vs[j].Method
	})
	return vs
}

func containsString(list []string, v string) bool {
	for _, e := range list {
		if e == v {
			return true
		}
	}
	return false
}

// FormatViolations renders the guard failure message.
func FormatViolations(vs []Violation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "mcp-authz guard failed: %d violation(s)\n", len(vs))
	for _, v := range vs {
		switch v.Kind {
		case "unclassified-method":
			fmt.Fprintf(&b, "  - %s:%d [%s] skills.Repository.%s: %s\n", v.File, v.Line, v.Func, v.Method, v.Detail)
		case "missing-authorizer":
			fmt.Fprintf(&b, "  - %s:%d [%s] skills.Repository.%s: %s\n", v.File, v.Line, v.Func, v.Method, v.Detail)
		case "late-authorizer":
			fmt.Fprintf(&b, "  - %s:%d [%s] skills.Repository.%s: %s\n", v.File, v.Line, v.Func, v.Method, v.Detail)
		case "undeclared-raw-sql":
			fmt.Fprintf(&b, "  - %s [%s] raw s.db SQL (%s): %s\n", v.File, v.Func, v.Method, v.Detail)
		case "vanished-raw-sql":
			fmt.Fprintf(&b, "  - %s [%s]: %s\n", v.File, v.Func, v.Detail)
		}
	}
	fmt.Fprintf(&b, "\nRemediation: expected only when a new raw access site is added intentionally.\n")
	fmt.Fprintf(&b, "For a new skills.Repository method: add a justified rule in internal/mcpauthzguard\n")
	fmt.Fprintf(&b, "(pairing it with the shared Authorize* helper where it can cross a project boundary).\n")
	fmt.Fprintf(&b, "For a mutating method: call the authorizer before the write, not after it.\n")
	fmt.Fprintf(&b, "For a new raw s.db SQL site: regenerate the census with\n")
	fmt.Fprintf(&b, "  go run ./cmd/mcp-authz-guard -update\n")
	fmt.Fprintf(&b, "and review the diff so every new site names its justification.\n")
	return b.String()
}

package mcpauthzguard

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckRepositoryPairing(t *testing.T) {
	t.Run("delete without authorizer fails", func(t *testing.T) {
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Func: "executeDeleteSkill", Method: "Delete"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 1 || vs[0].Kind != "missing-authorizer" {
			t.Fatalf("expected one missing-authorizer violation, got %v", vs)
		}
	})

	t.Run("delete with AuthorizeSkillWrite before it passes", func(t *testing.T) {
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 8, Func: "executeDeleteSkill", Method: "AuthorizeSkillWrite"},
			{File: "skills_tools.go", Line: 10, Func: "executeDeleteSkill", Method: "Delete"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 0 {
			t.Fatalf("expected no violations, got %v", vs)
		}
	})

	t.Run("delete with AuthorizeSkillWrite after it fails ordering", func(t *testing.T) {
		// The #1916 shape: authorization is present, but only on the far side of
		// the mutation it was supposed to protect.
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Func: "executeDeleteSkill", Method: "Delete"},
			{File: "skills_tools.go", Line: 12, Func: "executeDeleteSkill", Method: "AuthorizeSkillWrite"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 1 || vs[0].Kind != "late-authorizer" {
			t.Fatalf("expected one late-authorizer violation, got %v", vs)
		}
		if vs[0].Method != "Delete" {
			t.Fatalf("expected the violation to name Delete, got %q", vs[0].Method)
		}
	})

	t.Run("FindByID gated by AuthorizeSkillWrite passes (read needs presence only)", func(t *testing.T) {
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Func: "executeUpdateSkill", Method: "FindByID"},
			{File: "skills_tools.go", Line: 12, Func: "executeUpdateSkill", Method: "AuthorizeSkillWrite"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 0 {
			t.Fatalf("expected no violations, got %v", vs)
		}
	})

	t.Run("create preceded by AuthorizeSkillWrite passes", func(t *testing.T) {
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Func: "executeCreateSkill", Method: "AuthorizeSkillWrite"},
			{File: "skills_tools.go", Line: 12, Func: "executeCreateSkill", Method: "CreateWithFiles"},
			{File: "skills_tools.go", Line: 14, Func: "executeCreateSkill", Method: "ListFiles"},
		}}
		if vs := Check(res, &Table{}); len(vs) != 0 {
			t.Fatalf("expected the authorized-before atomic create + paired file read to pass, got %v", vs)
		}
	})

	t.Run("create followed by the authorizer fails ordering", func(t *testing.T) {
		// Regression for #1916: CreateWithFiles then AuthorizeSkillWrite used to
		// satisfy the guard, leaving a skill row behind for a refused caller.
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Func: "executeCreateSkill", Method: "CreateWithFiles"},
			{File: "skills_tools.go", Line: 12, Func: "executeCreateSkill", Method: "AuthorizeSkillWrite"},
			{File: "skills_tools.go", Line: 14, Func: "executeCreateSkill", Method: "ListFiles"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 1 || vs[0].Kind != "late-authorizer" {
			t.Fatalf("expected one late-authorizer violation for the create, got %v", vs)
		}
	})

	t.Run("create gated only by the read authorizer fails", func(t *testing.T) {
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Func: "executeCreateSkill", Method: "AuthorizeSkillAccess"},
			{File: "skills_tools.go", Line: 12, Func: "executeCreateSkill", Method: "CreateWithFiles"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 1 || vs[0].Kind != "missing-authorizer" {
			t.Fatalf("expected one missing-authorizer violation, got %v", vs)
		}
	})

	t.Run("same-line calls are ordered by column", func(t *testing.T) {
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Column: 5, Func: "executeDeleteSkill", Method: "AuthorizeSkillWrite"},
			{File: "skills_tools.go", Line: 10, Column: 40, Func: "executeDeleteSkill", Method: "Delete"},
		}}
		if vs := Check(res, &Table{}); len(vs) != 0 {
			t.Fatalf("expected authorizer left of the delete to pass, got %v", vs)
		}

		res = &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Column: 5, Func: "executeDeleteSkill", Method: "Delete"},
			{File: "skills_tools.go", Line: 10, Column: 40, Func: "executeDeleteSkill", Method: "AuthorizeSkillWrite"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 1 || vs[0].Kind != "late-authorizer" {
			t.Fatalf("expected a delete left of its authorizer to fail, got %v", vs)
		}
	})

	t.Run("bundle authoring methods are classified", func(t *testing.T) {
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 20, Func: "executePutSkillFile", Method: "ReplaceFiles"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 1 || vs[0].Kind != "missing-authorizer" {
			t.Fatalf("expected a bundle replace without an authorizer to fail, got %v", vs)
		}
	})

	t.Run("unclassified method fails closed", func(t *testing.T) {
		res := &Result{RepoCalls: []RepositoryCall{
			{File: "skills_tools.go", Line: 10, Func: "executeListSkills", Method: "FindForAgent"},
		}}
		vs := Check(res, &Table{})
		if len(vs) != 1 || vs[0].Kind != "unclassified-method" {
			t.Fatalf("expected one unclassified-method violation, got %v", vs)
		}
	})
}

func TestCheckRawSQLCensus(t *testing.T) {
	table := &Table{RawSQL: []RawSQLEntry{
		{File: "service.go", Func: "executeQueryEntities", Why: "read-only"},
	}}

	t.Run("undeclared raw sql fails", func(t *testing.T) {
		res := &Result{RawSQLFuncs: []RawSQLFunc{
			{File: "service.go", Func: "executeNewRawThing", Methods: []string{"NewRaw"}},
		}}
		vs := Check(res, table)
		if len(vs) != 2 { // undeclared-raw-sql + vanished-raw-sql (the declared one is now missing)
			t.Fatalf("expected 2 violations, got %v", vs)
		}
	})

	t.Run("vanished raw sql fails", func(t *testing.T) {
		res := &Result{}
		vs := Check(res, table)
		if len(vs) != 1 || vs[0].Kind != "vanished-raw-sql" {
			t.Fatalf("expected one vanished-raw-sql violation, got %v", vs)
		}
	})

	t.Run("clean passes", func(t *testing.T) {
		res := &Result{RawSQLFuncs: []RawSQLFunc{
			{File: "service.go", Func: "executeQueryEntities", Methods: []string{"NewSelect"}},
		}}
		vs := Check(res, table)
		if len(vs) != 0 {
			t.Fatalf("expected no violations, got %v", vs)
		}
	})
}

func TestExtractFixture(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("domain/mcp/skills_tools.go", `package mcp

func (s *Service) executeDeleteSkill() {
	if err := s.skillsRepo.AuthorizeSkillWrite(); err != nil {
		return
	}
	if err := s.skillsRepo.Delete(); err != nil {
		return
	}
}
`)
	write("domain/mcp/query.go", `package mcp

func (s *Service) run() {
	_ = s.db.NewSelect().Table("kb.graph_objects")
}
`)

	res, err := Extract(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.RepoCalls) != 2 {
		t.Fatalf("expected 2 repo calls (AuthorizeSkillWrite + Delete), got %d", len(res.RepoCalls))
	}
	var methods []string
	for _, c := range res.RepoCalls {
		methods = append(methods, c.Method)
		if c.Column < 1 {
			t.Fatalf("expected a source column for %s, got %d", c.Method, c.Column)
		}
	}
	if !contains(methods, "Delete") || !contains(methods, "AuthorizeSkillWrite") {
		t.Fatalf("expected Delete and AuthorizeSkillWrite, got %v", methods)
	}
	// The fixture authorizes before the delete, so the extracted positions must
	// satisfy the ordering rule; declare the fixture's raw-SQL site so the
	// census does not mask the pairing result.
	declared := &Table{}
	for _, f := range res.RawSQLFuncs {
		declared.RawSQL = append(declared.RawSQL, RawSQLEntry{File: f.File, Func: f.Func, Why: "fixture"})
	}
	if vs := Check(res, declared); len(vs) != 0 {
		t.Fatalf("expected the extracted delete ordering to pass, got %v", vs)
	}
	if len(res.RawSQLFuncs) != 1 {
		t.Fatalf("expected 1 raw sql function, got %d", len(res.RawSQLFuncs))
	}
	if res.RawSQLFuncs[0].Func != "run" {
		t.Fatalf("expected func run, got %q", res.RawSQLFuncs[0].Func)
	}
}

func TestExtractCatchesAuthorizerAfterMutation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "domain", "mcp", "skills_tools.go")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// The #1916 arrangement, written out: create, then authorize.
	if err := os.WriteFile(path, []byte(`package mcp

func (s *Service) executeCreateSkill() {
	if err := s.skillsRepo.CreateWithFiles(); err != nil {
		return
	}
	if err := s.skillsRepo.AuthorizeSkillWrite(); err != nil {
		return
	}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Extract(dir)
	if err != nil {
		t.Fatal(err)
	}
	vs := Check(res, &Table{})
	if len(vs) != 1 || vs[0].Kind != "late-authorizer" {
		t.Fatalf("expected the extracted create-then-authorize arrangement to fail with late-authorizer, got %v", vs)
	}
}

func contains(list []string, v string) bool {
	for _, e := range list {
		if e == v {
			return true
		}
	}
	return false
}

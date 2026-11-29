package main

import (
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

// TestIsLoopback pins the guard that makes a mutating run against a laptop
// database deliberate. It fails closed: every form it cannot interpret is local,
// because a keyword/value DSN, a socket host or an unparseable URL all point at
// some database and a refusal a flag can override is recoverable.
func TestIsLoopback(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		want bool
	}{
		{"localhost", "postgres://emergent:pw@localhost:5432/emergent?sslmode=disable", true},
		{"localhost uppercase", "postgres://emergent:pw@LOCALHOST:5432/emergent", true},
		{"localhost trailing dot", "postgres://emergent:pw@localhost.:5432/emergent", true},
		{"ipv4 loopback", "postgres://emergent:pw@127.0.0.1:5432/emergent?sslmode=disable", true},
		{"ipv4 loopback alternate", "postgres://emergent:pw@127.1.2.3:5432/emergent", true},
		{"ipv6 loopback", "postgres://emergent:pw@[::1]:5432/emergent", true},
		{"wildcard bind", "postgres://emergent:pw@0.0.0.0:5432/emergent", true},
		{"no host is a unix socket", "postgres:///emergent", true},
		{"keyword dsn, localhost", "host=localhost dbname=emergent user=emergent", true},
		{"keyword dsn, quoted loopback", "host='127.0.0.1' user=emergent", true},
		{"keyword dsn, unix socket", "host=/var/run/postgresql dbname=emergent", true},
		{"keyword dsn, no host key", "dbname=emergent user=emergent", true},
		{"multi-host with a loopback member", "postgres://emergent:pw@db:5432,localhost:5432/emergent", true},
		{"container name", "postgres://emergent:pw@db:5432/emergent", false},
		{"remote host", "postgres://emergent:pw@db.example.com:5432/emergent", false},
		{"multi-host, all remote", "postgres://emergent:pw@db1:5432,db2:5432/emergent", false},
		{"keyword dsn, remote", "host=db.example.com dbname=emergent", false},
		{"empty dsn", "", true},
		{"unparseable url", "postgres://[::1:5432/emergent", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLoopback(tc.dsn); got != tc.want {
				t.Fatalf("isLoopback(%q) = %v, want %v", tc.dsn, got, tc.want)
			}
		})
	}
}

// TestDatabaseURLPrecedence pins the resolution the in-container instruction
// depends on: the self-hosted compose sets POSTGRES_HOST/POSTGRES_PORT/POSTGRES_DB
// and docker exec inherits none of the entrypoint's exports, so the command must
// read those spellings, not only DB_HOST, and it must agree with emergent-migrate.
func TestDatabaseURLPrecedence(t *testing.T) {
	cases := []struct {
		name     string
		env      map[string]string
		want     string
		wantWarn string
		wantErr  bool
	}{
		{
			name: "database url wins",
			env:  map[string]string{"DATABASE_URL": "postgres://u:p@db:5432/x", "POSTGRES_HOST": "other"},
			want: "postgres://u:p@db:5432/x?application_name=memory-schemaregistry",
		},
		{
			name: "self-hosted compose spelling",
			env: map[string]string{
				"POSTGRES_HOST": "db", "POSTGRES_PORT": "5432", "POSTGRES_DB": "emergent",
				"POSTGRES_USER": "emergent", "POSTGRES_PASSWORD": "pw",
			},
			want: "postgres://emergent:pw@db:5432/emergent?application_name=memory-schemaregistry&sslmode=disable",
		},
		{
			name: "db host wins over postgres host",
			env: map[string]string{
				"DB_HOST": "db", "POSTGRES_HOST": "ignored", "POSTGRES_PASSWORD": "pw",
			},
			want: "postgres://emergent:pw@db:5432/emergent?application_name=memory-schemaregistry&sslmode=disable",
		},
		{
			name:     "no host defaults to loopback and says so",
			env:      map[string]string{"POSTGRES_PASSWORD": "pw"},
			want:     "postgres://emergent:pw@localhost:5432/emergent?application_name=memory-schemaregistry&sslmode=disable",
			wantWarn: "no database host was configured",
		},
		{
			name: "loopback resolved while postgres host points elsewhere",
			env: map[string]string{
				"DB_HOST": "localhost", "POSTGRES_HOST": "db", "POSTGRES_PASSWORD": "pw",
			},
			want:     "postgres://emergent:pw@localhost:5432/emergent?application_name=memory-schemaregistry&sslmode=disable",
			wantWarn: "POSTGRES_HOST=db points somewhere other than",
		},
		{
			name: "credentials escaped",
			env: map[string]string{
				"POSTGRES_HOST": "db", "POSTGRES_PASSWORD": "p@ss:w/rd",
			},
			want: "postgres://emergent:p%40ss%3Aw%2Frd@db:5432/emergent?application_name=memory-schemaregistry&sslmode=disable",
		},
		{
			name:    "no credential source",
			env:     map[string]string{"POSTGRES_HOST": "db"},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string { return tc.env[key] }
			got, warning, err := databaseURL(getenv)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("databaseURL: %v", err)
			}
			if got != tc.want {
				t.Fatalf("dsn = %q,\nwant  %q", got, tc.want)
			}
			if tc.wantWarn != "" && !strings.Contains(warning, tc.wantWarn) {
				t.Fatalf("warning = %q, want it to contain %q", warning, tc.wantWarn)
			}
			if tc.wantWarn == "" && warning != "" {
				t.Fatalf("unexpected warning: %q", warning)
			}
		})
	}
}

// TestRunExitCodes keeps the documented codes true: 3 is usage, 2 is a refusal,
// 0 is help — and the flag package must not exit 2 on its own, which is what
// flag.ExitOnError would do.
func TestRunExitCodes(t *testing.T) {
	noEnv := func(string) string { return "" }
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"no arguments", nil, exitUsage},
		{"both scopes", []string{"-project", "00000000-0000-0000-0000-000000000000", "-all-projects"}, exitUsage},
		{"bad project id", []string{"-project", "not-a-uuid"}, exitUsage},
		{"unknown flag", []string{"-nope"}, exitUsage},
		{"unexpected argument", []string{"-all-projects", "extra"}, exitUsage},
		{"help", []string{"-h"}, exitOK},
		{"no credentials", []string{"-all-projects"}, exitError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := run(tc.args, noEnv); got != tc.want {
				t.Fatalf("run(%v) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

// TestTallyDistinguishesTheTwoShapes keeps the summary honest: a blocking
// collision and a lone catalogue spelling are different findings, and the counts
// come from the plan rather than from the loop.
func TestTallyDistinguishesTheTwoShapes(t *testing.T) {
	var tally repairTally
	tally.add(&schemaregistry.CaseCollisionPlan{Repairs: []schemaregistry.CaseCollisionRepair{
		{},
		{Rename: true},
	}})
	tally.add(&schemaregistry.CaseCollisionPlan{Repairs: []schemaregistry.CaseCollisionRepair{
		{Rename: true},
	}})

	if tally.collisions != 1 || tally.renames != 2 {
		t.Fatalf("tally = %+v, want 1 collision and 2 renames", tally)
	}
	if got := tally.String(); got != "3 repair(s): 1 case collision(s), 2 catalogue spelling(s)" {
		t.Fatalf("summary = %q", got)
	}
}

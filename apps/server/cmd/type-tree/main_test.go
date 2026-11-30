package main

import "testing"

// TestRunExitCodes keeps the documented codes true: 3 is usage, 2 is a refusal, 1
// is an error, 0 is help — and the flag package must not exit 2 on its own, which
// is what flag.ExitOnError would do. The two database cases stop before or at the
// connection attempt, so neither needs a database.
func TestRunExitCodes(t *testing.T) {
	const (
		zeroProject = "00000000-0000-0000-0000-000000000000"
		loopbackDSN = "postgres://emergent:emergent@127.0.0.1:5432/emergent?sslmode=disable"
		// Port 1 refuses immediately, so the test never waits on a network timeout.
		unreachableDSN = "postgres://emergent:emergent@127.0.0.1:1/emergent?sslmode=disable"
	)
	noEnv := func(string) string { return "" }
	withDSN := func(dsn string) func(string) string {
		return func(key string) string {
			if key == "DATABASE_URL" {
				return dsn
			}
			return ""
		}
	}

	cases := []struct {
		name string
		args []string
		env  func(string) string
		want int
	}{
		{"no arguments", nil, noEnv, exitUsage},
		{"both scopes", []string{"-project", zeroProject, "-all-projects"}, noEnv, exitUsage},
		{"bad project id", []string{"-project", "not-a-uuid"}, noEnv, exitUsage},
		{"unknown flag", []string{"-nope"}, noEnv, exitUsage},
		{"unexpected argument", []string{"-all-projects", "extra"}, noEnv, exitUsage},
		{"help", []string{"-h"}, noEnv, exitOK},
		{"mutating run against a loopback database", []string{"-all-projects", "-apply"}, withDSN(loopbackDSN), exitRefused},
		{"unreachable database", []string{"-all-projects"}, withDSN(unreachableDSN), exitError},
		// A cut is a write, so it is never implied by a read-only run, never
		// fanned out over every project, and never accepted without a name.
		{"cut without apply", []string{"-project", zeroProject, "-cut", "A"}, noEnv, exitUsage},
		{"cut across every project", []string{"-all-projects", "-apply", "-cut", "A"}, noEnv, exitUsage},
		{"cut without a name", []string{"-project", zeroProject, "-apply", "-cut", "  "}, noEnv, exitUsage},
		{"cut respects the loopback refusal", []string{"-project", zeroProject, "-apply", "-cut", "A"}, withDSN(loopbackDSN), exitRefused},
		// The parity check is read-only. Combining it with a write is a usage
		// error, and a parity run that cannot read the database refuses (2)
		// rather than reporting a generic error: it cannot verify.
		{"parity needs a scope", []string{"-parity"}, noEnv, exitUsage},
		{"parity with apply", []string{"-all-projects", "-parity", "-apply"}, noEnv, exitUsage},
		{"parity with cut", []string{"-project", zeroProject, "-parity", "-apply", "-cut", "A"}, noEnv, exitUsage},
		{"parity with an unreachable database is unverified", []string{"-all-projects", "-parity"}, withDSN(unreachableDSN), exitRefused},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := run(tc.args, tc.env); got != tc.want {
				t.Fatalf("run(%v) = %d, want %d", tc.args, got, tc.want)
			}
		})
	}
}

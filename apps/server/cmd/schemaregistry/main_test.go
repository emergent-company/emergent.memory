package main

import (
	"testing"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

// TestIsLoopback pins the guard that makes a mutating run against a laptop
// database deliberate: -confirm refuses a loopback DSN unless -allow-localhost
// says so, and a remote host must never be mistaken for one.
func TestIsLoopback(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		want bool
	}{
		{"localhost", "postgres://emergent:pw@localhost:5432/emergent?sslmode=disable", true},
		{"ipv4 loopback", "postgres://emergent:pw@127.0.0.1:5432/emergent?sslmode=disable", true},
		{"ipv4 loopback alternate", "postgres://emergent:pw@127.1.2.3:5432/emergent", true},
		{"ipv6 loopback", "postgres://emergent:pw@[::1]:5432/emergent", true},
		{"container name", "postgres://emergent:pw@db:5432/emergent", false},
		{"remote host", "postgres://emergent:pw@db.example.com:5432/emergent", false},
		{"empty host", "postgres:///emergent", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLoopback(tc.dsn); got != tc.want {
				t.Fatalf("isLoopback(%q) = %v, want %v", tc.dsn, got, tc.want)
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

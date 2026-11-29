package main

import (
	"testing"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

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

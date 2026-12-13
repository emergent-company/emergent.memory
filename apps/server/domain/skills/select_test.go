package skills

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSelectForAgent pins the one selection rule: wildcard, explicit list,
// auto-load prefix, explicit-first dedup, and an absent skill. The prompt
// builder, the skill tool and the materialiser all call this, so a regression
// here is a regression in all three.
func TestSelectForAgent(t *testing.T) {
	all := []*Skill{
		{Name: "alpha"},
		{Name: "diane.meetings"},
		{Name: "diane.review"},
		{Name: "research"},
	}

	namesOf := func(list []*Skill) []string {
		out := make([]string, len(list))
		for i, s := range list {
			out[i] = s.Name
		}
		return out
	}

	tests := []struct {
		name     string
		declared []string
		autoLoad bool
		agent    string
		excluded []string
		want     []string
	}{
		{
			name:     "wildcard selects everything",
			declared: []string{"*"},
			want:     []string{"alpha", "diane.meetings", "diane.review", "research"},
		},
		{
			name:     "explicit list selects only the named skills in declared order",
			declared: []string{"research", "alpha"},
			want:     []string{"research", "alpha"},
		},
		{
			name:     "auto-load prefix matches only the agent's own skills",
			autoLoad: true,
			agent:    "diane",
			want:     []string{"diane.meetings", "diane.review"},
		},
		{
			name:     "explicit names come before auto-loaded ones, without duplication",
			declared: []string{"diane.review", "research"},
			autoLoad: true,
			agent:    "diane",
			want:     []string{"diane.review", "research", "diane.meetings"},
		},
		{
			name:     "an absent skill is dropped, not invented",
			declared: []string{"missing"},
			want:     nil,
		},
		{
			name:     "nothing declared and no auto-load selects nothing",
			declared: nil,
			want:     nil,
		},
		{
			name:     "duplicate declarations deduplicate",
			declared: []string{"alpha", "alpha"},
			want:     []string{"alpha"},
		},
		{
			name:     "auto-load with no agent name matches nothing",
			autoLoad: true,
			want:     nil,
		},
		{
			name:     "an excluded learned skill is subtracted from the auto-loaded set",
			autoLoad: true,
			agent:    "diane",
			excluded: []string{"diane.review"},
			want:     []string{"diane.meetings"},
		},
		{
			name:     "an excluded skill the author also declared still loads",
			declared: []string{"diane.review"},
			autoLoad: true,
			agent:    "diane",
			excluded: []string{"diane.review"},
			want:     []string{"diane.review", "diane.meetings"},
		},
		{
			name:     "an exclusion that matches nothing changes nothing",
			autoLoad: true,
			agent:    "diane",
			excluded: []string{"someone-else.skill"},
			want:     []string{"diane.meetings", "diane.review"},
		},
		{
			name:     "wildcard is an explicit declaration, so an exclusion cannot empty it",
			declared: []string{"*"},
			excluded: []string{"diane.review"},
			want:     []string{"alpha", "diane.meetings", "diane.review", "research"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectForAgent(tc.declared, tc.autoLoad, tc.agent, tc.excluded, all)
			if tc.want == nil {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tc.want, namesOf(got))
		})
	}
}

// TestSelectForAgent_DoesNotMutateInputs checks the selection never reorders the
// caller's slice: three consumers share the same loaded set.
func TestSelectForAgent_DoesNotMutateInputs(t *testing.T) {
	all := []*Skill{{Name: "diane.meetings"}, {Name: "alpha"}}
	before := append([]*Skill(nil), all...)

	_ = SelectForAgent([]string{"alpha"}, true, "diane", []string{"diane.meetings"}, all)

	assert.Equal(t, before, all, "the shared skill list must not be reordered in place")
}

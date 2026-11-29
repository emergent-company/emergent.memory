package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/acp"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/a2a"
)

// cardServer serves an extended AgentCard with the given skills.
func cardServer(t *testing.T, skills []a2a.AgentSkill) *a2a.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/extendedAgentCard" {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(a2a.AgentCard{Name: "test", Skills: skills}); err != nil {
			t.Errorf("encode card: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return a2a.NewClientWithHTTP(srv.URL, "emt_test", srv.Client())
}

// TestDiscoverModesExpandsProfiles pins that each advertised profile becomes its
// own selectable mode, composed as "<skill>-<profile>", while the base skill
// mode stays in the list.
func TestDiscoverModesExpandsProfiles(t *testing.T) {
	client := cardServer(t, []a2a.AgentSkill{
		{
			ID: "coding", Name: "Coding",
			Metadata: map[string]any{
				a2a.ProfileListMetadataKey: []a2a.SkillProfile{
					{ID: "plan", Label: "Plan", Description: "read-only"},
				},
			},
		},
		{ID: "review", Name: "Review"},
	})

	modes := discoverModes(context.Background(), client)
	if len(modes) != 3 {
		t.Fatalf("modes = %+v, want coding, review and coding-plan", modes)
	}

	byID := make(map[string]acp.Mode, len(modes))
	for _, m := range modes {
		byID[m.ID] = m
	}
	if m, ok := byID["coding"]; !ok || m.Skill != "coding" || m.Profile != "" {
		t.Errorf("coding mode = %+v, want skill coding in the default profile", byID["coding"])
	}
	if m, ok := byID["review"]; !ok || m.Skill != "review" {
		t.Errorf("review mode = %+v, want skill review", byID["review"])
	}
	plan, ok := byID["coding-plan"]
	if !ok {
		t.Fatalf("coding-plan missing from %+v", modes)
	}
	if plan.Skill != "coding" || plan.Profile != "plan" {
		t.Errorf("coding-plan = %+v, want skill coding / profile plan", plan)
	}
	if plan.Name != "Coding · Plan" || plan.Description != "read-only" {
		t.Errorf("coding-plan label = %q / %q, want the profile's label and description", plan.Name, plan.Description)
	}
}

// TestDiscoverModesComposedIDCollision pins that a skill whose own id collides
// with a composed "<skill>-<profile>" id is not shadowed: the skill wins, because
// its mode is added first and routing by skill id must keep working.
func TestDiscoverModesComposedIDCollision(t *testing.T) {
	client := cardServer(t, []a2a.AgentSkill{
		{
			ID: "coding", Name: "Coding",
			Metadata: map[string]any{
				a2a.ProfileListMetadataKey: []a2a.SkillProfile{{ID: "plan", Label: "Plan"}},
			},
		},
		// A definition genuinely named "coding-plan" owns that mode id.
		{ID: "coding-plan", Name: "Coding Plan Agent"},
	})

	modes := discoverModes(context.Background(), client)
	if len(modes) != 2 {
		t.Fatalf("modes = %+v, want 2 (no duplicate id)", modes)
	}
	for _, m := range modes {
		if m.ID != "coding-plan" {
			continue
		}
		if m.Skill != "coding-plan" || m.Profile != "" {
			t.Errorf("coding-plan = %+v, want the skill itself, not the composed profile", m)
		}
	}
}

// TestDiscoverModesWithoutProfiles pins the backwards-compatible shape: a card
// with no profile metadata yields exactly one mode per skill.
func TestDiscoverModesWithoutProfiles(t *testing.T) {
	client := cardServer(t, []a2a.AgentSkill{{ID: "coding", Name: "Coding"}})
	modes := discoverModes(context.Background(), client)
	if len(modes) != 1 || modes[0].ID != "coding" || modes[0].Skill != "coding" || modes[0].Profile != "" {
		t.Fatalf("modes = %+v, want a single coding mode", modes)
	}
}

package acp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/a2a"
)

// agentProfileModes is the mode list discoverModes derives for a project whose
// only external agent is "coding" and which advertises the built-in plan profile.
func agentProfileModes() []Mode {
	return []Mode{
		{ID: "coding", Name: "Coding", Skill: "coding"},
		{ID: "coding-plan", Name: "Coding · Plan", Skill: "coding", Profile: "plan"},
	}
}

// profileAgent is an Agent whose default skill is the "coding" agent from
// agentProfileModes, so the default mode is the agent's build profile.
func profileAgent(t *testing.T, handler http.HandlerFunc) *Agent {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client := a2a.NewClientWithHTTP(srv.URL, "emt_test", srv.Client())
	return NewAgent(client, "coding", "test", agentProfileModes())
}

func TestResolveModeTarget(t *testing.T) {
	modes := agentProfileModes()

	for _, tc := range []struct {
		id          string
		wantSkill   string
		wantProfile string
	}{
		// A bare skill slug is the default (build) profile, which is what
		// MEMORY_AGENT and a client that never set a mode send.
		{id: "coding", wantSkill: "coding", wantProfile: ""},
		{id: "coding-plan", wantSkill: "coding", wantProfile: "plan"},
		// An unadvertised id is still routed as a skill: the server owns the
		// decision to reject it (SKILL_NOT_FOUND), and guessing a profile here
		// would silently narrow a legitimate agent.
		{id: "other-agent", wantSkill: "other-agent", wantProfile: ""},
	} {
		skill, profile := resolveModeTarget(modes, tc.id)
		if skill != tc.wantSkill || profile != tc.wantProfile {
			t.Errorf("resolveModeTarget(%q) = (%q, %q), want (%q, %q)",
				tc.id, skill, profile, tc.wantSkill, tc.wantProfile)
		}
	}

	// The fallback single mode (no card) routes its id as the default skill.
	skill, profile := resolveModeTarget(ensureDefaultMode(nil, "coding"), "coding")
	if skill != "coding" || profile != "" {
		t.Errorf("fallback mode = (%q, %q), want (coding, \"\")", skill, profile)
	}
}

func TestModeIDFor(t *testing.T) {
	agent := &Agent{modes: agentProfileModes()}
	if got := agent.modeIDFor("coding", ""); got != "coding" {
		t.Errorf("modeIDFor(coding, \"\") = %q, want coding", got)
	}
	if got := agent.modeIDFor("coding", "plan"); got != "coding-plan" {
		t.Errorf("modeIDFor(coding, plan) = %q, want coding-plan", got)
	}
	// An unadvertised pair still produces an id, so current_mode_update can name
	// the selected target even when the card was stale.
	if got := agent.modeIDFor("coding", "audit"); got != "coding-audit" {
		t.Errorf("modeIDFor(coding, audit) = %q, want coding-audit", got)
	}
}

func TestSessionNewAdvertisesProfiles(t *testing.T) {
	agent := profileAgent(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
	})

	resp, err := agent.newSession()
	if err != nil {
		t.Fatalf("newSession returned error: %v", err)
	}
	if resp.Modes.CurrentModeID != "coding" {
		t.Errorf("currentModeId = %q, want coding (the default build profile)", resp.Modes.CurrentModeID)
	}
	if len(resp.Modes.AvailableModes) != 2 {
		t.Fatalf("availableModes = %+v, want the agent and its plan profile", resp.Modes.AvailableModes)
	}
	if got := resp.Modes.AvailableModes[1]; got.ID != "coding-plan" || got.Skill != "coding" || got.Profile != "plan" {
		t.Errorf("second mode = %+v, want coding-plan → (coding, plan)", got)
	}

	opts := resp.ConfigOptions
	if len(opts) != 1 || opts[0].CurrentValue != "coding" {
		t.Fatalf("configOptions = %+v, want one option on coding", opts)
	}
	if len(opts[0].Options) != 2 {
		t.Errorf("configOption.options = %+v, want 2 entries", opts[0].Options)
	}
}

// TestPromptSendsSelectedProfile pins the wire contract: a mode pair travels as
// skillId plus profile, and a bare agent sends no profile key at all so a
// third-party server sees exactly the metadata it saw before.
func TestPromptSendsSelectedProfile(t *testing.T) {
	for _, tc := range []struct {
		name        string
		modeID      string
		wantSkill   any
		wantProfile any
	}{
		{name: "plan", modeID: "coding-plan", wantSkill: "coding", wantProfile: "plan"},
		{name: "build", modeID: "coding", wantSkill: "coding", wantProfile: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodyCh := make(chan a2a.SendMessageRequest, 1)
			agent := profileAgent(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/message:stream" {
					t.Errorf("unexpected path %q", r.URL.Path)
				}
				var body a2a.SendMessageRequest
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode body: %v", err)
				}
				bodyCh <- body
				writeSSEEvents(w, []a2a.StreamResponse{
					{Task: &a2a.Task{ID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateSubmitted}}},
					{Message: &a2a.Message{MessageID: "m1", Role: a2a.RoleAgent, Parts: []a2a.Part{a2a.TextPart("ok")}}},
					{Task: &a2a.Task{ID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}},
				})
			})

			sessID := mustNewSession(t, agent)
			if err := agent.setMode(SetModeParams{SessionID: sessID, ModeID: tc.modeID}); err != nil {
				t.Fatalf("setMode returned error: %v", err)
			}
			if _, err := agent.prompt(context.Background(), PromptParams{
				SessionID: sessID,
				Prompt:    []ContentBlock{{Type: "text", Text: "hello"}},
			}, func(any) error { return nil }); err != nil {
				t.Fatalf("prompt returned error: %v", err)
			}

			body := <-bodyCh
			if got := body.Message.Metadata[a2a.SkillIDMetadataKey]; got != tc.wantSkill {
				t.Errorf("skillId = %v, want %v", got, tc.wantSkill)
			}
			got, has := body.Message.Metadata[a2a.ProfileMetadataKey]
			if tc.wantProfile == nil {
				if has {
					t.Errorf("profile = %v, want the key absent in build mode", got)
				}
				return
			}
			if got != tc.wantProfile {
				t.Errorf("profile = %v, want %v", got, tc.wantProfile)
			}
		})
	}
}

// TestSetConfigOptionCarriesProfile pins the second surface a client can use to
// pick a mode: the config-options select composes to the same (skill, profile).
func TestSetConfigOptionCarriesProfile(t *testing.T) {
	bodyCh := make(chan a2a.SendMessageRequest, 1)
	agent := profileAgent(t, func(w http.ResponseWriter, r *http.Request) {
		var body a2a.SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		bodyCh <- body
		writeSSEEvents(w, []a2a.StreamResponse{
			{Task: &a2a.Task{ID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}},
		})
	})

	sessID := mustNewSession(t, agent)
	opts, err := agent.setConfigOption(SetConfigOptionParams{
		SessionID: sessID, ConfigID: agentConfigOptionID, Value: "coding-plan",
	})
	if err != nil {
		t.Fatalf("setConfigOption returned error: %v", err)
	}
	if len(opts) != 1 || opts[0].CurrentValue != "coding-plan" {
		t.Fatalf("configOptions = %+v, want currentValue coding-plan", opts)
	}

	if _, err := agent.prompt(context.Background(), PromptParams{
		SessionID: sessID,
		Prompt:    []ContentBlock{{Type: "text", Text: "hi"}},
	}, func(any) error { return nil }); err != nil {
		t.Fatalf("prompt returned error: %v", err)
	}

	body := <-bodyCh
	if got := body.Message.Metadata[a2a.SkillIDMetadataKey]; got != "coding" {
		t.Errorf("skillId = %v, want coding", got)
	}
	if got := body.Message.Metadata[a2a.ProfileMetadataKey]; got != "plan" {
		t.Errorf("profile = %v, want plan", got)
	}
}

// TestHITLResumeKeepsProfile pins that a resume carries no profile: the server
// re-derives it from the paused run row, so a plan run that paused for input
// cannot come back as build.
func TestHITLResumeKeepsProfile(t *testing.T) {
	bodyCh := make(chan a2a.SendMessageRequest, 2)
	agent := profileAgent(t, func(w http.ResponseWriter, r *http.Request) {
		var body a2a.SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		bodyCh <- body

		if body.Message.TaskID == "" {
			writeSSEEvents(w, []a2a.StreamResponse{
				{Task: &a2a.Task{ID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateSubmitted}}},
				{StatusUpdate: &a2a.TaskStatusUpdateEvent{TaskID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired, Message: &a2a.Message{Role: a2a.RoleAgent, Parts: []a2a.Part{a2a.TextPart("Which file?")}}}}},
			})
			return
		}
		writeSSEEvents(w, []a2a.StreamResponse{
			{Task: &a2a.Task{ID: "task-1", ContextID: "ctx-1", Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}}},
		})
	})

	sessID := mustNewSession(t, agent)
	if err := agent.setMode(SetModeParams{SessionID: sessID, ModeID: "coding-plan"}); err != nil {
		t.Fatalf("setMode returned error: %v", err)
	}

	if _, err := agent.prompt(context.Background(), PromptParams{
		SessionID: sessID,
		Prompt:    []ContentBlock{{Type: "text", Text: "start"}},
	}, func(any) error { return nil }); err != nil {
		t.Fatalf("first prompt returned error: %v", err)
	}
	if _, err := agent.prompt(context.Background(), PromptParams{
		SessionID: sessID,
		Prompt:    []ContentBlock{{Type: "text", Text: "src/main.go"}},
	}, func(any) error { return nil }); err != nil {
		t.Fatalf("resume prompt returned error: %v", err)
	}

	first := <-bodyCh
	if first.Message.Metadata[a2a.ProfileMetadataKey] != "plan" {
		t.Fatalf("first turn profile = %v, want plan", first.Message.Metadata[a2a.ProfileMetadataKey])
	}
	resume := <-bodyCh
	if resume.Message.TaskID != "task-1" {
		t.Fatalf("second turn taskId = %q, want the paused task", resume.Message.TaskID)
	}
	if _, has := resume.Message.Metadata[a2a.ProfileMetadataKey]; has {
		t.Errorf("resume carried a profile: %v (the server re-derives it from the run)", resume.Message.Metadata)
	}
}

package agents

import (
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// countingRelationshipModel is a deterministic model.LLM that records how many
// times it was actually asked to generate, so a test can prove the
// relationship phase skipped the model rather than merely tolerating its
// answer.
type countingRelationshipModel struct {
	calls  int
	answer string
}

func (m *countingRelationshipModel) Name() string { return "counting-relationship-model" }

func (m *countingRelationshipModel) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	answer := m.answer
	if answer == "" {
		answer = `{"relationships":[]}`
	}
	return func(yield func(*model.LLMResponse, error) bool) {
		m.calls++
		yield(&model.LLMResponse{Content: genai.NewContentFromText(answer, "model")}, nil)
	}
}

// runRelationshipBuilder drives the real agent through an ADK runner, the same
// way the extraction pipeline does, and returns the final session and model.
func runRelationshipBuilder(t *testing.T, initial map[string]any) (session.Session, *countingRelationshipModel) {
	t.Helper()
	ctx := context.Background()

	llm := &countingRelationshipModel{}
	ag, err := NewRelationshipBuilderAgent(RelationshipBuilderConfig{
		Model:  llm,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("create relationship builder: %v", err)
	}

	sessSvc := session.InMemoryService()
	createResp, err := sessSvc.Create(ctx, &session.CreateRequest{
		AppName: "test",
		UserID:  "system",
		State:   initial,
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	r, err := runner.New(runner.Config{
		Agent:          ag,
		SessionService: sessSvc,
		AppName:        "test",
	})
	if err != nil {
		t.Fatalf("create runner: %v", err)
	}

	message := &genai.Content{
		Role:  "user",
		Parts: []*genai.Part{genai.NewPartFromText("Build the relationships.")},
	}
	for _, runErr := range r.Run(ctx, "system", createResp.Session.ID(), message, agent.RunConfig{}) {
		if runErr != nil {
			t.Fatalf("run relationship builder: %v", runErr)
		}
	}

	getResp, err := sessSvc.Get(ctx, &session.GetRequest{
		AppName:   "test",
		UserID:    "system",
		SessionID: createResp.Session.ID(),
	})
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	return getResp.Session, llm
}

// TestRelationshipBuilder_NoEntitiesSkipsTheModel is the #1793 regression: a
// document whose extraction found no entities must complete the relationship
// phase without asking the model at all. The old provider answered this state
// with an error, which the runner surfaced as a fatal
// "failed to evaluate ... instruction provider" and dead-lettered the job.
func TestRelationshipBuilder_NoEntitiesSkipsTheModel(t *testing.T) {
	sess, llm := runRelationshipBuilder(t, map[string]any{
		"extracted_entities": []InternalEntity{},
		"document_text":      "A list of logo source URLs.",
	})

	if llm.calls != 0 {
		t.Fatalf("model called %d times for an entity-free document, want 0", llm.calls)
	}

	raw, err := sess.State().Get("extracted_relationships")
	if err != nil {
		t.Fatalf("extracted_relationships not persisted: %v", err)
	}
	relationships, problem := parseRelationships(raw)
	if problem != "" {
		t.Fatalf("persisted relationships unusable: %s", problem)
	}
	if len(relationships) != 0 {
		t.Fatalf("relationships = %d, want 0", len(relationships))
	}
}

// TestRelationshipBuilder_WithEntitiesCallsTheModel guards the other side of
// the gate: a document that did produce entities still runs the relationship
// prompt.
func TestRelationshipBuilder_WithEntitiesCallsTheModel(t *testing.T) {
	sess, llm := runRelationshipBuilder(t, map[string]any{
		"extracted_entities": []InternalEntity{
			{TempID: "organization_acme", Name: "Acme", Type: "Organization"},
			{TempID: "person_jane", Name: "Jane", Type: "Person"},
		},
		"document_text": "Jane works at Acme.",
	})

	if llm.calls != 1 {
		t.Fatalf("model called %d times, want 1", llm.calls)
	}

	raw, err := sess.State().Get("extracted_relationships")
	if err != nil {
		t.Fatalf("extracted_relationships not persisted: %v", err)
	}
	if _, problem := parseRelationships(raw); problem != "" {
		t.Fatalf("persisted relationships unusable: %s", problem)
	}
}

// TestParseEntitiesFromState pins the state shapes the provider and the
// skip gate both read: the processor's typed slice, the rehydrated generic
// slice, and the error a missing or wrong-shaped value must still produce.
func TestParseEntitiesFromState(t *testing.T) {
	stateErr := errors.New("state unavailable")
	cases := []struct {
		name    string
		state   session.ReadonlyState
		want    int
		wantErr bool
	}{
		{
			name:  "typed empty slice",
			state: &mockState{data: map[string]any{"extracted_entities": []InternalEntity{}}},
		},
		{
			name:  "generic empty slice",
			state: &mockState{data: map[string]any{"extracted_entities": []any{}}},
		},
		{
			name: "typed entities",
			state: &mockState{data: map[string]any{"extracted_entities": []InternalEntity{
				{TempID: "a"}, {TempID: "b"},
			}}},
			want: 2,
		},
		{
			name: "generic entities",
			state: &mockState{data: map[string]any{"extracted_entities": []any{
				map[string]any{"temp_id": "a", "name": "A"},
			}}},
			want: 1,
		},
		{
			name:    "missing key",
			state:   &mockState{data: map[string]any{}},
			wantErr: true,
		},
		{
			name:    "wrong shape",
			state:   &mockState{data: map[string]any{"extracted_entities": "nope"}},
			wantErr: true,
		},
		{
			name:    "state error",
			state:   &mockState{err: stateErr},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entities, err := parseEntitiesFromState(tc.state)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if len(entities) != tc.want {
				t.Fatalf("entities = %d, want %d", len(entities), tc.want)
			}
		})
	}
}

package discoveryjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// TestIncludeRelationshipsDefaultsOn is the regression for the empty
// relationship half of #234. The web UI's "Discover from this document" and
// project actions post only scope + document ids (see
// apps/web-ui/gateway/memory_discovery.go), so a zero-valued bool here silently
// disabled relationship discovery for every UI run. Omitted now means yes;
// an explicit false still opts out.
func TestIncludeRelationshipsDefaultsOn(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "UI document discovery body omits the field",
			body: `{"scope":"documents","document_ids":["5f0d4c4e-6a1e-4e3e-9d1e-1a2b3c4d5e6f"]}`,
			want: true,
		},
		{
			name: "project discovery body omits the field",
			body: `{"scope":"project"}`,
			want: true,
		},
		{
			name: "explicit opt-out is honoured",
			body: `{"scope":"project","include_relationships":false}`,
			want: false,
		},
		{
			name: "explicit opt-in",
			body: `{"scope":"project","include_relationships":true}`,
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var req StartDiscoveryRequest
			if err := json.Unmarshal([]byte(tc.body), &req); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			if got := includeRelationshipsRequested(&req); got != tc.want {
				t.Errorf("includeRelationshipsRequested = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRelationshipDiscoveryGate pins the pipeline gate: the phase runs when the
// job asked for it and there are at least two types to relate.
func TestRelationshipDiscoveryGate(t *testing.T) {
	if !relationshipDiscoveryEnabled(true, 3) {
		t.Error("three types with relationships requested must run the phase")
	}
	if relationshipDiscoveryEnabled(true, 1) {
		t.Error("a single type has nothing to relate")
	}
	if relationshipDiscoveryEnabled(false, 3) {
		t.Error("an explicit opt-out must not run the phase")
	}
}

// TestBuildRelationshipDiscoveryPrompt_IncludesTypeProperties checks that the
// relationship prompt can see the evidence that links types: the table's Guest
// column is what makes "a guest appears in an episode" inferable.
func TestBuildRelationshipDiscoveryPrompt_IncludesTypeProperties(t *testing.T) {
	svc := testService()
	prompt := svc.buildRelationshipDiscoveryPrompt([]DiscoveredType{
		{
			TypeName:    "PodcastEpisode",
			Description: "One row of the episode table",
			Properties: map[string]any{
				"Title": map[string]any{"type": "string"},
				"Guest": map[string]any{"type": "string"},
			},
		},
		{TypeName: "GuestGroup", Description: "A group of recurring guests"},
	}, nil, "Podcast knowledge base")

	for _, want := range []string{"PodcastEpisode", "GuestGroup", "Guest", "Title"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt is missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "properties: , ") {
		t.Error("prompt rendered an empty property list")
	}
}

// scriptedLLM answers the calls before failFrom and errors every call from then
// on, so a test can make one group succeed and the rest fail without depending
// on how many attempts the caller's retry policy allows. testLLM answers every
// call identically; per-group behaviour is what these tests are about.
type scriptedLLM struct {
	responses []string
	failFrom  int
	err       error
	calls     int
	prompts   []string
}

func (m *scriptedLLM) Name() string { return "scripted" }

func (m *scriptedLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, streaming bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		i := m.calls
		m.calls++
		if req != nil {
			for _, c := range req.Contents {
				m.prompts = append(m.prompts, fmt.Sprint(c.Parts))
			}
		}
		if m.err != nil && i >= m.failFrom {
			yield(nil, m.err)
			return
		}
		response := ""
		if i < len(m.responses) {
			response = m.responses[i]
		}
		yield(&model.LLMResponse{Content: genai.NewContentFromText(response, "model")}, nil)
	}
}

// TestRelationshipDiscoveryKeepsPartialGroups pins what a partially failed
// relationship phase returns: the edges the answering groups found, and one
// failure naming the group that did not. The whole phase used to be one call, so
// a truncation lost every edge while the job reported "completed" with zero
// relationships; with groups the same failure must not discard the edges that
// did arrive, and it must be visible rather than swallowed.
func TestRelationshipDiscoveryKeepsPartialGroups(t *testing.T) {
	// 25 types is two groups: 20 and 5 under the per-call cap.
	types := make([]DiscoveredType, 0, 25)
	for i := 0; i < 25; i++ {
		types = append(types, DiscoveredType{TypeName: fmt.Sprintf("Type%02d", i), Properties: map[string]any{"name": map[string]any{"type": "string"}}})
	}
	llm := &scriptedLLM{
		responses: []string{
			`{"discovered_relationships":[{"from_type":"Type00","to_type":"Type21","relationship_name":"related_to","confidence":0.9}]}`,
		},
		failFrom: 1,
		err:      errors.New("model output truncated at the output token limit (max_output_tokens=8192)"),
	}
	svc := &Service{modelFactory: &testModelFactory{model: llm}, log: quietLogger()}

	edges, failures, _, _ := svc.discoverRelationshipEdges(context.Background(), types, "test purpose")

	if len(edges) != 1 || edges[0].SourceType != "Type00" || edges[0].TargetType != "Type21" {
		t.Fatalf("kept edges = %+v, want the edge the first group returned", edges)
	}
	if len(failures) != 1 {
		t.Fatalf("failures = %v, want one", failures)
	}
	if !strings.Contains(failures[0], "group 2/2 (5 types)") {
		t.Errorf("failure does not name the group that failed: %q", failures[0])
	}
	if !strings.Contains(failures[0], "truncated") {
		t.Errorf("failure does not carry the cause: %q", failures[0])
	}
	if llm.calls < 2 {
		t.Fatalf("made %d calls, want at least one per group", llm.calls)
	}
	msg := relationshipIncompleteMessage(failures, 2)
	if !strings.Contains(msg, "1 of 2 groups failed") {
		t.Errorf("warning reads %q, want the loss counted against the group total", msg)
	}
}

// TestDescribeRelationshipFailureKeepsLostOutputAndStorageErrorsApart pins the
// wording the Schema page inherits: a group that did not answer is reported as a
// partial result, while a failed write is not dressed up as lost model output.
func TestDescribeRelationshipFailureKeepsLostOutputAndStorageErrorsApart(t *testing.T) {
	lost := &relationshipPhaseError{msg: "relationship discovery incomplete (1 of 2 groups failed): group 2/2 (5 types): timeout"}
	logMessage, warning := describeRelationshipFailure(lost)
	if logMessage != "relationship discovery incomplete" {
		t.Errorf("log message = %q, want the partial-result wording", logMessage)
	}
	if warning != lost.msg {
		t.Errorf("warning = %q, want the phase error's own message", warning)
	}

	storage := errors.New("insert into kb.discovery_jobs: connection reset")
	logMessage, warning = describeRelationshipFailure(storage)
	if logMessage != "failed to persist discovered relationships" {
		t.Errorf("log message = %q, want the storage wording", logMessage)
	}
	if strings.Contains(warning, "discovery incomplete") {
		t.Errorf("warning = %q, a storage failure must not read as lost discovery output", warning)
	}
	if !strings.Contains(warning, "connection reset") {
		t.Errorf("warning = %q, want the storage cause kept", warning)
	}
}

// TestRelationshipDiscoveryReportsEveryGroupFailing pins the reported symptom
// itself: when no group answers, the phase returns the zero relationship count
// *and* a failure, so the caller can record a warning instead of completing as a
// clean run with no relationships.
func TestRelationshipDiscoveryReportsEveryGroupFailing(t *testing.T) {
	types := []DiscoveredType{{TypeName: "A"}, {TypeName: "B"}}
	llm := &scriptedLLM{err: errors.New("provider unavailable")}
	svc := &Service{modelFactory: &testModelFactory{model: llm}, log: quietLogger()}

	edges, failures, _, _ := svc.discoverRelationshipEdges(context.Background(), types, "test purpose")

	if len(edges) != 0 {
		t.Fatalf("edges = %+v, want none", edges)
	}
	if len(failures) != 1 || !strings.Contains(failures[0], "group 1/1") {
		t.Fatalf("failures = %v, want the single group named", failures)
	}
}

// TestRelationshipPromptOffersEveryTypeAsAnEndpoint pins the cross-group half of
// chunking: each call details only its own group's properties, but must still
// name every other type, or an edge whose endpoints land in different groups can
// never be proposed. For 77 types the within-group pairs are a quarter of all
// pairs, so losing the rest is not a rounding error.
func TestRelationshipPromptOffersEveryTypeAsAnEndpoint(t *testing.T) {
	types := make([]DiscoveredType, 0, 25)
	for i := 0; i < 25; i++ {
		types = append(types, DiscoveredType{TypeName: fmt.Sprintf("Type%02d", i)})
	}
	first := chunkTypes(types, discoveryRelationshipTypesPerCall)[0]
	known := make([]string, 0, len(types))
	for _, t := range types {
		known = append(known, t.TypeName)
	}
	svc := &Service{log: quietLogger()}

	prompt := svc.buildRelationshipDiscoveryPrompt(first, known, "test purpose")

	// Type24 is in the second group: not detailed here, but it must still be a
	// legal endpoint.
	if !strings.Contains(prompt, "Type24") {
		t.Fatalf("prompt for group 1 does not name a type from group 2:\n%s", prompt)
	}
	if !strings.Contains(prompt, "valid endpoints") {
		t.Errorf("prompt does not mark the other types as valid endpoints")
	}
	// The detailed group's own properties still appear; the other group's do not
	// (they would spend the budget on evidence this call cannot use).
	if !strings.Contains(prompt, "Type00") {
		t.Fatalf("prompt dropped its own group's type")
	}
}

// TestMergeDiscoveredRelationshipsDropsRepeatedTriples pins the dedupe key: two
// groups can each propose the same edge, and the same pair can carry different
// relationship names, which are distinct edges.
func TestMergeDiscoveredRelationshipsDropsRepeatedTriples(t *testing.T) {
	seen := make(map[string]struct{})
	got := mergeDiscoveredRelationships(nil, seen, []DiscoveredRelationship{
		{SourceType: "A", TargetType: "B", RelationType: "part_of"},
		{SourceType: "a", TargetType: "b", RelationType: "PART_OF"},
		{SourceType: "A", TargetType: "B", RelationType: "related_to"},
	})
	if len(got) != 2 {
		t.Fatalf("merged to %d edges, want 2 (one per distinct name)", len(got))
	}
}

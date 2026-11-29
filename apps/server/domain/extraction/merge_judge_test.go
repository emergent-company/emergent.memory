package extraction

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

func mergeJudgeTestRequest() graph.MergeJudgeRequest {
	return graph.MergeJudgeRequest{
		ProjectID:       uuid.New(),
		SimilarityScore: 0.94,
		Source: graph.MergeJudgeCandidate{
			CanonicalID: uuid.New(),
			Type:        "Decision",
			Name:        "Use Postgres",
			Description: "The database is Postgres",
			Properties: map[string]any{
				"description": "The database is Postgres",
				"_sources":    []any{"internal"},
				"status":      "accepted",
			},
		},
		Target: graph.MergeJudgeCandidate{
			CanonicalID: uuid.New(),
			Type:        "Decision",
			Name:        "Adopt Postgres",
			Description: "Decision to adopt Postgres as the datastore",
			Properties:  map[string]any{"status": "accepted"},
		},
	}
}

// TestMergeJudgeParsesConfidentVerdict pins the happy path: the generative
// client answers the closed JSON question and the model name is recorded for
// the merge audit.
func TestMergeJudgeParsesConfidentVerdict(t *testing.T) {
	j := NewMergeJudge(
		&reconcileTestModelFactory{llm: &reconcileTestLLM{response: `{"same_entity":true,"confidence":0.92,"preferred_version":"source"}`}},
		&reconcileTestResolver{model: "test/decision-model"},
		slog.Default(),
	)

	got, err := j.JudgeSameEntity(context.Background(), mergeJudgeTestRequest())
	if err != nil {
		t.Fatalf("JudgeSameEntity: %v", err)
	}
	if !got.SameEntity {
		t.Fatal("same_entity = false, want true")
	}
	if got.Confidence != 0.92 {
		t.Fatalf("confidence = %v, want 0.92", got.Confidence)
	}
	if got.PreferredVersion != "source" {
		t.Fatalf("preferred_version = %q, want source", got.PreferredVersion)
	}
	if got.Model != "test/decision-model" {
		t.Fatalf("model = %q, want test/decision-model", got.Model)
	}
}

// TestMergeJudgeAcceptsFencedJSON pins tolerance for the most common real
// model formatting mistake (a markdown code fence) without loosening the
// schema validation below.
func TestMergeJudgeAcceptsFencedJSON(t *testing.T) {
	got, err := parseMergeJudgeResponse("```json\n{\"same_entity\":false,\"confidence\":0.71,\"preferred_version\":\"unknown\"}\n```")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.SameEntity {
		t.Fatal("same_entity = true, want false")
	}
	if got.PreferredVersion != "" {
		t.Fatalf("preferred_version = %q, want empty for a distinct verdict", got.PreferredVersion)
	}
}

// TestMergeJudgeRejectsMalformedAnswers pins fail-closed parsing: anything
// ambiguous is an error, so the caller leaves the pair for review rather than
// acting on a guessed verdict.
func TestMergeJudgeRejectsMalformedAnswers(t *testing.T) {
	cases := map[string]string{
		"not json":            `same entity probably`,
		"missing same_entity": `{"confidence":0.9}`,
		"missing confidence":  `{"same_entity":true}`,
		"confidence too high": `{"same_entity":true,"confidence":1.2}`,
		"confidence negative": `{"same_entity":true,"confidence":-0.1}`,
		"bad preference":      `{"same_entity":true,"confidence":0.9,"preferred_version":"newest"}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := parseMergeJudgeResponse(raw); err == nil {
				t.Fatalf("expected %q to be rejected", raw)
			}
		})
	}
}

// TestMergeJudgeDropsContradictoryPreference pins that a "different entity"
// answer cannot smuggle in a source-wins preference.
func TestMergeJudgeDropsContradictoryPreference(t *testing.T) {
	got, err := parseMergeJudgeResponse(`{"same_entity":false,"confidence":0.9,"preferred_version":"source"}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.PreferredVersion != "" {
		t.Fatalf("preferred_version = %q, want empty", got.PreferredVersion)
	}
}

// TestMergeJudgePropagatesProviderErrors pins that a resolution or model
// failure reaches the graph service, which then leaves the pair for review.
func TestMergeJudgePropagatesProviderErrors(t *testing.T) {
	t.Run("no model", func(t *testing.T) {
		j := NewMergeJudge(
			&reconcileTestModelFactory{llm: &reconcileTestLLM{response: `{}`}},
			&reconcileTestResolver{},
			slog.Default(),
		)
		if _, err := j.JudgeSameEntity(context.Background(), mergeJudgeTestRequest()); err == nil {
			t.Fatal("expected missing generative model to error")
		}
	})

	t.Run("resolver error", func(t *testing.T) {
		j := NewMergeJudge(
			&reconcileTestModelFactory{llm: &reconcileTestLLM{response: `{}`}},
			&reconcileTestResolver{err: errors.New("no credential")},
			slog.Default(),
		)
		if _, err := j.JudgeSameEntity(context.Background(), mergeJudgeTestRequest()); err == nil {
			t.Fatal("expected resolver error to propagate")
		}
	})

	t.Run("model error", func(t *testing.T) {
		j := NewMergeJudge(
			&reconcileTestModelFactory{llm: &reconcileTestLLM{err: errors.New("boom")}},
			&reconcileTestResolver{model: "test/model"},
			slog.Default(),
		)
		if _, err := j.JudgeSameEntity(context.Background(), mergeJudgeTestRequest()); err == nil {
			t.Fatal("expected model error to propagate")
		}
	})

	t.Run("nil dependencies", func(t *testing.T) {
		j := NewMergeJudge(nil, nil, slog.Default())
		if _, err := j.JudgeSameEntity(context.Background(), mergeJudgeTestRequest()); err == nil {
			t.Fatal("expected an unconfigured judge to error")
		}
	})
}

// TestMergeJudgePromptIsDeterministicAndLeakFree pins the prompt contract:
// both sides' distinguishing facts are present, internal provenance is not,
// and the JSON answer schema is stated.
func TestMergeJudgePromptIsDeterministicAndLeakFree(t *testing.T) {
	req := mergeJudgeTestRequest()
	first := buildMergeJudgePrompt(req)
	second := buildMergeJudgePrompt(req)
	if first != second {
		t.Fatal("prompt is not deterministic")
	}
	for _, want := range []string{
		"Use Postgres",
		"Adopt Postgres",
		`"same_entity": true`,
		`"preferred_version": "unknown"`,
		"0.9400",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prompt missing %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, "_sources") {
		t.Fatal("prompt leaked internal provenance properties")
	}
}

// TestMergeJudgeCandidateIsFlattened pins the graph-side projection the prompt
// is built from: names/status/description are lifted, provenance is dropped.
func TestMergeJudgeCandidateIsFlattened(t *testing.T) {
	// The projection itself lives in graph; this test covers the extraction
	// prompt side's handling of a candidate whose Description was supplied.
	side := mergeJudgePromptSideFrom(mergeJudgeTestRequest().Source)
	if side.Name != "Use Postgres" || side.Type != "Decision" || side.Status != "" {
		t.Fatalf("unexpected side: %+v", side)
	}
	if side.Description != "The database is Postgres" {
		t.Fatalf("description = %q", side.Description)
	}
	if _, ok := side.Properties["description"]; ok {
		t.Fatal("description should be carried separately, not duplicated in properties")
	}
}

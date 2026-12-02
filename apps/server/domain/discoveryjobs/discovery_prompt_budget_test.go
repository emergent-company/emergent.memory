package discoveryjobs

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
)

// thinkingLLM records every thinking toggle the service applies to it.
type thinkingLLM struct {
	testLLM
	toggles []*bool
}

func (m *thinkingLLM) SetEnableThinking(v *bool) { m.toggles = append(m.toggles, v) }

// TestCompleteWithLLMDisablesThinking pins the fix for truncated discovery
// responses: on a reasoning model the chain-of-thought is returned as content
// and consumes the whole output budget, so the JSON array is cut off mid-entry.
// The request carries no tools, which is the only case the provider layer
// disables thinking for, so discovery must opt out explicitly.
func TestCompleteWithLLMDisablesThinking(t *testing.T) {
	m := &thinkingLLM{testLLM: testLLM{response: `{"discovered_types":[]}`}}
	svc := &Service{
		modelFactory: &testModelFactory{model: m},
		log:          quietLogger(),
	}

	if _, err := svc.completeWithLLM(context.Background(), "prompt"); err != nil {
		t.Fatalf("completeWithLLM: %v", err)
	}
	if len(m.toggles) != 1 {
		t.Fatalf("thinking toggle applied %d times, want 1", len(m.toggles))
	}
	if got := m.toggles[0]; got == nil || *got {
		t.Fatalf("thinking must be disabled (false), got %v", got)
	}
}

// TestDisableThinkingIgnoresModelsWithoutToggle proves the type assertion is
// optional: a model that cannot suppress reasoning is used unchanged.
func TestDisableThinkingIgnoresModelsWithoutToggle(t *testing.T) {
	svc := &Service{
		modelFactory: &testModelFactory{model: &testLLM{response: `{"discovered_types":[]}`}},
		log:          quietLogger(),
	}
	if _, err := svc.completeWithLLM(context.Background(), "prompt"); err != nil {
		t.Fatalf("completeWithLLM: %v", err)
	}
}

// TestTypeDiscoveryPromptKeepsExampleInstances pins the coupling the apply gate
// depends on: gateApplyTypes declines a type whose stored frequency is below 1,
// and the frequency is the number of example instances the model quoted. Asking
// for two or three examples per type is therefore the grounding evidence for the
// hallucination gate, not decoration — dropping it would make every type look
// ungrounded.
func TestTypeDiscoveryPromptKeepsExampleInstances(t *testing.T) {
	svc := &Service{log: quietLogger()}
	prompt := svc.buildTypeDiscoveryPrompt(nil, "test purpose", 10, nil, nil)
	for _, want := range []string{"- example_instances: 2-3", `"example_instances": [...]`} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt no longer requests example instances (%q)", want)
		}
	}
	if strings.Contains(prompt, "occurrences") {
		t.Fatalf("prompt still asks for an occurrence estimate, which discovery discards")
	}
	if !strings.Contains(prompt, "no analysis, no prose") {
		t.Fatalf("prompt does not forbid reasoning prose")
	}
}

// TestTypeDiscoveryPromptTruncatesOversizeBatch proves the input budget holds
// when the documents are much larger than the model's input limit. It also
// proves the head and tail of a truncated document both survive, so a document
// still contributes its opening and its conclusions.
func TestTypeDiscoveryPromptTruncatesOversizeBatch(t *testing.T) {
	svc := &Service{log: quietLogger(), maxInputChars: 9000}
	doc := func(name string) DocumentContent {
		return DocumentContent{
			ID:       uuid.New(),
			Filename: name,
			Content:  "HEAD-" + name + strings.Repeat("x", 5000) + "-TAIL-" + name,
		}
	}
	docs := []DocumentContent{doc("a.md"), doc("b.md")}

	prompt := svc.buildTypeDiscoveryPrompt(docs, "test purpose", 10, nil, nil)

	for _, want := range []string{"=== a.md ===", "=== b.md ===", "characters omitted", "HEAD-a.md", "TAIL-b.md"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
	// The 9000-character budget covers the whole prompt, so the two document
	// bodies share what the instructions leave over. Untruncated bodies would
	// add 10,000 characters on their own.
	if len(prompt) > 9000 {
		t.Fatalf("prompt is %d characters against a 9000-character budget", len(prompt))
	}
	if got := strings.Count(prompt, "x"); got > 9000 {
		t.Fatalf("document bodies carried %d characters", got)
	}
}

// TestTypeDiscoveryPromptKeepsShortDocumentsWhole proves ordinary documents
// (the corpus average is ~15.7k characters) are not truncated.
func TestTypeDiscoveryPromptKeepsShortDocumentsWhole(t *testing.T) {
	svc := &Service{log: quietLogger()}
	body := strings.Repeat("y", 3000)
	docs := []DocumentContent{{ID: uuid.New(), Filename: "small.md", Content: body}}

	prompt := svc.buildTypeDiscoveryPrompt(docs, "test purpose", 10, nil, nil)
	if strings.Contains(prompt, "characters omitted") {
		t.Fatalf("a 3000-character document was truncated")
	}
	if !strings.Contains(prompt, body) {
		t.Fatalf("document body is missing from the prompt")
	}
}

func TestDocumentCharBudget(t *testing.T) {
	// fixed is the prompt's non-document spend: instructions plus the context
	// sections. The budget covers the whole prompt, so it is subtracted first.
	cases := []struct {
		name  string
		svc   *Service
		docs  int
		fixed int
		want  int
		label string
	}{
		{"default single document", &Service{}, 1, 0, discoveryMaxDocumentChars, "one document is capped"},
		{"default two documents", &Service{}, 2, 0, discoveryMaxDocumentChars, "still capped"},
		{"default five documents", &Service{}, 5, 0, DefaultDiscoveryMaxInputChars / 5, "split evenly"},
		{"override five documents", &Service{maxInputChars: 50_000}, 5, 0, 10_000, "env override honoured"},
		{"no documents", &Service{}, 0, 0, DefaultDiscoveryMaxInputChars, "no batch uses the whole budget"},
		{"fixed context is subtracted", &Service{maxInputChars: 60_000}, 2, 20_000, 20_000, "context sections spend the budget too"},
		{"context over budget is floored", &Service{maxInputChars: 10_000}, 2, 50_000, discoveryMinDocumentChars, "a floor, not a one-character document"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.svc.documentCharBudget(tc.docs, tc.fixed); got != tc.want {
				t.Fatalf("documentCharBudget(%d, %d) = %d, want %d (%s)", tc.docs, tc.fixed, got, tc.want, tc.label)
			}
		})
	}
}

// TestTypeDiscoveryPromptBudgetCoversContextSections pins that a large
// existing-types list eats into the document budget instead of pushing the whole
// prompt past the model's window. A project with a few hundred registered types
// is the realistic case: the prompt is assembled from the registry, not just
// from documents.
func TestTypeDiscoveryPromptBudgetCoversContextSections(t *testing.T) {
	svc := &Service{log: quietLogger(), maxInputChars: 20_000}
	existing := make([]ExistingType, 0, 200)
	for i := 0; i < 200; i++ {
		existing = append(existing, ExistingType{Name: fmt.Sprintf("RegisteredType%03d", i), Parent: "Thing", Description: "A registered type with a description of realistic length."})
	}
	doc := DocumentContent{ID: uuid.New(), Filename: "big.md", Content: strings.Repeat("z", 200_000)}

	prompt := svc.buildTypeDiscoveryPrompt([]DocumentContent{doc}, "test purpose", 10, existing, nil)

	// The context section alone is ~20k characters here, so the document body
	// must be cut to the floor rather than spend the whole 20k itself.
	if got := strings.Count(prompt, "z"); got >= 2000 {
		t.Fatalf("document body kept %d characters despite a 20000-character total budget", got)
	}
	if !strings.Contains(prompt, "RegisteredType199") {
		t.Fatalf("the existing-types section was dropped from the prompt")
	}
	// The floor is what binds here — a context section that alone fills the
	// budget is a configuration error the run reports rather than hides by
	// sending a one-character document — so the whole prompt may exceed the
	// budget, but only by that floor and the per-document filename chrome. The
	// assertion is on the assembled prompt, not on one section: trimming the
	// documents while letting the context section through is the failure mode.
	shell := len(fmt.Sprintf(discoveryTypePromptTemplate, "test purpose", svc.effectiveTypeBudget(10), "", "", ""))
	fixed := shell + len(buildExistingTypesSection(existing))
	if limit := fixed + discoveryMinDocumentChars + 64; len(prompt) > limit {
		t.Fatalf("assembled prompt is %d characters, over the %d-character floor allowance", len(prompt), limit)
	}
}

// TestTypeDiscoveryPromptBudgetAppliesToTheWholePrompt is the companion case
// where the context leaves room: the assembled prompt — instructions, context
// sections and documents together — must fit the configured budget, not just the
// document portion of it.
func TestTypeDiscoveryPromptBudgetAppliesToTheWholePrompt(t *testing.T) {
	svc := &Service{log: quietLogger(), maxInputChars: 20_000}
	existing := []ExistingType{{Name: "Organization", Description: "A company."}}
	docs := make([]DocumentContent, 0, 5)
	for i := 0; i < 5; i++ {
		docs = append(docs, DocumentContent{
			ID:       uuid.New(),
			Filename: fmt.Sprintf("doc-%d.md", i),
			Content:  strings.Repeat("y", 50_000),
		})
	}

	prompt := svc.buildTypeDiscoveryPrompt(docs, "test purpose", 10, existing, nil)

	// Five per-document filename markers and their newlines are the only text
	// the budget does not account for.
	if limit := svc.maxInputChars + 256; len(prompt) > limit {
		t.Fatalf("assembled prompt is %d characters, over the %d-character budget", len(prompt), limit)
	}
	if !strings.Contains(prompt, "doc-4.md") {
		t.Fatalf("the last document was dropped instead of truncated")
	}
}

// TestTruncateForPromptIsRuneSafe proves a cut never splits a multi-byte
// character: the corpus is Norwegian, so cutting mid-rune would produce
// invalid UTF-8 in the prompt.
func TestTruncateForPromptIsRuneSafe(t *testing.T) {
	content := strings.Repeat("æ", 600) + strings.Repeat("ø", 600)
	for _, budget := range []int{41, 101, 200, 501, 1001} {
		got := truncateForPrompt(content, budget)
		if !utf8.ValidString(got) {
			t.Fatalf("budget %d produced invalid UTF-8", budget)
		}
		if len(got) > budget {
			t.Fatalf("budget %d produced %d bytes", budget, len(got))
		}
	}
}

// TestChunkTypesBoundsRelationshipCalls pins the relationship-discovery fix:
// the answer's size grows with the type count, so a 77-type run (a real one)
// must become several bounded calls instead of one call that overflows the
// output budget and yields no relationships at all.
func TestChunkTypesBoundsRelationshipCalls(t *testing.T) {
	types := make([]DiscoveredType, 77)
	for i := range types {
		types[i] = DiscoveredType{TypeName: fmt.Sprintf("Type%02d", i)}
	}

	groups := chunkTypes(types, discoveryRelationshipTypesPerCall)

	if want := 4; len(groups) != want {
		t.Fatalf("77 types became %d groups, want %d", len(groups), want)
	}
	seen := make(map[string]bool, len(types))
	for i, group := range groups {
		if len(group) > discoveryRelationshipTypesPerCall {
			t.Fatalf("group %d carries %d types, cap is %d", i, len(group), discoveryRelationshipTypesPerCall)
		}
		if len(group) == 0 {
			t.Fatalf("group %d is empty", i)
		}
		for _, ty := range group {
			if seen[ty.TypeName] {
				t.Fatalf("type %q appears in more than one group", ty.TypeName)
			}
			seen[ty.TypeName] = true
		}
	}
	if len(seen) != len(types) {
		t.Fatalf("groups cover %d types, want %d", len(seen), len(types))
	}
}

func TestChunkTypesHandlesEdges(t *testing.T) {
	if got := chunkTypes(nil, 20); len(got) != 0 {
		t.Fatalf("nil slice produced %d groups", len(got))
	}
	if got := chunkTypes([]DiscoveredType{{TypeName: "A"}}, 20); len(got) != 1 || len(got[0]) != 1 {
		t.Fatalf("one type produced %d groups", len(got))
	}
	if got := chunkTypes([]DiscoveredType{{TypeName: "A"}}, 0); len(got) != 1 {
		t.Fatalf("a non-positive size must still bound progress, got %d groups", len(got))
	}
}

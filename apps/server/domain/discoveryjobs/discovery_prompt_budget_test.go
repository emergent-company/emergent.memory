package discoveryjobs

import (
	"context"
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
	if !strings.Contains(prompt, "occurrences") {
		t.Fatalf("prompt dropped the occurrence estimate")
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
	svc := &Service{log: quietLogger(), maxInputChars: 2000}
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
	// Two documents share a 2000-character budget, so the bodies together stay
	// near it; the rest of the prompt is instructions and headings. Untruncated
	// bodies would add 10,000 characters and push the prompt past 5000.
	if len(prompt) > 5000 {
		t.Fatalf("prompt is %d characters, budget was 2000 for the document bodies", len(prompt))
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
	cases := []struct {
		name  string
		svc   *Service
		docs  int
		want  int
		label string
	}{
		{"default single document", &Service{}, 1, discoveryMaxDocumentChars, "one document is capped"},
		{"default two documents", &Service{}, 2, discoveryMaxDocumentChars, "still capped"},
		{"default five documents", &Service{}, 5, DefaultDiscoveryMaxInputChars / 5, "split evenly"},
		{"override five documents", &Service{maxInputChars: 50_000}, 5, 10_000, "env override honoured"},
		{"no documents", &Service{}, 0, DefaultDiscoveryMaxInputChars, "no batch uses the whole budget"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.svc.documentCharBudget(tc.docs); got != tc.want {
				t.Fatalf("documentCharBudget(%d) = %d, want %d (%s)", tc.docs, got, tc.want, tc.label)
			}
		})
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

package discoveryjobs

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// stubOutputLimits is a test adk.ModelLimitResolver with a fixed output limit.
type stubOutputLimits struct {
	output int
	err    error
}

func (s stubOutputLimits) GetInputLimit(context.Context) (int, error) { return 0, nil }
func (s stubOutputLimits) GetOutputLimit(context.Context) (int, error) {
	return s.output, s.err
}

var _ adk.ModelLimitResolver = stubOutputLimits{}

// captureRequestLLM records every request it receives and answers with a
// scripted reply.
type captureRequestLLM struct {
	text      string
	finish    genai.FinishReason
	maxTokens []int32
}

func (m *captureRequestLLM) Name() string { return "capture" }

func (m *captureRequestLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, streaming bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		var maxOut int32
		if req != nil && req.Config != nil {
			maxOut = req.Config.MaxOutputTokens
		}
		m.maxTokens = append(m.maxTokens, maxOut)
		resp := &model.LLMResponse{Content: genai.NewContentFromText(m.text, "model")}
		if m.finish != "" {
			resp.FinishReason = m.finish
		}
		yield(resp, nil)
	}
}

func TestDiscoveryTuningEnv(t *testing.T) {
	t.Setenv("DISCOVERY_BATCH_SIZE", "")
	if got := batchSizeFromEnv(); got != DefaultDiscoveryBatchSize {
		t.Fatalf("default batch size = %d, want %d", got, DefaultDiscoveryBatchSize)
	}
	t.Setenv("DISCOVERY_BATCH_SIZE", "12")
	if got := batchSizeFromEnv(); got != 12 {
		t.Fatalf("env batch size = %d, want 12", got)
	}
	for _, bad := range []string{"not-a-number", "0", "-3", "51"} {
		t.Setenv("DISCOVERY_BATCH_SIZE", bad)
		if got := batchSizeFromEnv(); got != DefaultDiscoveryBatchSize {
			t.Fatalf("invalid batch size %q = %d, want default", bad, got)
		}
	}

	t.Setenv("DISCOVERY_MAX_TYPES", "")
	if got := maxTypesFromEnv(); got != discoveryDefaultMaxTypes {
		t.Fatalf("default max types = %d, want %d", got, discoveryDefaultMaxTypes)
	}
	t.Setenv("DISCOVERY_MAX_TYPES", "7")
	if got := maxTypesFromEnv(); got != 7 {
		t.Fatalf("env max types = %d, want 7", got)
	}
	for _, bad := range []string{"not-a-number", "0", "-2"} {
		t.Setenv("DISCOVERY_MAX_TYPES", bad)
		if got := maxTypesFromEnv(); got != discoveryDefaultMaxTypes {
			t.Fatalf("invalid max types %q = %d, want default", bad, got)
		}
	}
}

func TestServiceTuningFallbacksAndReducedBudget(t *testing.T) {
	empty := &Service{}
	if got := empty.batchSize(); got != DefaultDiscoveryBatchSize {
		t.Fatalf("zero Service batchSize = %d, want %d", got, DefaultDiscoveryBatchSize)
	}
	if got := empty.defaultTypeBudget(); got != discoveryDefaultMaxTypes {
		t.Fatalf("zero Service defaultTypeBudget = %d, want %d", got, discoveryDefaultMaxTypes)
	}

	svc := &Service{defaultBatchSize: 9, maxTypes: 30}
	if got := svc.batchSize(); got != 9 {
		t.Fatalf("configured batchSize = %d, want 9", got)
	}
	if got := svc.effectiveTypeBudget(0); got != 30 {
		t.Fatalf("effectiveTypeBudget(0) = %d, want 30", got)
	}
	if got := svc.effectiveTypeBudget(4); got != 4 {
		t.Fatalf("explicit type budget = %d, want 4", got)
	}
	if got := svc.reducedTypeBudget(30); got != discoveryReducedMaxTypes {
		t.Fatalf("reduced budget = %d, want %d", got, discoveryReducedMaxTypes)
	}
	// DISCOVERY_MAX_TYPES below the reduced constant must not increase the ask.
	small := &Service{maxTypes: 3}
	if got := small.reducedTypeBudget(small.defaultTypeBudget()); got != 3 {
		t.Fatalf("reduced budget below constant = %d, want 3", got)
	}
}

func TestConfiguredTypeBudgetReachesPrompt(t *testing.T) {
	llm := &sequenceLLM{responses: []seqResponse{{text: completeAnswer}}}
	svc := newBatchTestService(llm)
	svc.maxTypes = 7

	if _, err := svc.discoverBatchTypes(context.Background(), testDocs(1), 1, "purpose", 0, nil); err != nil {
		t.Fatalf("discoverBatchTypes: %v", err)
	}
	if len(llm.prompts) != 1 {
		t.Fatalf("prompts = %d, want 1", len(llm.prompts))
	}
	if !strings.Contains(llm.prompts[0], "up to 7 important entity types") {
		t.Fatalf("prompt should ask for the configured budget:\n%s", llm.prompts[0])
	}
}

func TestCompleteWithLLM_OutputBudgetFromModelLimit(t *testing.T) {
	cases := []struct {
		name     string
		resolver adk.ModelLimitResolver
		want     int32
	}{
		{"resolved limit", stubOutputLimits{output: 16384}, 16384},
		{"no resolver", nil, discoveryMaxOutputTokens},
		{"zero limit", stubOutputLimits{output: 0}, discoveryMaxOutputTokens},
		{"resolver error", stubOutputLimits{err: errors.New("lookup failed")}, discoveryMaxOutputTokens},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			llm := &captureRequestLLM{text: completeAnswer}
			svc := &Service{
				modelFactory:       &testModelFactory{model: llm},
				modelLimitResolver: tc.resolver,
				log:                slog.Default(),
				llmRetryBackoff:    []time.Duration{0, 0, 0},
			}
			if _, err := svc.completeWithLLM(context.Background(), "prompt"); err != nil {
				t.Fatalf("completeWithLLM: %v", err)
			}
			if len(llm.maxTokens) != 1 {
				t.Fatalf("model calls = %d, want 1", len(llm.maxTokens))
			}
			if got := llm.maxTokens[0]; got != tc.want {
				t.Fatalf("MaxOutputTokens = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCompleteWithLLM_TruncationNamesResolvedBudget(t *testing.T) {
	llm := &captureRequestLLM{text: truncatedPartial, finish: genai.FinishReasonMaxTokens}
	svc := &Service{
		modelFactory:       &testModelFactory{model: llm},
		modelLimitResolver: stubOutputLimits{output: 32768},
		log:                slog.Default(),
		llmRetryBackoff:    []time.Duration{0, 0, 0},
	}
	_, err := svc.completeWithLLM(context.Background(), "prompt")
	if !errors.Is(err, ErrOutputTruncated) {
		t.Fatalf("error = %v, want ErrOutputTruncated", err)
	}
	if !strings.Contains(err.Error(), "max_output_tokens=32768") {
		t.Fatalf("error = %v, want resolved max_output_tokens", err)
	}
}

func TestDiscoverBatchTypes_CountsTruncatedCallsAndLostTypes(t *testing.T) {
	// The model emits one complete type and cuts off mid-way through the second.
	// Repair keeps Person and drops the incomplete Place entry: one truncated
	// call, one type lost.
	raw := `{"discovered_types":[{"type_name":"Person","description":"A person","confidence":0.9},{"type_name":"Place","description":"A pla`
	llm := &sequenceLLM{responses: []seqResponse{
		{text: raw, finish: genai.FinishReasonMaxTokens},
	}}
	svc := newBatchTestService(llm)
	stats := &discoveryTruncationStats{}

	groups, err := svc.discoverBatchTypesObserved(context.Background(), testDocs(1), 4, "purpose", 0, nil, stats)
	if err != nil {
		t.Fatalf("discoverBatchTypesObserved: %v", err)
	}
	if types := allGroupTypes(groups); len(types) != 1 || types[0].TypeName != "Person" {
		t.Fatalf("types = %+v, want recovered Person", types)
	}
	if stats.TruncatedCalls != 1 {
		t.Fatalf("TruncatedCalls = %d, want 1", stats.TruncatedCalls)
	}
	if stats.TypesLostToRepair != 1 {
		t.Fatalf("TypesLostToRepair = %d, want 1", stats.TypesLostToRepair)
	}
	progress := stats.progressJSON()
	if progress == nil {
		t.Fatal("progressJSON returned nil for a truncated run")
	}
	if progress["truncated_calls"] != 1 || progress["types_lost_to_repair"] != 1 {
		t.Fatalf("progress totals = %#v", progress)
	}
	batches, ok := progress["batches"].(JSONArray)
	if !ok || len(batches) != 1 {
		t.Fatalf("progress batches = %#v, want one batch entry", progress["batches"])
	}
	entry, ok := batches[0].(JSONMap)
	if !ok {
		t.Fatalf("batch entry type = %T, want JSONMap", batches[0])
	}
	if entry["batch"] != 4 || entry["truncated_calls"] != 1 || entry["types_lost_to_repair"] != 1 {
		t.Fatalf("batch entry = %#v", entry)
	}
}

func TestDiscoverBatchTypes_SplitTruncationCountedOnce(t *testing.T) {
	llm := &sequenceLLM{responses: []seqResponse{
		{text: truncatedPartial, finish: genai.FinishReasonMaxTokens},
		{text: completeAnswer},
		{text: completeAnswer},
	}}
	svc := newBatchTestService(llm)
	stats := &discoveryTruncationStats{}

	groups, err := svc.discoverBatchTypesObserved(context.Background(), testDocs(2), 1, "purpose", 0, nil, stats)
	if err != nil {
		t.Fatalf("discoverBatchTypesObserved: %v", err)
	}
	if len(allGroupTypes(groups)) != 2 {
		t.Fatalf("types = %d, want 2", len(allGroupTypes(groups)))
	}
	if stats.TruncatedCalls != 1 || stats.TypesLostToRepair != 1 {
		t.Fatalf("stats = %+v, want 1 truncated call and 1 lost type", stats)
	}
}

func TestDiscoveryStatsEmptyOmitsProgress(t *testing.T) {
	stats := &discoveryTruncationStats{}
	if stats.hasTruncations() {
		t.Fatal("empty stats reported truncations")
	}
	if got := stats.progressJSON(); got != nil {
		t.Fatalf("empty stats progress = %#v, want nil", got)
	}
	var nilStats *discoveryTruncationStats
	nilStats.record(1, 2, 0)
	if nilStats.hasTruncations() {
		t.Fatal("nil stats reported truncations")
	}
}

func TestDiscoveryRunContextCarriesProjectAndOrg(t *testing.T) {
	projectID := uuid.New()
	orgID := uuid.New()
	ctx := discoveryRunContext(projectID, orgID)
	if got := auth.ProjectIDFromContext(ctx); got != projectID.String() {
		t.Fatalf("project id in context = %q, want %q", got, projectID.String())
	}
	if got := auth.OrgIDFromContext(ctx); got != orgID.String() {
		t.Fatalf("org id in context = %q, want %q", got, orgID.String())
	}
}

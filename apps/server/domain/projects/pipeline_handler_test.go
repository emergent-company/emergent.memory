package projects

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/pipeline"
)

func TestResolvePipelineEmptyFallsBackToPreset(t *testing.T) {
	p, customized, err := resolvePipeline(pipeline.ModeSuggest, nil)
	if err != nil {
		t.Fatalf("resolvePipeline: %v", err)
	}
	if !p.Equal(pipeline.DefaultPolicy(pipeline.ModeSuggest)) {
		t.Fatal("empty policy should resolve to the suggest preset")
	}
	if customized {
		t.Fatal("empty policy must not be customized")
	}
}

func TestResolvePipelinePresetNotCustomized(t *testing.T) {
	auto := pipeline.DefaultPolicy(pipeline.ModeAuto)
	p, customized, err := resolvePipeline(pipeline.ModeAuto, auto.Marshal())
	if err != nil {
		t.Fatalf("resolvePipeline: %v", err)
	}
	if !p.Equal(auto) {
		t.Fatal("stored auto preset should resolve verbatim")
	}
	if customized {
		t.Fatal("preset-equal policy must not be customized")
	}
}

func TestResolvePipelineCustomized(t *testing.T) {
	auto := pipeline.DefaultPolicy(pipeline.ModeAuto)
	auto.Discovery.DebounceHours = 1
	p, customized, err := resolvePipeline(pipeline.ModeAuto, auto.Marshal())
	if err != nil {
		t.Fatalf("resolvePipeline: %v", err)
	}
	if !p.Equal(auto) {
		t.Fatal("customized policy should resolve verbatim")
	}
	if !customized {
		t.Fatal("modified policy must be flagged customized")
	}
}

func TestResolvePipelineRejectsInvalidStoredPolicy(t *testing.T) {
	_, _, err := resolvePipeline(pipeline.ModeSuggest, json.RawMessage(`{"merge":{"policy":"nuke"}}`))
	if err == nil {
		t.Fatal("expected invalid stored policy to error")
	}
}

func strPtr(s string) *string { return &s }

func rawPtr(b []byte) *json.RawMessage { r := json.RawMessage(b); return &r }

func TestApplyPipelineUpdateModeOnlyResetsPolicy(t *testing.T) {
	p := &Project{PipelineMode: pipeline.ModeSuggest, PipelinePolicy: pipeline.DefaultPolicy(pipeline.ModeSuggest).Marshal()}
	err := applyPipelineUpdate(p, UpdateProjectRequest{PipelineMode: strPtr(pipeline.ModeAuto)})
	if err != nil {
		t.Fatalf("applyPipelineUpdate: %v", err)
	}
	if p.PipelineMode != pipeline.ModeAuto {
		t.Fatalf("mode = %q, want auto", p.PipelineMode)
	}
	got, _, err := resolvePipeline(p.PipelineMode, p.PipelinePolicy)
	if err != nil {
		t.Fatalf("resolvePipeline: %v", err)
	}
	if !got.Equal(pipeline.DefaultPolicy(pipeline.ModeAuto)) {
		t.Fatal("mode-only update must reset policy to the auto preset")
	}
}

func TestApplyPipelineUpdatePolicyWinsOverMode(t *testing.T) {
	p := &Project{PipelineMode: pipeline.ModeSuggest, PipelinePolicy: pipeline.DefaultPolicy(pipeline.ModeSuggest).Marshal()}
	auto := pipeline.DefaultPolicy(pipeline.ModeAuto)
	req := UpdateProjectRequest{
		PipelineMode:   strPtr(pipeline.ModeOff),
		PipelinePolicy: rawPtr(auto.Marshal()),
	}
	if err := applyPipelineUpdate(p, req); err != nil {
		t.Fatalf("applyPipelineUpdate: %v", err)
	}
	if p.PipelineMode != pipeline.ModeAuto {
		t.Fatalf("mode = %q, want auto (policy wins)", p.PipelineMode)
	}
	got, _, _ := resolvePipeline(p.PipelineMode, p.PipelinePolicy)
	if !got.Equal(auto) {
		t.Fatal("policy must be stored verbatim when provided")
	}
}

func TestApplyPipelineUpdateRejectsPartialPolicy(t *testing.T) {
	p := &Project{PipelineMode: pipeline.ModeSuggest, PipelinePolicy: pipeline.DefaultPolicy(pipeline.ModeSuggest).Marshal()}
	raw := json.RawMessage(`{"discovery":{"debounce_hours":1},"apply":{"max_new_types_per_run":2}}`)
	if err := applyPipelineUpdate(p, UpdateProjectRequest{PipelinePolicy: rawPtr(raw)}); err == nil {
		t.Fatal("expected a partial policy to be rejected (safety defaults must not be silently zeroed)")
	}
}

func TestApplyPipelineUpdateRejectsUnknownKey(t *testing.T) {
	p := &Project{PipelineMode: pipeline.ModeSuggest, PipelinePolicy: pipeline.DefaultPolicy(pipeline.ModeSuggest).Marshal()}
	// Inject an unknown top-level key.
	raw := json.RawMessage(`{"mode":"auto","discovery":{"debounce_hours":1},"apply":{"max_new_types_per_run":2},"extract":{"re_extract_on_schema_change":"off"},"merge":{"policy":"partial"},"budget":{},"bogus":1}`)
	if err := applyPipelineUpdate(p, UpdateProjectRequest{PipelinePolicy: rawPtr(raw)}); err == nil {
		t.Fatal("expected an unknown policy key to be rejected")
	}
}

func TestApplyPipelineUpdateRejectsEmptyMode(t *testing.T) {
	p := &Project{PipelineMode: pipeline.ModeSuggest, PipelinePolicy: pipeline.DefaultPolicy(pipeline.ModeSuggest).Marshal()}
	if err := applyPipelineUpdate(p, UpdateProjectRequest{PipelineMode: strPtr("")}); err == nil {
		t.Fatal("expected empty mode to be rejected")
	}
}

// fallbackFromPolicy decodes extract.unknown_type_fallback from a policy wire
// form, failing when the key is absent.
func fallbackFromPolicy(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var decoded struct {
		Extract struct {
			UnknownTypeFallback string `json:"unknown_type_fallback"`
		} `json:"extract"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	if decoded.Extract.UnknownTypeFallback == "" {
		t.Fatalf("policy reports no unknown_type_fallback: %s", raw)
	}
	return decoded.Extract.UnknownTypeFallback
}

// TestReadPipelinePolicyReportsFallbackInForce pins the read-back half of the
// extraction-settings requirement: the resolved policy reports the fallback
// actually in force, so a client never has to re-implement the precedence
// between extract.unknown_type_fallback and the legacy
// apply.quarantine_unknown_types flag.
func TestReadPipelinePolicyReportsFallbackInForce(t *testing.T) {
	cases := []struct {
		name       string
		explicit   string
		quarantine bool
		want       string
	}{
		{"legacy false resolves to drop", "", false, pipeline.UnknownTypeDrop},
		{"legacy true resolves to quarantine", "", true, pipeline.UnknownTypeQuarantine},
		{"explicit value wins over the legacy flag", pipeline.UnknownTypeThing, false, pipeline.UnknownTypeThing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stored := pipeline.DefaultPolicy(pipeline.ModeSuggest)
			stored.Apply.QuarantineUnknownTypes = tc.quarantine
			stored.Extract.UnknownTypeFallback = tc.explicit
			raw := stored.Marshal()

			if got := fallbackFromPolicy(t, readPipelinePolicy(raw)); got != tc.want {
				t.Fatalf("read-back fallback = %q, want %q", got, tc.want)
			}

			// Resolving on read must not resolve on write: the stored policy
			// keeps the key unset so the legacy flag stays authoritative when
			// it changes.
			if tc.explicit == "" && bytes.Contains(raw, []byte("unknown_type_fallback")) {
				t.Fatalf("stored policy gained an explicit fallback: %s", raw)
			}
		})
	}
}

// TestReadPipelinePolicyLeavesEmptyPolicyVerbatim guards the legacy rows: an
// empty or zero stored policy carries no sections to resolve and must not be
// invented into one by the project read.
func TestReadPipelinePolicyLeavesEmptyPolicyVerbatim(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage(`{}`)} {
		if got := readPipelinePolicy(raw); !bytes.Equal(got, raw) {
			t.Fatalf("readPipelinePolicy(%s) = %s, want it unchanged", raw, got)
		}
	}
}

// TestProjectDTOReportsResolvedPipelineFallback covers the project read that
// embeds the policy: it reports the value in force while the entity keeps the
// stored value untouched.
func TestProjectDTOReportsResolvedPipelineFallback(t *testing.T) {
	stored := pipeline.DefaultPolicy(pipeline.ModeSuggest)
	stored.Apply.QuarantineUnknownTypes = false
	project := &Project{PipelineMode: pipeline.ModeSuggest, PipelinePolicy: stored.Marshal()}

	dto := project.ToDTO()
	if got := fallbackFromPolicy(t, dto.PipelinePolicy); got != pipeline.UnknownTypeDrop {
		t.Fatalf("project read fallback = %q, want %q", got, pipeline.UnknownTypeDrop)
	}
	if bytes.Contains(project.PipelinePolicy, []byte("unknown_type_fallback")) {
		t.Fatalf("ToDTO mutated the stored policy: %s", project.PipelinePolicy)
	}
}

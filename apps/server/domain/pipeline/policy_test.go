package pipeline

import (
	"encoding/json"
	"testing"
)

func TestDefaultPolicyByMode(t *testing.T) {
	suggest := DefaultPolicy(ModeSuggest)
	if suggest.Mode != ModeSuggest {
		t.Fatalf("suggest mode = %q", suggest.Mode)
	}
	if suggest.Extract.ReExtractOnSchemaChange != "off" {
		t.Fatalf("suggest should not re-extract on schema change, got %q", suggest.Extract.ReExtractOnSchemaChange)
	}
	if suggest.Merge.Policy != "partial" {
		t.Fatalf("suggest merge policy = %q", suggest.Merge.Policy)
	}

	auto := DefaultPolicy(ModeAuto)
	if auto.Mode != ModeAuto {
		t.Fatalf("auto mode = %q", auto.Mode)
	}
	if auto.Extract.ReExtractOnSchemaChange != "incremental" {
		t.Fatalf("auto re-extract = %q, want incremental", auto.Extract.ReExtractOnSchemaChange)
	}
	if !auto.Apply.AdditiveOnly {
		t.Fatal("auto must be additive-only")
	}
	if auto.Merge.Policy != "reconcile" {
		t.Fatalf("auto merge policy = %q, want reconcile", auto.Merge.Policy)
	}
	if auto.Merge.ReconcileMaxPerRun != 50 {
		t.Fatalf("auto reconcile cap = %d, want 50", auto.Merge.ReconcileMaxPerRun)
	}

	if got := DefaultPolicy(ModeOff).Mode; got != ModeOff {
		t.Fatalf("off mode = %q", got)
	}
	if got := DefaultPolicy("bogus").Mode; got != ModeSuggest {
		t.Fatalf("unknown mode should fall back to suggest, got %q", got)
	}
}

func TestValidate(t *testing.T) {
	good := DefaultPolicy(ModeAuto)
	if err := Validate(good); err != nil {
		t.Fatalf("valid policy rejected: %v", err)
	}

	bad := good
	bad.Mode = "wat"
	if err := Validate(bad); err == nil {
		t.Fatal("expected invalid mode to fail")
	}

	bad = good
	bad.Discovery.MinConfidence = 1.5
	if err := Validate(bad); err == nil {
		t.Fatal("expected out-of-range confidence to fail")
	}

	bad = good
	bad.Extract.ReExtractOnSchemaChange = "sometimes"
	if err := Validate(bad); err == nil {
		t.Fatal("expected bad re-extract enum to fail")
	}

	bad = good
	bad.Merge.Policy = "nuke"
	if err := Validate(bad); err == nil {
		t.Fatal("expected bad merge policy to fail")
	}

	withNewest := good
	withNewest.Merge.Policy = "partial_newest"
	if err := Validate(withNewest); err != nil {
		t.Fatalf("partial_newest must be an accepted merge policy: %v", err)
	}

	withNewest = good
	withNewest.Merge.Policy = "newest"
	if err := Validate(withNewest); err != nil {
		t.Fatalf("newest must be an accepted merge policy: %v", err)
	}

	bad = good
	bad.Apply.Target = "meetings"
	if err := Validate(bad); err == nil {
		t.Fatal("expected non-auto_pack target to fail")
	}
}

func TestValidateReconcile(t *testing.T) {
	good := DefaultPolicy(ModeAuto)
	good.Merge.Policy = "reconcile"
	if err := Validate(good); err != nil {
		t.Fatalf("reconcile must be an accepted merge policy: %v", err)
	}

	bad := good
	bad.Merge.ReconcileMaxPerRun = -1
	if err := Validate(bad); err == nil {
		t.Fatal("expected negative reconcile cap to fail")
	}

	bad = good
	bad.Merge.ReconcileMaxPerRun = 1001
	if err := Validate(bad); err == nil {
		t.Fatal("expected out-of-range reconcile cap to fail")
	}

	// The default preset carries the reconcile cap.
	if suggest := DefaultPolicy(ModeSuggest); suggest.Merge.ReconcileMaxPerRun == 0 {
		t.Fatal("the default policy must carry a non-zero reconcile cap")
	}
}

// TestMergeJudgePolicy pins the optional judge's safe defaults and its
// validation bounds. The judge is off in every preset: enabling it is a
// project decision, not a mode side effect.
func TestMergeJudgePolicy(t *testing.T) {
	for _, mode := range []string{ModeSuggest, ModeAuto, ModeOff} {
		pol := DefaultPolicy(mode)
		if pol.Merge.SameEntityJudge {
			t.Fatalf("%s: judge must be off by default", mode)
		}
		if pol.Merge.JudgeThreshold != 0.85 {
			t.Fatalf("%s: judge threshold = %v, want 0.85", mode, pol.Merge.JudgeThreshold)
		}
		if pol.Merge.JudgeMaxPerRun != 50 {
			t.Fatalf("%s: judge cap = %d, want 50", mode, pol.Merge.JudgeMaxPerRun)
		}
	}

	good := DefaultPolicy(ModeSuggest)
	good.Merge.SameEntityJudge = true
	good.Merge.JudgeThreshold = 0.9
	good.Merge.JudgeMaxPerRun = 20
	if err := Validate(good); err != nil {
		t.Fatalf("an opt-in judge policy must validate: %v", err)
	}

	for _, mutate := range []func(*Policy){
		func(p *Policy) { p.Merge.JudgeThreshold = 1.1 },
		func(p *Policy) { p.Merge.JudgeThreshold = -0.1 },
		func(p *Policy) { p.Merge.JudgeMaxPerRun = -1 },
		func(p *Policy) { p.Merge.JudgeMaxPerRun = 1001 },
	} {
		bad := DefaultPolicy(ModeSuggest)
		mutate(&bad)
		if err := Validate(bad); err == nil {
			t.Fatalf("expected invalid judge policy to fail validation: %+v", bad.Merge)
		}
	}

	// A complete policy round-trips the new fields.
	raw := good.Marshal()
	parsed, err := ParseComplete(raw)
	if err != nil {
		t.Fatalf("ParseComplete: %v", err)
	}
	if !parsed.Merge.SameEntityJudge || parsed.Merge.JudgeThreshold != 0.9 || parsed.Merge.JudgeMaxPerRun != 20 {
		t.Fatalf("judge fields did not round-trip: %+v", parsed.Merge)
	}
}

func TestParseRoundTrip(t *testing.T) {
	p := DefaultPolicy(ModeAuto)
	raw := p.Marshal()
	got, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !got.Equal(p) {
		t.Fatalf("round trip mismatch:\n got=%+v\n want=%+v", got, p)
	}
}

func TestParseRejectsUnknownKey(t *testing.T) {
	_, err := Parse(json.RawMessage(`{"mode":"auto","bogus":1}`))
	if err == nil {
		t.Fatal("expected unknown key to be rejected")
	}
}

func TestParseCompleteRequiresAllSections(t *testing.T) {
	if _, err := ParseComplete(DefaultPolicy(ModeAuto).Marshal()); err != nil {
		t.Fatalf("complete policy rejected: %v", err)
	}

	partial := json.RawMessage(`{"mode":"auto","discovery":{"debounce_hours":1}}`)
	if _, err := ParseComplete(partial); err == nil {
		t.Fatal("expected missing sections to be rejected")
	}

	noMode := json.RawMessage(`{"discovery":{},"apply":{},"extract":{},"merge":{},"budget":{}}`)
	if _, err := ParseComplete(noMode); err == nil {
		t.Fatal("expected missing mode to be rejected")
	}

	unknown := json.RawMessage(`{"mode":"auto","discovery":{},"apply":{},"extract":{},"merge":{},"budget":{},"bogus":1}`)
	if _, err := ParseComplete(unknown); err == nil {
		t.Fatal("expected unknown top-level key to be rejected")
	}
}

func TestZeroPolicy(t *testing.T) {
	if !(Policy{}).IsZero() {
		t.Fatal("empty policy must be zero")
	}
	if DefaultPolicy(ModeSuggest).IsZero() {
		t.Fatal("default policy must not be zero")
	}

	got, err := Parse(json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Parse {}: %v", err)
	}
	if !got.IsZero() {
		t.Fatal(`Parse("{}") must be zero`)
	}

	got, err = Parse(nil)
	if err != nil {
		t.Fatalf("Parse nil: %v", err)
	}
	if !got.IsZero() {
		t.Fatal("Parse(nil) must be zero")
	}
}

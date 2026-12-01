package pipeline

import (
	"bytes"
	"encoding/json"
	"strings"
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

// TestDefaultPolicyMaxTotalTypesIs200 is plan task 4.5's policy half. The
// default is a pin, not a change: the field shipped at 40 when the policy was
// introduced (b0348b0d, #1095) and became 200 in 6c6b7d8c3 (#1260), the
// schema-registry reconciliation that also ships the stored-40->200 lift for a
// project that saved a policy before it (task 2.7). The validate cap has been 200
// since the field existed.
//
// The budget it bounds counts only types the shipped catalogue does not declare
// (#1548), so the default no longer has to grow with the catalogue: catalogue
// types are baseline vocabulary and consume nothing, which retired the headroom
// argument the earlier rule carried. This pins the default and the validate cap
// at the same 200, so a project cannot store a budget larger than the default.
//
// Mutation that fails it: restore the old default (suggest() MaxTotalTypes 200 ->
// 40) and every preset reads 40.
func TestDefaultPolicyMaxTotalTypesIs200(t *testing.T) {
	for _, mode := range []string{ModeOff, ModeSuggest, ModeAuto} {
		got := DefaultPolicy(mode).Discovery.MaxTotalTypes
		if got != 200 {
			t.Fatalf("%s preset discovery.max_total_types = %d, want 200 (the validate cap, and what #1260 raised the default to)", mode, got)
		}
	}

	// The default is also the validate cap, so a project cannot store a larger
	// budget than the default can express.
	over := DefaultPolicy(ModeAuto)
	over.Discovery.MaxTotalTypes = 201
	if err := Validate(over); err == nil {
		t.Fatal("a max_total_types above the validate cap of 200 must be refused")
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

// TestUnknownTypeFallbackResolution pins the precedence between the new
// extract.unknown_type_fallback key and the legacy apply.quarantine_unknown_types
// flag, including the false → drop mapping that keeps the upgrade behaviour
// neutral.
func TestUnknownTypeFallbackResolution(t *testing.T) {
	cases := []struct {
		name     string
		explicit string
		legacy   bool
		want     string
	}{
		{"explicit thing beats legacy true", UnknownTypeThing, true, UnknownTypeThing},
		{"explicit drop beats legacy true", UnknownTypeDrop, true, UnknownTypeDrop},
		{"explicit quarantine beats legacy false", UnknownTypeQuarantine, false, UnknownTypeQuarantine},
		{"legacy true quarantines", "", true, UnknownTypeQuarantine},
		{"legacy false drops", "", false, UnknownTypeDrop},
		// A value that never passed Validate (a hand-edited stored policy) must
		// fail closed to the legacy behaviour, not be returned verbatim.
		{"invalid explicit falls back to legacy", "sideways", false, UnknownTypeDrop},
		{"invalid explicit falls back to legacy true", "sideways", true, UnknownTypeQuarantine},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := ExtractPolicy{UnknownTypeFallback: tc.explicit}
			got := e.ResolveUnknownTypeFallback(ApplyPolicy{QuarantineUnknownTypes: tc.legacy})
			if got != tc.want {
				t.Fatalf("resolve(%q, legacy=%v) = %q, want %q", tc.explicit, tc.legacy, got, tc.want)
			}
		})
	}
}

// TestUnknownTypeFallbackPresets pins the per-mode unknown-type preset (task
// 8.7): auto persists an unknown type under the root (`thing`) because it runs
// unattended, while suggest and off keep quarantine, the behaviour every project
// had before the fallback existed.
//
// The suggest/off half asserts the *resolved* value with the key unset, not an
// explicit field. Setting it explicitly would make the legacy
// Apply.QuarantineUnknownTypes flag inert for every preset-derived policy (an
// explicit value always wins), turning a project's later
// `quarantine_unknown_types = false` into a no-op — a precedence change that
// outlives this task — and would add the key to the wire form of every stored
// suggest policy, which TestUnknownTypeFallbackJSON pins as absent. The auto
// preset is the opposite case: it must state `thing` so a flag change cannot
// silently re-point it, and it is the only mode whose preset differs from the
// legacy answer.
func TestUnknownTypeFallbackPresets(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		stored   string
		resolved string
	}{
		{ModeAuto, UnknownTypeThing, UnknownTypeThing},
		{ModeSuggest, "", UnknownTypeQuarantine},
		{ModeOff, "", UnknownTypeQuarantine},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			pol := DefaultPolicy(tc.mode)
			if pol.Extract.UnknownTypeFallback != tc.stored {
				t.Fatalf("%s preset unknown_type_fallback = %q, want %q", tc.mode, pol.Extract.UnknownTypeFallback, tc.stored)
			}
			if got := pol.Extract.ResolveUnknownTypeFallback(pol.Apply); got != tc.resolved {
				t.Fatalf("%s preset must resolve to %q, got %q", tc.mode, tc.resolved, got)
			}
		})
	}

	// The auto preset is self-describing: it survives a flipped legacy flag,
	// which is the whole point of setting it explicitly.
	auto := DefaultPolicy(ModeAuto)
	auto.Apply.QuarantineUnknownTypes = false
	if got := auto.Extract.ResolveUnknownTypeFallback(auto.Apply); got != UnknownTypeThing {
		t.Fatalf("auto preset must keep thing when the legacy flag is off, got %q", got)
	}
}

func TestValidateUnknownTypeFallback(t *testing.T) {
	// Unset is valid: it resolves from the legacy flag.
	good := DefaultPolicy(ModeSuggest)
	good.Extract.UnknownTypeFallback = ""
	if err := Validate(good); err != nil {
		t.Fatalf("an unset fallback must validate: %v", err)
	}

	for _, value := range ValidUnknownTypeFallbacks {
		p := DefaultPolicy(ModeSuggest)
		p.Extract.UnknownTypeFallback = value
		if err := Validate(p); err != nil {
			t.Fatalf("%q must be an accepted fallback: %v", value, err)
		}
	}

	bad := DefaultPolicy(ModeSuggest)
	bad.Extract.UnknownTypeFallback = "sideways"
	err := Validate(bad)
	if err == nil {
		t.Fatal("expected an invalid fallback value to be refused")
	}
	// The refusal names the offending value and the legal set.
	for _, want := range []string{"sideways", UnknownTypeQuarantine, UnknownTypeThing, UnknownTypeDrop} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q must name %q", err.Error(), want)
		}
	}
}

// TestUnknownTypeFallbackJSON pins the wire form: an unset fallback is absent
// (so policies stored before the field existed are unchanged), a complete
// policy without the key is still accepted for a write, and an explicit value
// round-trips.
func TestUnknownTypeFallbackJSON(t *testing.T) {
	legacy := DefaultPolicy(ModeSuggest)
	legacy.Apply.QuarantineUnknownTypes = false
	legacyRaw := legacy.Marshal()
	if bytes.Contains(legacyRaw, []byte("unknown_type_fallback")) {
		t.Fatalf("an unset fallback must not appear on the wire: %s", legacyRaw)
	}

	// The write path accepts a policy that predates the field, and stores it
	// back unchanged: a client that GETs a legacy policy and PUTs it must not be
	// told its document is incomplete.
	parsed, err := ParseComplete(legacyRaw)
	if err != nil {
		t.Fatalf("a complete policy without unknown_type_fallback must be accepted: %v", err)
	}
	if parsed.Extract.UnknownTypeFallback != "" {
		t.Fatalf("unset fallback parsed as %q", parsed.Extract.UnknownTypeFallback)
	}
	if !bytes.Equal(parsed.Marshal(), legacyRaw) {
		t.Fatalf("legacy policy did not round-trip:\n got=%s\nwant=%s", parsed.Marshal(), legacyRaw)
	}
	if got := parsed.Extract.ResolveUnknownTypeFallback(parsed.Apply); got != UnknownTypeDrop {
		t.Fatalf("legacy quarantine=false must resolve to drop, got %q", got)
	}

	// An explicit value survives Parse → Marshal → ParseComplete.
	explicit := DefaultPolicy(ModeAuto)
	explicit.Extract.UnknownTypeFallback = UnknownTypeThing
	explicitRaw := explicit.Marshal()
	if !bytes.Contains(explicitRaw, []byte(`"unknown_type_fallback":"thing"`)) {
		t.Fatalf("an explicit fallback must appear on the wire: %s", explicitRaw)
	}
	round, err := ParseComplete(explicitRaw)
	if err != nil {
		t.Fatalf("ParseComplete with an explicit fallback: %v", err)
	}
	if round.Extract.UnknownTypeFallback != UnknownTypeThing {
		t.Fatalf("fallback did not round-trip: %q", round.Extract.UnknownTypeFallback)
	}
	if got := round.Extract.ResolveUnknownTypeFallback(round.Apply); got != UnknownTypeThing {
		t.Fatalf("explicit thing must win over the preset's quarantine flag, got %q", got)
	}

	// Storing a policy without the key keeps the legacy flag authoritative for
	// both of its values.
	for _, quarantine := range []bool{true, false} {
		p := DefaultPolicy(ModeSuggest)
		p.Apply.QuarantineUnknownTypes = quarantine
		stored, err := Parse(p.Marshal())
		if err != nil {
			t.Fatalf("parse legacy policy: %v", err)
		}
		want := UnknownTypeDrop
		if quarantine {
			want = UnknownTypeQuarantine
		}
		if got := stored.Extract.ResolveUnknownTypeFallback(stored.Apply); got != want {
			t.Fatalf("legacy quarantine=%v resolved %q, want %q", quarantine, got, want)
		}
	}
}

// TestResolvedReportsFallbackInForce pins the read-back projection: Resolved
// reports the value in force and leaves the stored policy's own field unset, so
// the legacy flag keeps deciding when it changes.
func TestResolvedReportsFallbackInForce(t *testing.T) {
	p := DefaultPolicy(ModeSuggest)
	p.Apply.QuarantineUnknownTypes = false
	if got := p.Resolved().Extract.UnknownTypeFallback; got != UnknownTypeDrop {
		t.Fatalf("legacy quarantine=false resolved %q, want %q", got, UnknownTypeDrop)
	}
	if p.Extract.UnknownTypeFallback != "" {
		t.Fatalf("Resolved wrote the resolved value back: %q", p.Extract.UnknownTypeFallback)
	}

	p.Apply.QuarantineUnknownTypes = true
	if got := p.Resolved().Extract.UnknownTypeFallback; got != UnknownTypeQuarantine {
		t.Fatalf("legacy quarantine=true resolved %q, want %q", got, UnknownTypeQuarantine)
	}

	p.Extract.UnknownTypeFallback = UnknownTypeThing
	if got := p.Resolved().Extract.UnknownTypeFallback; got != UnknownTypeThing {
		t.Fatalf("explicit fallback resolved %q, want %q", got, UnknownTypeThing)
	}
}

// TestUnknownTypeFallbackEmptyIsUnset guards against a client sending the key
// with an empty string to mean "drop" — it is a synonym for unset and resolves,
// it does not bypass the legacy flag.
func TestUnknownTypeFallbackEmptyIsUnset(t *testing.T) {
	p := DefaultPolicy(ModeSuggest)
	p.Extract.UnknownTypeFallback = ""
	p.Apply.QuarantineUnknownTypes = false
	if err := Validate(p); err != nil {
		t.Fatalf("empty fallback must validate as unset: %v", err)
	}
	if got := p.Extract.ResolveUnknownTypeFallback(p.Apply); got != UnknownTypeDrop {
		t.Fatalf("empty fallback with legacy false resolved %q, want drop", got)
	}
}

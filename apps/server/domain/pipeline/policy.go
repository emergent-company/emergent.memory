// Package pipeline defines the per-project knowledge-pipeline policy: a single
// tunable configuration that governs how discovery, schema application,
// extraction and branch merging behave without a human in the loop.
//
// The policy is stored resolved (not as sparse overrides) so that reading it
// back always yields the exact behaviour the server will enforce. The project
// also stores a mode label (off | suggest | auto) as a convenience selector;
// DefaultPolicy(mode) is the baseline a PUT with only a mode restores.
package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// Modes. Suggest is the safe default: discovery runs automatically and proposes
// a candidate pack, but nothing is applied or re-extracted without a person.
const (
	ModeOff     = "off"
	ModeSuggest = "suggest"
	ModeAuto    = "auto"
)

// Re-extraction modes for Extract.ReExtractOnSchemaChange: what an auto-apply
// re-runs against documents once the effective schema changes.
const (
	ReExtractOff         = "off"
	ReExtractIncremental = "incremental"
	ReExtractFull        = "full"
)

// Unknown-type fallback values for Extract.UnknownTypeFallback: what an
// extracted object whose type is outside the effective schema becomes.
const (
	// UnknownTypeQuarantine retains the payload in the extraction quarantine
	// for review and writes no graph object. This is the default, and it was
	// the only behaviour before the fallback policy existed.
	UnknownTypeQuarantine = "quarantine"
	// UnknownTypeThing persists the object as the reserved root type Thing with
	// an _unclassified marker recording the proposed type.
	UnknownTypeThing = "thing"
	// UnknownTypeDrop writes neither a graph object nor a quarantine row.
	UnknownTypeDrop = "drop"
)

// ValidModes lists the accepted mode labels in display order.
var ValidModes = []string{ModeOff, ModeSuggest, ModeAuto}

// ValidUnknownTypeFallbacks lists the accepted unknown-type fallback values in
// display order.
var ValidUnknownTypeFallbacks = []string{UnknownTypeQuarantine, UnknownTypeThing, UnknownTypeDrop}

// retiredExtractKeys are extract-section keys that shipped in the policy and
// were later removed. A stored policy that carries one still parses (see
// ExtractPolicy.UnmarshalJSON) because every policy written through
// ParseComplete while the key existed carries it. The write path refuses it
// instead of dropping it silently: silently accepting a knob that does nothing
// is the failure mode that got the key removed.
//
// extract.hold_extraction_until_apply shipped with the policy in #1095 but no
// code ever read it, while the automatic post-sync extraction it claimed to
// gate is decided by projects.auto_extract_source_syncs. It was removed in
// #1585 rather than implemented: holding extraction until a discovered schema is
// applied also needs a re-trigger after the apply, and nothing on the sync path
// provides one.
var retiredExtractKeys = []string{"hold_extraction_until_apply"}

// Policy is the resolved knowledge-pipeline configuration for one project.
type Policy struct {
	Mode string `json:"mode"`

	Discovery DiscoveryPolicy `json:"discovery"`
	Apply     ApplyPolicy     `json:"apply"`
	Extract   ExtractPolicy   `json:"extract"`
	Merge     MergePolicy     `json:"merge"`
	Budget    BudgetPolicy    `json:"budget"`
}

// DiscoveryPolicy governs schema-discovery runs.
type DiscoveryPolicy struct {
	MinConfidence float32 `json:"min_confidence"`
	BatchSize     int     `json:"batch_size"`
	MaxDocsPerRun int     `json:"max_docs_per_run"`
	MaxTypeBudget int     `json:"max_type_budget"`
	// MaxTotalTypes bounds how many object types a discovery run may install
	// that the shipped catalogue does not already declare. Catalogue types are
	// baseline vocabulary every project may carry, so they do not consume this
	// budget: counting the whole accepted set made the budget decay with every
	// catalogue batch — at the default 200 and a 192-type catalogue only eight
	// types of headroom remained, and once the catalogue passed 200 a run
	// accepting a full catalogue was refused with no value that admitted it,
	// because Validate holds the field at the same 200 (#1546). The counting
	// rule lives in domain/discoveryjobs.maybeAutoApply.
	MaxTotalTypes        int  `json:"max_total_types"`
	StabilityRuns        int  `json:"stability_runs"`
	IncludeRelationships bool `json:"include_relationships"`
	DebounceHours        int  `json:"debounce_hours"`
}

// ApplyPolicy governs auto-applying a discovered schema.
type ApplyPolicy struct {
	AdditiveOnly      bool `json:"additive_only"`
	MaxNewTypesPerRun int  `json:"max_new_types_per_run"`
	// QuarantineUnknownTypes is the legacy unknown-type switch. It is retained
	// as the input ExtractPolicy.ResolveUnknownTypeFallback reads when the
	// project has not set extract.unknown_type_fallback; removing it is a later
	// decision with a data migration.
	QuarantineUnknownTypes bool   `json:"quarantine_unknown_types"`
	Target                 string `json:"target"` // "auto_pack" only in v1
}

// ExtractPolicy governs extraction and schema-change backfill.
//
// extract.hold_extraction_until_apply was removed (#1585): it was required on
// every write and read by nothing. A stored policy that still carries it parses
// through UnmarshalJSON, which drops it; a write that names it is refused by
// ParseComplete.
type ExtractPolicy struct {
	ReExtractOnSchemaChange string `json:"re_extract_on_schema_change"` // off | incremental | full
	BackfillLimitPerRun     int    `json:"backfill_limit_per_run"`
	StrictTypes             bool   `json:"strict_types"`
	// UnknownTypeFallback decides what happens to an extracted object whose
	// type is outside the effective schema: quarantine | thing | drop. Empty
	// means "unset", which resolves from the legacy
	// Apply.QuarantineUnknownTypes flag — see ResolveUnknownTypeFallback. It is
	// omitempty so a policy stored before the field existed keeps its wire form.
	UnknownTypeFallback string `json:"unknown_type_fallback,omitempty"`
}

// UnmarshalJSON decodes an extract section, dropping any retired key
// (retiredExtractKeys) so a stored policy written while the key existed still
// parses. Every other unknown nested key is still refused, matching Parse's
// DisallowUnknownFields over the rest of the document: the tolerance is scoped
// to the exact keys that were removed, not to the section as a whole.
func (e *ExtractPolicy) UnmarshalJSON(b []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	for _, k := range retiredExtractKeys {
		delete(fields, k)
	}
	clean, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	// plain is a distinct type, so decoding it does not re-enter this method.
	type plain ExtractPolicy
	var p plain
	dec := json.NewDecoder(bytes.NewReader(clean))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return err
	}
	*e = ExtractPolicy(p)
	return nil
}

// ResolveUnknownTypeFallback returns the unknown-type fallback actually in
// force. An explicit Extract.UnknownTypeFallback always wins over the legacy
// Apply.QuarantineUnknownTypes flag; when it is unset the flag decides:
// true → UnknownTypeQuarantine, false → UnknownTypeDrop.
//
// The false → drop mapping is deliberate, and it is what makes the upgrade
// behaviour-neutral. Before this field existed a stored policy that omitted
// quarantine_unknown_types unmarshalled the flag to false, and persistResults
// read false as "discard the unknown type". Mapping false to quarantine would
// silently start retaining (and writing quarantine rows for) objects that every
// such project had opted out of. A value that is neither unset nor one of the
// three legal ones also resolves through the legacy flag rather than being
// returned: Validate refuses it on write, and an extraction run must fail
// closed to the documented pre-existing behaviour instead of inventing one.
//
// The mode presets are not all the same answer any more: suggest and off set
// Apply.QuarantineUnknownTypes to true and leave the new key unset, so they
// resolve to UnknownTypeQuarantine through this rule; auto sets the key
// explicitly to UnknownTypeThing (task 8.7) and is therefore unaffected by the
// legacy flag. The unset-unset case is reachable only from a hand-written or
// legacy stored policy.
func (e ExtractPolicy) ResolveUnknownTypeFallback(apply ApplyPolicy) string {
	switch e.UnknownTypeFallback {
	case UnknownTypeQuarantine, UnknownTypeThing, UnknownTypeDrop:
		return e.UnknownTypeFallback
	}
	if apply.QuarantineUnknownTypes {
		return UnknownTypeQuarantine
	}
	return UnknownTypeDrop
}

// Resolved returns a copy of p with every derived field set to the value
// actually in force, so a client reading the policy back never has to
// re-implement the server's precedence. Today the only derived field is
// Extract.UnknownTypeFallback, which resolves through
// ResolveUnknownTypeFallback when it is unset.
//
// The receiver is not mutated: a stored policy must keep an empty fallback so
// the legacy Apply.QuarantineUnknownTypes flag continues to decide the answer
// when it changes. Call this for read-backs, not before storing.
func (p Policy) Resolved() Policy {
	p.Extract.UnknownTypeFallback = p.Extract.ResolveUnknownTypeFallback(p.Apply)
	return p
}

// MergePolicy governs auto-merging extraction staging branches.
type MergePolicy struct {
	// Policy selects the branch-merge preset: partial (safe default), enrich,
	// partial_newest (partial plus deterministic newest-wins conflict
	// resolution), newest (newest-wins without the similarity probe), or
	// reconcile (deterministic-first, then an LLM combines only the residual
	// conflicting fields).
	Policy               string  `json:"policy"` // partial | enrich | partial_newest | newest | reconcile
	SimilarityThreshold  float32 `json:"similarity_threshold"`
	BranchRetentionDays  int     `json:"branch_retention_days"`
	SweepIntervalMinutes int     `json:"sweep_interval_minutes"`
	// ReconcileMaxPerRun caps how many reconciler (LLM) calls one merge may make
	// before subsequent conflicts fall back to deterministic newest-wins. Only
	// consulted under the "reconcile" policy; 0 means "use the default".
	ReconcileMaxPerRun int `json:"reconcile_max_per_run"`
	// SameEntityJudge enables the optional decision-model judge over pairs the
	// cosine probe classified as similar. Off by default: it spends model calls
	// and can auto-absorb duplicates that a project may prefer to review.
	SameEntityJudge bool `json:"same_entity_judge"`
	// JudgeThreshold is the minimum calibrated confidence for acting on a judge
	// verdict. Only consulted when SameEntityJudge is enabled; 0 means "use the
	// default" (0.85).
	JudgeThreshold float32 `json:"judge_threshold"`
	// JudgeMaxPerRun caps judge calls per merge. Only consulted when
	// SameEntityJudge is enabled; 0 means "use the default" (50).
	JudgeMaxPerRun int `json:"judge_max_per_run"`
}

// BudgetPolicy sets per-day spend ceilings for the automated parts of the
// pipeline, independent of the project's weekly/monthly budget windows.
type BudgetPolicy struct {
	DiscoverySpendCapUSDPerDay  float64 `json:"discovery_spend_cap_usd_per_day"`
	ExtractionSpendCapUSDPerDay float64 `json:"extraction_spend_cap_usd_per_day"`
}

// DefaultPolicy returns the baseline for a mode. Unknown modes fall back to
// suggest (fail-safe), matching Validate's rejection only after validation.
func DefaultPolicy(mode string) Policy {
	p := suggest()
	switch mode {
	case ModeOff:
		p = off()
	case ModeAuto:
		p = auto()
	}
	return p
}

// off returns the preset for mode off. The mode label is itself the switch:
// every automated stage gates on it — the source sync worker does not enqueue
// discovery under off (domain/sources.delegateDiscovery), and auto-apply,
// auto-ingest and branch auto-merge already require auto. The knob values are
// therefore suggest()'s baseline: they keep the stored policy complete and
// valid, and no reader may treat them as turning a stage on while the mode is
// off. Before #1584 the preset was identical to suggest in every field and no
// code read the mode, so off behaved exactly like suggest.
func off() Policy {
	p := suggest()
	p.Mode = ModeOff
	return p
}

func suggest() Policy {
	return Policy{
		Mode: ModeSuggest,
		Discovery: DiscoveryPolicy{
			MinConfidence:        0.75,
			BatchSize:            5,
			MaxDocsPerRun:        200,
			MaxTypeBudget:        20,
			MaxTotalTypes:        200,
			StabilityRuns:        2,
			IncludeRelationships: true,
			DebounceHours:        6,
		},
		Apply: ApplyPolicy{
			AdditiveOnly:           true,
			MaxNewTypesPerRun:      5,
			QuarantineUnknownTypes: true,
			Target:                 "auto_pack",
		},
		Extract: ExtractPolicy{
			ReExtractOnSchemaChange: ReExtractOff,
			BackfillLimitPerRun:     50,
			StrictTypes:             true,
		},
		Merge: MergePolicy{
			Policy:               "partial",
			SimilarityThreshold:  0.92,
			BranchRetentionDays:  7,
			SweepIntervalMinutes: 30,
			ReconcileMaxPerRun:   50,
			SameEntityJudge:      false,
			JudgeThreshold:       0.85,
			JudgeMaxPerRun:       50,
		},
	}
}

func auto() Policy {
	p := suggest()
	p.Mode = ModeAuto
	// Auto mode is the preset that runs unattended, so its unknown-type preset is
	// `thing`: an object whose type the model invented is kept under the reserved
	// root with an `_unclassified` marker (design D12) instead of waiting in the
	// quarantine for a reviewer who is not in the loop. `drop` would silently
	// lose it. Suggest keeps quarantine — a person is there to review the leak.
	// The value is set explicitly rather than left to the legacy
	// apply.quarantine_unknown_types flag (which suggest sets true) so the auto
	// preset states its own policy and a later flag change cannot silently
	// re-point it.
	p.Extract.UnknownTypeFallback = UnknownTypeThing
	p.Extract.ReExtractOnSchemaChange = ReExtractIncremental
	// Auto mode converges by default: residual conflicts are reconciled via the
	// wired LLM reconciler (with a deterministic newest-wins fallback), so
	// re-extraction output eventually merges without a human in the loop.
	p.Merge.Policy = "reconcile"
	p.Merge.ReconcileMaxPerRun = 50
	return p
}

// IsZero reports whether p carries no configured value (an unmarshalled empty
// policy). A zero policy resolves to DefaultPolicy(mode).
func (p Policy) IsZero() bool {
	return reflect.DeepEqual(p, Policy{})
}

// ValidateMode checks a mode label in isolation (used by the mode-only update
// path, which validates the mode before resetting the policy to that preset).
func ValidateMode(mode string) error {
	if mode == "" {
		return fmt.Errorf("mode is required")
	}
	if !validMode(mode) {
		return fmt.Errorf("mode must be one of %v", ValidModes)
	}
	return nil
}

// Validate checks the policy's enum values and numeric ranges. Enum fields are
// required (no empty fallthrough): a policy is always fully resolved, so a
// blank enum means a malformed write rather than "use the default".
func Validate(p Policy) error {
	if err := ValidateMode(p.Mode); err != nil {
		return err
	}
	if p.Discovery.MinConfidence < 0 || p.Discovery.MinConfidence > 1 {
		return fmt.Errorf("discovery.min_confidence must be within [0,1]")
	}
	if p.Discovery.BatchSize < 0 || p.Discovery.BatchSize > 50 {
		return fmt.Errorf("discovery.batch_size must be within [0,50]")
	}
	if p.Discovery.MaxDocsPerRun < 0 || p.Discovery.MaxDocsPerRun > 5000 {
		return fmt.Errorf("discovery.max_docs_per_run must be within [0,5000]")
	}
	if p.Discovery.MaxTypeBudget < 0 || p.Discovery.MaxTypeBudget > 100 {
		return fmt.Errorf("discovery.max_type_budget must be within [0,100]")
	}
	if p.Discovery.MaxTotalTypes < 0 || p.Discovery.MaxTotalTypes > 200 {
		return fmt.Errorf("discovery.max_total_types must be within [0,200]")
	}
	if p.Discovery.StabilityRuns < 0 || p.Discovery.StabilityRuns > 10 {
		return fmt.Errorf("discovery.stability_runs must be within [0,10]")
	}
	if p.Discovery.DebounceHours < 0 || p.Discovery.DebounceHours > 168 {
		return fmt.Errorf("discovery.debounce_hours must be within [0,168]")
	}
	if p.Apply.MaxNewTypesPerRun < 0 || p.Apply.MaxNewTypesPerRun > 100 {
		return fmt.Errorf("apply.max_new_types_per_run must be within [0,100]")
	}
	if p.Apply.Target != "auto_pack" {
		return fmt.Errorf("apply.target must be \"auto_pack\"")
	}
	switch p.Extract.ReExtractOnSchemaChange {
	case ReExtractOff, ReExtractIncremental, ReExtractFull:
	default:
		return fmt.Errorf("extract.re_extract_on_schema_change must be off, incremental or full")
	}
	if p.Extract.BackfillLimitPerRun < 0 || p.Extract.BackfillLimitPerRun > 1000 {
		return fmt.Errorf("extract.backfill_limit_per_run must be within [0,1000]")
	}
	// Unset is valid: it resolves from the legacy apply.quarantine_unknown_types
	// flag (ResolveUnknownTypeFallback), so refusing it would break every policy
	// stored before this field existed.
	switch p.Extract.UnknownTypeFallback {
	case "", UnknownTypeQuarantine, UnknownTypeThing, UnknownTypeDrop:
	default:
		return fmt.Errorf("extract.unknown_type_fallback must be quarantine, thing or drop, got %q", p.Extract.UnknownTypeFallback)
	}
	switch p.Merge.Policy {
	case "partial", "enrich", "partial_newest", "newest", "reconcile":
	default:
		return fmt.Errorf("merge.policy must be partial, enrich, partial_newest, newest or reconcile")
	}
	if p.Merge.SimilarityThreshold < 0 || p.Merge.SimilarityThreshold > 1 {
		return fmt.Errorf("merge.similarity_threshold must be within [0,1]")
	}
	if p.Merge.BranchRetentionDays < 0 || p.Merge.BranchRetentionDays > 365 {
		return fmt.Errorf("merge.branch_retention_days must be within [0,365]")
	}
	if p.Merge.SweepIntervalMinutes < 0 || p.Merge.SweepIntervalMinutes > 1440 {
		return fmt.Errorf("merge.sweep_interval_minutes must be within [0,1440]")
	}
	if p.Merge.ReconcileMaxPerRun < 0 || p.Merge.ReconcileMaxPerRun > 1000 {
		return fmt.Errorf("merge.reconcile_max_per_run must be within [0,1000]")
	}
	if p.Merge.JudgeThreshold < 0 || p.Merge.JudgeThreshold > 1 {
		return fmt.Errorf("merge.judge_threshold must be within [0,1]")
	}
	if p.Merge.JudgeMaxPerRun < 0 || p.Merge.JudgeMaxPerRun > 1000 {
		return fmt.Errorf("merge.judge_max_per_run must be within [0,1000]")
	}
	if p.Budget.DiscoverySpendCapUSDPerDay < 0 || p.Budget.ExtractionSpendCapUSDPerDay < 0 {
		return fmt.Errorf("budget caps must be non-negative")
	}
	return nil
}

func validMode(m string) bool {
	for _, v := range ValidModes {
		if v == m {
			return true
		}
	}
	return false
}

// Equal reports whether two policies are identical (used to detect
// customization against a preset baseline).
func (p Policy) Equal(o Policy) bool {
	return reflect.DeepEqual(p, o)
}

// Marshal returns the JSON encoding of p.
func (p Policy) Marshal() json.RawMessage {
	b, _ := json.Marshal(p)
	return b
}

// Parse decodes raw into a Policy. An empty raw yields a zero Policy. Unknown
// keys are rejected so a typo cannot silently zero a knob — except for the
// retired extract keys (retiredExtractKeys), which a stored policy still
// carries and ExtractPolicy.UnmarshalJSON drops.
func Parse(raw json.RawMessage) (Policy, error) {
	if len(raw) == 0 {
		return Policy{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Policy
	if err := dec.Decode(&p); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// Resolve returns the effective policy for a project: the stored policy, or the
// mode's preset when the stored value is empty (legacy rows). It is the single
// resolution path — callers must not parse the stored JSON independently, or
// they diverge from the auto-apply gate on mode/preset fallback.
func Resolve(mode string, raw json.RawMessage) (Policy, error) {
	p, err := Parse(raw)
	if err != nil {
		return Policy{}, err
	}
	if p.IsZero() {
		return DefaultPolicy(mode), nil
	}
	return p, nil
}

// parseSectionKeys are the top-level sections a complete policy must carry.
var parseSectionKeys = []string{"mode", "discovery", "apply", "extract", "merge", "budget"}

// ParseComplete decodes a policy for a write: every top-level section and every
// field inside it must be present, no unknown top-level or nested key is
// allowed, and Mode must be a non-empty known value. It rejects sparse
// documents so a partial PUT can never silently zero the safety defaults the
// caller did not mention.
//
// A field tagged omitempty is optional instead: omitting it leaves the zero
// value, which the field's own documentation defines as "unset — resolve it"
// rather than as a default a sparse write could zero. That is what lets a client
// round-trip a policy that predates an optional field (e.g.
// extract.unknown_type_fallback) without naming it.
//
// A retired key (retiredExtractKeys) is refused here, unlike on the read path:
// accepting it on a write would tell the client it had configured a knob that
// does nothing, which is the failure the removal fixes (#1585).
func ParseComplete(raw json.RawMessage) (Policy, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return Policy{}, fmt.Errorf("policy must be a JSON object: %w", err)
	}
	for _, k := range parseSectionKeys {
		if _, ok := obj[k]; !ok {
			return Policy{}, fmt.Errorf("policy is incomplete: missing %q — send the full resolved policy", k)
		}
	}
	for k := range obj {
		found := false
		for _, known := range parseSectionKeys {
			if k == known {
				found = true
				break
			}
		}
		if !found {
			return Policy{}, fmt.Errorf("unknown policy key %q", k)
		}
	}
	var extract map[string]json.RawMessage
	if err := json.Unmarshal(obj["extract"], &extract); err != nil {
		return Policy{}, fmt.Errorf("policy.extract must be an object: %w", err)
	}
	for _, k := range retiredExtractKeys {
		if _, ok := extract[k]; ok {
			return Policy{}, fmt.Errorf("policy.extract.%s was removed and has no effect; delete it", k)
		}
	}
	// Every nested field must be present too: a present-but-empty section is the
	// same silent-zero hazard the top-level check prevents.
	for _, section := range []struct {
		key    string
		sample any
	}{
		{"discovery", DiscoveryPolicy{}},
		{"apply", ApplyPolicy{}},
		{"extract", ExtractPolicy{}},
		{"merge", MergePolicy{}},
		{"budget", BudgetPolicy{}},
	} {
		var sub map[string]json.RawMessage
		if err := json.Unmarshal(obj[section.key], &sub); err != nil {
			return Policy{}, fmt.Errorf("policy.%s must be an object: %w", section.key, err)
		}
		t := reflect.TypeOf(section.sample)
		for i := 0; i < t.NumField(); i++ {
			tag := t.Field(i).Tag.Get("json")
			name := strings.Split(tag, ",")[0]
			if name == "" || name == "-" {
				continue
			}
			if strings.Contains(tag, ",omitempty") {
				// Optional by declaration: see the ParseComplete doc comment.
				continue
			}
			if _, ok := sub[name]; !ok {
				return Policy{}, fmt.Errorf("policy is incomplete: missing %q — send the full resolved policy", section.key+"."+name)
			}
		}
	}
	p, err := Parse(raw)
	if err != nil {
		return Policy{}, err
	}
	if p.Mode == "" {
		return Policy{}, fmt.Errorf("policy.mode is required")
	}
	return p, nil
}

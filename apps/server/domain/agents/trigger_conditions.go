package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // embed the zone database: a scratch container has no /usr/share/zoneinfo

	"github.com/google/jsonschema-go/jsonschema"
)

// Trigger conditions are declared preconditions an unattended trigger must
// satisfy before a run starts. They live in the agent's config JSONB under
// "triggerCondition" so no schema change is needed:
//
//	"config": {
//	  "triggerCondition": {
//	    "mode": "all",
//	    "checks": [{"type": "pending_work_min", "params": {"source": "consolidation_pairs", "min": 1}}]
//	  }
//	}
//
// The check set is a closed registry: an unknown type (or an unknown work
// source) is rejected on write, never silently ignored on run. That asymmetry is
// deliberate — a condition that can never fire is unfalsifiable from outside,
// while a transient evaluation error must not stall a pipeline.
const (
	triggerConditionConfigKey = "triggerCondition"
	concurrencyConfigKey      = "concurrency"

	// TriggerConditionModeAll requires every check to fire; ModeAny requires one.
	TriggerConditionModeAll = "all"
	TriggerConditionModeAny = "any"

	// TriggerCheckOnErrorProceed (the default) fails open when a check cannot be
	// evaluated; TriggerCheckOnErrorSkip suppresses the run instead.
	TriggerCheckOnErrorProceed = "proceed"
	TriggerCheckOnErrorSkip    = "skip"

	// ConcurrencyOnOverlapSkip suppresses a tick while a previous run is still
	// active; ConcurrencyOnOverlapParallel opts out of the single-flight guard.
	ConcurrencyOnOverlapSkip     = "skip"
	ConcurrencyOnOverlapParallel = "parallel"

	// ConditionalMinCronIntervalMinutes is the floor for an agent that declares a
	// triggerCondition. An idle conditional tick costs one count query, so a
	// shorter cadence is defensible; an unconditional tick still costs a run.
	ConditionalMinCronIntervalMinutes = 5

	TriggerCheckPendingWorkMin = "pending_work_min"
	TriggerCheckTimeWindow     = "time_window"
)

// TriggerCondition is the declared precondition for an agent's unattended
// triggers.
type TriggerCondition struct {
	Mode   string             `json:"mode,omitempty"`
	Checks []TriggerCheckSpec `json:"checks"`
}

// TriggerCheckSpec names one registered check and its parameters.
type TriggerCheckSpec struct {
	Type    string          `json:"type"`
	Params  json.RawMessage `json:"params,omitempty"`
	OnError string          `json:"onError,omitempty"`
}

// AgentConcurrencyConfig controls how many runs of one agent may be in flight.
// The zero value is not meaningful; use defaultConcurrencyConfig.
type AgentConcurrencyConfig struct {
	MaxConcurrentRuns int    `json:"maxConcurrentRuns,omitempty"`
	OnOverlap         string `json:"onOverlap,omitempty"`
}

func defaultConcurrencyConfig() AgentConcurrencyConfig {
	return AgentConcurrencyConfig{
		MaxConcurrentRuns: 1,
		OnOverlap:         ConcurrencyOnOverlapSkip,
	}
}

// CheckScope is the evaluation context a check may read. It carries the small
// set of identifiers a check needs plus the clock and logger, so checks stay
// pure functions of their params and this scope.
type CheckScope struct {
	ProjectID string
	AgentID   string
	Now       time.Time
	Log       *slog.Logger
}

func (s CheckScope) now() time.Time {
	if s.Now.IsZero() {
		return time.Now()
	}
	return s.Now
}

func (s CheckScope) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// CheckResult is a check's verdict plus a human-readable detail that becomes the
// skip reason when the condition blocks.
type CheckResult struct {
	Fire   bool
	Detail string
}

// TriggerCheck is one named precondition. ParamsSchema and NewParams describe
// the same struct so write-time validation and JSON Schema cannot drift.
type TriggerCheck interface {
	Name() string
	ParamsSchema() *jsonschema.Schema
	// NewParams returns a pointer to a zero params struct for strict decoding.
	NewParams() any
	Evaluate(ctx context.Context, params json.RawMessage, scope CheckScope) (CheckResult, error)
}

// triggerCheckWriteValidator optionally tightens write-time validation with a
// cross-registry lookup (for example, that a named work source exists).
type triggerCheckWriteValidator interface {
	ValidateParams(raw json.RawMessage) error
}

// WorkSourceCounter returns the amount of pending work in a named source.
// Registering a new queue is one RegisterWorkSource call — a new check type is
// not needed just because the queue is different.
type WorkSourceCounter func(ctx context.Context, projectID string) (int, error)

var (
	triggerChecksMu sync.RWMutex
	triggerChecks   = map[string]TriggerCheck{}

	workSourcesMu sync.RWMutex
	workSources   = map[string]WorkSourceCounter{}
)

// RegisterTriggerCheck adds a check to the process-wide registry. Registering a
// duplicate name is a programming error and panics: silently replacing a check
// would make an agent's stored config mean something different after a restart.
func RegisterTriggerCheck(c TriggerCheck) {
	if c == nil {
		panic("agents: RegisterTriggerCheck(nil)")
	}
	name := c.Name()
	if name == "" {
		panic("agents: RegisterTriggerCheck with an empty name")
	}
	triggerChecksMu.Lock()
	defer triggerChecksMu.Unlock()
	if _, exists := triggerChecks[name]; exists {
		panic("agents: duplicate trigger check registration: " + name)
	}
	triggerChecks[name] = c
}

// LookupTriggerCheck resolves a registered check by name.
func LookupTriggerCheck(name string) (TriggerCheck, bool) {
	triggerChecksMu.RLock()
	defer triggerChecksMu.RUnlock()
	c, ok := triggerChecks[name]
	return c, ok
}

// RegisteredTriggerCheckNames returns the known check names, sorted, for error
// messages that tell the caller what it might have meant.
func RegisteredTriggerCheckNames() []string {
	triggerChecksMu.RLock()
	defer triggerChecksMu.RUnlock()
	names := make([]string, 0, len(triggerChecks))
	for name := range triggerChecks {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// RegisteredWorkSourceNames returns the registered pending-work source names,
// sorted. It is the work-source sibling of RegisteredTriggerCheckNames: the
// trigger-metadata read endpoint and write-time error messages both enumerate
// the one registry, so neither can drift from what RegisterWorkSource stored.
func RegisteredWorkSourceNames() []string {
	workSourcesMu.RLock()
	defer workSourcesMu.RUnlock()
	names := make([]string, 0, len(workSources))
	for name := range workSources {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// RegisterWorkSource adds a named pending-work counter. Duplicate registration
// panics for the same reason as RegisterTriggerCheck.
func RegisterWorkSource(name string, counter WorkSourceCounter) {
	if name == "" || counter == nil {
		panic("agents: RegisterWorkSource requires a name and a counter")
	}
	workSourcesMu.Lock()
	defer workSourcesMu.Unlock()
	if _, exists := workSources[name]; exists {
		panic("agents: duplicate work source registration: " + name)
	}
	workSources[name] = counter
}

// LookupWorkSource resolves a registered pending-work counter by name.
func LookupWorkSource(name string) (WorkSourceCounter, bool) {
	workSourcesMu.RLock()
	defer workSourcesMu.RUnlock()
	c, ok := workSources[name]
	return c, ok
}

func mustSchema[T any]() *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(fmt.Sprintf("agents: trigger check params schema: %v", err))
	}
	return s
}

var (
	pendingWorkMinSchema = mustSchema[pendingWorkMinParams]()
	timeWindowSchema     = mustSchema[timeWindowParams]()
)

func init() {
	RegisterTriggerCheck(pendingWorkMinCheck{})
	RegisterTriggerCheck(timeWindowCheck{})
}

// strictDecode decodes raw into v, rejecting unknown fields so a typo in a
// params object is a write error rather than an ignored field.
func strictDecode(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// --- pending_work_min -------------------------------------------------------

type pendingWorkMinParams struct {
	Source string `json:"source" jsonschema:"named pending-work source"`
	Min    int    `json:"min" jsonschema:"minimum pending count that allows a run"`
}

type pendingWorkMinCheck struct{}

func (pendingWorkMinCheck) Name() string                     { return TriggerCheckPendingWorkMin }
func (pendingWorkMinCheck) ParamsSchema() *jsonschema.Schema { return pendingWorkMinSchema }
func (pendingWorkMinCheck) NewParams() any                   { return &pendingWorkMinParams{} }

func (pendingWorkMinCheck) ValidateParams(raw json.RawMessage) error {
	var p pendingWorkMinParams
	if err := strictDecode(raw, &p); err != nil {
		return err
	}
	if p.Source == "" {
		return fmt.Errorf("source is required")
	}
	if _, ok := LookupWorkSource(p.Source); !ok {
		return fmt.Errorf("unknown work source %q", p.Source)
	}
	if p.Min < 0 {
		return fmt.Errorf("min must be >= 0")
	}
	return nil
}

func (c pendingWorkMinCheck) Evaluate(ctx context.Context, raw json.RawMessage, scope CheckScope) (CheckResult, error) {
	var p pendingWorkMinParams
	if err := strictDecode(raw, &p); err != nil {
		return CheckResult{}, fmt.Errorf("decode params: %w", err)
	}
	// min<=0 is a documented always-fire: it says "any amount of work, including
	// none", which is the identity for an `any` mode and a no-op for `all`.
	if p.Min <= 0 {
		return CheckResult{Fire: true, Detail: fmt.Sprintf("%s(%s): min<=0 always fires", c.Name(), p.Source)}, nil
	}
	counter, ok := LookupWorkSource(p.Source)
	if !ok {
		return CheckResult{}, fmt.Errorf("unknown work source %q", p.Source)
	}
	n, err := counter(ctx, scope.ProjectID)
	if err != nil {
		return CheckResult{}, fmt.Errorf("count %s: %w", p.Source, err)
	}
	return CheckResult{
		Fire:   n >= p.Min,
		Detail: fmt.Sprintf("%s(%s)=%d (min %d)", c.Name(), p.Source, n, p.Min),
	}, nil
}

// --- time_window ------------------------------------------------------------

type timeWindowParams struct {
	From string `json:"from" jsonschema:"start of the window, HH:MM"`
	To   string `json:"to" jsonschema:"end of the window, HH:MM (exclusive)"`
	TZ   string `json:"tz,omitempty" jsonschema:"IANA time zone; UTC when absent"`
}

type timeWindowCheck struct{}

func (timeWindowCheck) Name() string                     { return TriggerCheckTimeWindow }
func (timeWindowCheck) ParamsSchema() *jsonschema.Schema { return timeWindowSchema }
func (timeWindowCheck) NewParams() any                   { return &timeWindowParams{} }

func (timeWindowCheck) ValidateParams(raw json.RawMessage) error {
	var p timeWindowParams
	if err := strictDecode(raw, &p); err != nil {
		return err
	}
	from, err := parseHourMinute(p.From)
	if err != nil {
		return fmt.Errorf("from: %w", err)
	}
	to, err := parseHourMinute(p.To)
	if err != nil {
		return fmt.Errorf("to: %w", err)
	}
	if from == to {
		// A zero-length window never fires, which is exactly the silent
		// dead-condition failure this validator exists to prevent. A caller who
		// wants "always" should omit the check.
		return fmt.Errorf("from and to must differ (a zero-length window never fires)")
	}
	if _, err := loadLocation(p.TZ); err != nil {
		return err
	}
	return nil
}

func (c timeWindowCheck) Evaluate(_ context.Context, raw json.RawMessage, scope CheckScope) (CheckResult, error) {
	var p timeWindowParams
	if err := strictDecode(raw, &p); err != nil {
		return CheckResult{}, fmt.Errorf("decode params: %w", err)
	}
	from, err := parseHourMinute(p.From)
	if err != nil {
		return CheckResult{}, fmt.Errorf("from: %w", err)
	}
	to, err := parseHourMinute(p.To)
	if err != nil {
		return CheckResult{}, fmt.Errorf("to: %w", err)
	}
	loc, err := loadLocation(p.TZ)
	if err != nil {
		return CheckResult{}, err
	}

	local := scope.now().In(loc)
	minute := local.Hour()*60 + local.Minute()
	var fire bool
	if from <= to {
		fire = minute >= from && minute < to
	} else {
		// The window wraps midnight (e.g. 22:00 -> 06:00).
		fire = minute >= from || minute < to
	}
	return CheckResult{
		Fire:   fire,
		Detail: fmt.Sprintf("%s(%s-%s %s)=%02d:%02d", c.Name(), p.From, p.To, loc, local.Hour(), local.Minute()),
	}, nil
}

// parseHourMinute parses an "HH:MM" clock value as minutes since midnight.
func parseHourMinute(s string) (int, error) {
	if len(s) != 5 || s[2] != ':' {
		return 0, fmt.Errorf("must be HH:MM, got %q", s)
	}
	hour, err := parseTwoDigits(s[0:2])
	if err != nil {
		return 0, fmt.Errorf("must be HH:MM, got %q", s)
	}
	minute, err := parseTwoDigits(s[3:5])
	if err != nil || minute > 59 || hour > 23 {
		return 0, fmt.Errorf("must be a valid HH:MM, got %q", s)
	}
	return hour*60 + minute, nil
}

func parseTwoDigits(s string) (int, error) {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return 0, fmt.Errorf("not two digits")
	}
	return int(s[0]-'0')*10 + int(s[1]-'0'), nil
}

func loadLocation(tz string) (*time.Location, error) {
	if tz == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("unknown time zone %q: %w", tz, err)
	}
	return loc, nil
}

// --- parsing and validation -------------------------------------------------

// ParseTriggerCondition normalises a stored config value (a map from JSONB, or a
// typed struct from a caller) into a TriggerCondition. It returns (nil, nil) for
// an absent or empty condition.
func ParseTriggerCondition(v any) (*TriggerCondition, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode triggerCondition: %w", err)
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var cond TriggerCondition
	if err := json.Unmarshal(raw, &cond); err != nil {
		return nil, fmt.Errorf("decode triggerCondition: %w", err)
	}
	if len(cond.Checks) == 0 {
		return nil, nil
	}
	return &cond, nil
}

// ParseTriggerCondition reads the agent's declared condition. A nil agent or a
// missing key yields (nil, nil).
func (a *Agent) ParseTriggerCondition() (*TriggerCondition, error) {
	if a == nil || a.Config == nil {
		return nil, nil
	}
	return ParseTriggerCondition(a.Config[triggerConditionConfigKey])
}

// HasTriggerCondition reports whether the agent declares a non-empty condition.
// A stored condition that fails to parse counts as absent here; evaluation fails
// open on it separately.
func (a *Agent) HasTriggerCondition() bool {
	if a == nil {
		return false
	}
	return HasTriggerConditionConfig(a.Config)
}

// HasTriggerConditionConfig reports whether a config blob declares a non-empty
// triggerCondition.
func HasTriggerConditionConfig(cfg map[string]any) bool {
	if cfg == nil {
		return false
	}
	cond, err := ParseTriggerCondition(cfg[triggerConditionConfigKey])
	return err == nil && cond != nil
}

// ValidateTriggerCondition rejects malformed conditions at write time. An
// unknown check type or work source is a hard error: an agent whose condition
// can never fire looks healthy and does nothing, which is the worst failure
// mode this feature can have.
func ValidateTriggerCondition(v any) error {
	cond, err := ParseTriggerCondition(v)
	if err != nil {
		return err
	}
	if cond == nil {
		return nil
	}
	mode := cond.Mode
	if mode == "" {
		mode = TriggerConditionModeAll
	}
	if mode != TriggerConditionModeAll && mode != TriggerConditionModeAny {
		return fmt.Errorf("triggerCondition.mode must be %q or %q, got %q",
			TriggerConditionModeAll, TriggerConditionModeAny, cond.Mode)
	}
	for i, spec := range cond.Checks {
		if spec.Type == "" {
			return fmt.Errorf("triggerCondition.checks[%d].type is required", i)
		}
		check, ok := LookupTriggerCheck(spec.Type)
		if !ok {
			return fmt.Errorf("triggerCondition.checks[%d]: unknown check type %q (known: %s)",
				i, spec.Type, strings.Join(RegisteredTriggerCheckNames(), ", "))
		}
		if err := validateCheckParams(check, spec.Params); err != nil {
			return fmt.Errorf("triggerCondition.checks[%d] (%s): %w", i, spec.Type, err)
		}
		switch spec.OnError {
		case "", TriggerCheckOnErrorProceed, TriggerCheckOnErrorSkip:
		default:
			return fmt.Errorf("triggerCondition.checks[%d] (%s).onError must be %q or %q, got %q",
				i, spec.Type, TriggerCheckOnErrorProceed, TriggerCheckOnErrorSkip, spec.OnError)
		}
	}
	return nil
}

func validateCheckParams(check TriggerCheck, raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = json.RawMessage("{}")
	}
	var inst any
	if err := json.Unmarshal(trimmed, &inst); err != nil {
		return fmt.Errorf("params is not valid JSON: %w", err)
	}
	if _, ok := inst.(map[string]any); !ok {
		return fmt.Errorf("params must be a JSON object")
	}
	resolved, err := check.ParamsSchema().Resolve(nil)
	if err != nil {
		return fmt.Errorf("internal: invalid params schema: %w", err)
	}
	if err := resolved.Validate(inst); err != nil {
		return err
	}
	if v, ok := check.(triggerCheckWriteValidator); ok {
		if err := v.ValidateParams(trimmed); err != nil {
			return err
		}
	}
	return nil
}

// ParseConcurrencyConfig normalises a stored concurrency value, applying the
// single-flight default (max 1, overlap skip) for absent or partial config.
func ParseConcurrencyConfig(v any) (AgentConcurrencyConfig, error) {
	cfg := defaultConcurrencyConfig()
	if v == nil {
		return cfg, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return cfg, fmt.Errorf("encode concurrency: %w", err)
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return cfg, nil
	}
	var stored AgentConcurrencyConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&stored); err != nil {
		return cfg, fmt.Errorf("decode concurrency: %w", err)
	}
	if stored.MaxConcurrentRuns < 0 {
		return cfg, fmt.Errorf("concurrency.maxConcurrentRuns must be >= 1, got %d", stored.MaxConcurrentRuns)
	}
	if stored.MaxConcurrentRuns > 0 {
		cfg.MaxConcurrentRuns = stored.MaxConcurrentRuns
	}
	if stored.OnOverlap != "" {
		cfg.OnOverlap = stored.OnOverlap
	}
	switch cfg.OnOverlap {
	case ConcurrencyOnOverlapSkip, ConcurrencyOnOverlapParallel:
	default:
		return cfg, fmt.Errorf("concurrency.onOverlap must be %q or %q, got %q",
			ConcurrencyOnOverlapSkip, ConcurrencyOnOverlapParallel, cfg.OnOverlap)
	}
	return cfg, nil
}

// ValidateConcurrencyConfig rejects a malformed concurrency block at write time
// for the same reason conditions are validated: a typo must not silently change
// scheduling behaviour.
func ValidateConcurrencyConfig(v any) error {
	_, err := ParseConcurrencyConfig(v)
	return err
}

// ValidateAgentConfig validates the scheduling-relevant parts of an agent
// config: the trigger condition and the concurrency block. Every write path that
// can persist an agent config (REST create/update, the MCP tool, blueprint
// apply) goes through this one function, so the three cannot drift apart and
// an agent cannot be stored in a shape the runtime would silently ignore.
func ValidateAgentConfig(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	if err := ValidateTriggerCondition(cfg[triggerConditionConfigKey]); err != nil {
		return err
	}
	return ValidateConcurrencyConfig(cfg[concurrencyConfigKey])
}

// ConcurrencyConfig returns the agent's effective concurrency settings. A stored
// value that fails to parse falls back to the safe default (single-flight) —
// write-time validation makes that unreachable for new configs.
func (a *Agent) ConcurrencyConfig() AgentConcurrencyConfig {
	if a == nil || a.Config == nil {
		return defaultConcurrencyConfig()
	}
	cfg, err := ParseConcurrencyConfig(a.Config[concurrencyConfigKey])
	if err != nil {
		return defaultConcurrencyConfig()
	}
	return cfg
}

// --- evaluation -------------------------------------------------------------

// EvaluateTriggerCondition reports whether the agent's declared condition allows
// a run. A nil or empty condition always allows. Checks short-circuit: in "all"
// mode the first non-firing check blocks; in "any" mode the first firing check
// allows. Evaluation errors fail open (the check passes) unless the check sets
// onError:"skip".
func EvaluateTriggerCondition(ctx context.Context, agent *Agent, scope CheckScope) (allowed bool, reason string) {
	if agent == nil {
		return true, ""
	}
	cond, err := agent.ParseTriggerCondition()
	if err != nil {
		// The value was accepted at write time under an older binary, or edited
		// outside the API. Refusing to run the agent for ever is worse than a
		// redundant run, so fail open loudly.
		scope.log().Warn("could not parse triggerCondition; running anyway",
			slog.String("agent_id", agent.ID),
			slog.String("error", err.Error()),
		)
		return true, ""
	}
	return evaluateCondition(ctx, cond, scope)
}

func evaluateCondition(ctx context.Context, cond *TriggerCondition, scope CheckScope) (bool, string) {
	if cond == nil || len(cond.Checks) == 0 {
		return true, ""
	}
	mode := cond.Mode
	if mode == "" {
		mode = TriggerConditionModeAll
	}

	var details []string
	for _, spec := range cond.Checks {
		check, ok := LookupTriggerCheck(spec.Type)
		if !ok {
			// Unreachable for a write-validated config; fail open if a legacy row
			// carries an unknown type.
			scope.log().Warn("unknown trigger check type; treating as passed",
				slog.String("agent_id", scope.AgentID),
				slog.String("check", spec.Type),
			)
			continue
		}
		params := spec.Params
		if len(bytes.TrimSpace(params)) == 0 {
			params = json.RawMessage("{}")
		}
		result, err := check.Evaluate(ctx, params, scope)
		if err != nil {
			if spec.OnError == TriggerCheckOnErrorSkip {
				return false, fmt.Sprintf("condition: %s errored: %v", spec.Type, err)
			}
			scope.log().Warn("trigger check failed; failing open",
				slog.String("agent_id", scope.AgentID),
				slog.String("check", spec.Type),
				slog.String("error", err.Error()),
			)
			result = CheckResult{Fire: true, Detail: spec.Type + ": evaluation error (failed open)"}
		}

		switch mode {
		case TriggerConditionModeAny:
			if result.Fire {
				return true, ""
			}
			details = append(details, result.Detail)
		default: // all
			if !result.Fire {
				return false, "condition: " + result.Detail
			}
		}
	}

	// Only reachable in "any" mode: nothing fired.
	return false, "condition: no check fired (" + strings.Join(details, "; ") + ")"
}

// --- minimum cron interval --------------------------------------------------

// MinCronIntervalForConfig returns the effective minimum cron interval for an
// agent config: an explicit safeguard always wins, otherwise a conditional agent
// gets the lower floor because its idle tick is nearly free.
func MinCronIntervalForConfig(cfg map[string]any, configured int) int {
	if configured > 0 {
		return configured
	}
	if HasTriggerConditionConfig(cfg) {
		return ConditionalMinCronIntervalMinutes
	}
	return DefaultMinCronIntervalMinutes
}

// MinCronIntervalForAgent is MinCronIntervalForConfig for an Agent row.
func MinCronIntervalForAgent(agent *Agent, configured int) int {
	if agent == nil {
		return MinCronIntervalForConfig(nil, configured)
	}
	return MinCronIntervalForConfig(agent.Config, configured)
}

// --- trigger gate -----------------------------------------------------------

// TriggerGateOutcome is the result of applying the trigger guards before a run
// starts.
type TriggerGateOutcome struct {
	Suppressed bool
	RunID      string
	Reason     string
}

// gateTrigger applies the declared triggerCondition — and, when
// checkSingleFlight is set, the single-flight guard — to a trigger about to
// start. A suppression is recorded as an already-terminal skipped run so the
// reason is observable from agent-run list.
//
// The single-flight check comes first because it is the cheaper, coarser
// answer: if a run is already in flight there is no point evaluating checks.
func gateTrigger(ctx context.Context, repo *Repository, agent *Agent, projectID, triggerSource string, checkSingleFlight bool, log *slog.Logger) TriggerGateOutcome {
	if agent == nil || repo == nil {
		return TriggerGateOutcome{}
	}
	if log == nil {
		log = slog.Default()
	}

	if checkSingleFlight {
		if outcome, blocked := gateSingleFlight(ctx, repo, agent, triggerSource, log); blocked {
			return outcome
		}
	}

	scope := CheckScope{ProjectID: projectID, AgentID: agent.ID, Now: time.Now(), Log: log}
	allowed, reason := EvaluateTriggerCondition(ctx, agent, scope)
	if allowed {
		return TriggerGateOutcome{}
	}

	outcome := TriggerGateOutcome{Suppressed: true, Reason: reason}
	run, err := repo.RecordSkippedRun(ctx, agent.ID, triggerSource, reason)
	if err != nil {
		log.Warn("could not record skipped run",
			slog.String("agent_id", agent.ID),
			slog.String("reason", reason),
			slog.String("error", err.Error()),
		)
	} else if run != nil {
		outcome.RunID = run.ID
	}
	log.Info("skipping trigger: condition not met",
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("trigger_source", triggerSource),
		slog.String("reason", reason),
	)
	return outcome
}

// gateSingleFlight suppresses a scheduled tick while the agent already has
// maxConcurrentRuns active runs. The guard is a database read, not an in-process
// wrapper, because the scheduler runs more than one replica.
//
// The read is the cheap pre-filter, not the guarantee: two replicas can both
// pass it in the same instant. The binding claim is taken atomically while the
// run row is inserted (see WorkLeaseRequest / CreateRunWithOptions); this
// function just keeps the common, uncontended case from creating a run at all.
func gateSingleFlight(ctx context.Context, repo *Repository, agent *Agent, triggerSource string, log *slog.Logger) (TriggerGateOutcome, bool) {
	cfg := agent.ConcurrencyConfig()
	if cfg.OnOverlap == ConcurrencyOnOverlapParallel {
		return TriggerGateOutcome{}, false
	}

	activeIDs, err := repo.ActiveRunIDsForAgent(ctx, agent.ID, cfg.MaxConcurrentRuns)
	if err != nil {
		// Fail open: a transient read failure must not stall a pipeline. This
		// matches the queue-depth backpressure's behaviour.
		log.Warn("could not check active runs for single-flight; proceeding",
			slog.String("agent_id", agent.ID),
			slog.String("error", err.Error()),
		)
		return TriggerGateOutcome{}, false
	}
	if len(activeIDs) < cfg.MaxConcurrentRuns {
		return TriggerGateOutcome{}, false
	}

	reason := fmt.Sprintf("concurrency: run %s still active (max %d concurrent)", activeIDs[0], cfg.MaxConcurrentRuns)
	outcome := TriggerGateOutcome{Suppressed: true, Reason: reason}
	run, err := repo.RecordSkippedRun(ctx, agent.ID, triggerSource, reason)
	if err != nil {
		log.Warn("could not record skipped run",
			slog.String("agent_id", agent.ID),
			slog.String("reason", reason),
			slog.String("error", err.Error()),
		)
	} else if run != nil {
		outcome.RunID = run.ID
	}
	log.Info("skipping scheduled tick: previous run still active",
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("blocking_run_id", activeIDs[0]),
		slog.Int("max_concurrent_runs", cfg.MaxConcurrentRuns),
	)
	return outcome, true
}

// recordWorkLeaseSkip records the losing dispatch when the hard claim at run
// creation refuses it. Unlike gateSingleFlight this outcome is not a guess, so
// the skipped run names the actual holder returned by the claim.
func recordWorkLeaseSkip(ctx context.Context, repo *Repository, agent *Agent, triggerSource string, held *WorkLeaseHeldError, log *slog.Logger) TriggerGateOutcome {
	if log == nil {
		log = slog.Default()
	}
	reason := fmt.Sprintf("concurrency: run %s still active (max %d concurrent)",
		held.HolderRunID, held.MaxConcurrent)
	outcome := TriggerGateOutcome{Suppressed: true, Reason: reason}
	run, err := repo.RecordSkippedRun(ctx, agent.ID, triggerSource, reason)
	if err != nil {
		log.Warn("could not record skipped run",
			slog.String("agent_id", agent.ID),
			slog.String("reason", reason),
			slog.String("error", err.Error()),
		)
	} else if run != nil {
		outcome.RunID = run.ID
	}
	log.Info("skipping scheduled tick: work lease held",
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("holder_run_id", held.HolderRunID),
		slog.Int("max_concurrent_runs", held.MaxConcurrent),
	)
	return outcome
}

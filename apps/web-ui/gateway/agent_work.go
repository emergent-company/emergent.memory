package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/labstack/echo/v4"
)

// Work section keys. Work is a top-level agent section with two subpages.
const (
	workSectionBoard    = "board"
	workSectionSettings = "settings"
)

// uiAgentWork redirects the bare Work route to its Board subpage.
func (s *Server) uiAgentWork(c echo.Context) error {
	return c.Redirect(308, "/work/settings?agent="+url.QueryEscape(c.Param("id")))
}

// uiAgentWorkSection redirects agent Work routes into the global Work settings.
func (s *Server) uiAgentWorkSection(c echo.Context) error {
	return c.Redirect(308, "/work/settings?agent="+url.QueryEscape(c.Param("id")))
}

// EffectiveStatusForType resolves the phase map for an object type from the
// per-type rule, then the agent-level map, then the built-in defaults.
func (w *AgentWorkConfig) EffectiveStatusForType(objectType string) AgentWorkStatusConfig {
	s := AgentWorkStatusConfig{}
	if w != nil {
		s = w.Status
		if r := w.RuleFor(objectType); r != nil && r.Status != nil {
			s = *r.Status
		}
	}
	if s.Ready == "" {
		s.Ready = "ready"
	}
	if s.InProgress == "" {
		s.InProgress = "in_progress"
	}
	if s.Review == "" {
		s.Review = "review"
	}
	if s.Revision == "" {
		s.Revision = "revision"
	}
	if s.Blocked == "" {
		s.Blocked = "blocked"
	}
	if s.Cancelled == "" {
		s.Cancelled = "cancelled"
	}
	if s.Done == "" {
		s.Done = "done"
	}
	return s
}

// uiAgentWorkUpdateSettings persists the Work Settings form: scope, per-type
// rules, and guardrails.
func (s *Server) uiAgentWorkUpdateSettings(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	def, err := s.memory.GetAgentDefinition(ctx, id)
	if err != nil {
		return redirectWithError(c, "/agents/"+url.PathEscape(id)+"/work/"+workSectionSettings, err)
	}
	if err := c.Request().ParseForm(); err != nil {
		return redirectWithError(c, "/agents/"+url.PathEscape(id)+"/work/"+workSectionSettings, err)
	}
	deriveDelegation(def)
	if err := applyAgentGraphSection(def, c); err != nil {
		return redirectWithError(c, "/agents/"+url.PathEscape(id)+"/work/"+workSectionSettings, err)
	}
	if err := applyAgentWorkRulesSection(def, c); err != nil {
		return redirectWithError(c, "/agents/"+url.PathEscape(id)+"/work/"+workSectionSettings, err)
	}
	if compiled, err := s.memory.GetCompiledTypes(ctx); err == nil {
		if err := validateGatewayWorkRules(def, compiled); err != nil {
			return redirectWithError(c, "/agents/"+url.PathEscape(id)+"/work/"+workSectionSettings, err)
		}
	}
	if err := applyDelegation(def); err != nil {
		return redirectWithError(c, "/agents/"+url.PathEscape(id)+"/work/"+workSectionSettings, err)
	}
	if _, err := s.memory.UpdateAgentDefinition(ctx, id, def); err != nil {
		return redirectWithError(c, "/agents/"+url.PathEscape(id)+"/work/"+workSectionSettings, err)
	}
	redirectAfterMutation(c, "/agents/"+url.PathEscape(id)+"/work/"+workSectionSettings+"?updated=1")
	return nil
}

// applyAgentWorkRulesSection maps the Work Settings form onto the definition:
// agent-level guardrails/default phase map plus per-type rules.
func applyAgentWorkRulesSection(def *AgentDefinition, c echo.Context) error {
	if def.WorkConfig == nil {
		def.WorkConfig = &AgentWorkConfig{}
	}
	wc := def.WorkConfig

	wc.Status.Ready = strings.TrimSpace(c.FormValue("workStatus.ready"))
	wc.Status.InProgress = strings.TrimSpace(c.FormValue("workStatus.inProgress"))
	wc.Status.Review = strings.TrimSpace(c.FormValue("workStatus.review"))
	wc.Status.Revision = strings.TrimSpace(c.FormValue("workStatus.revision"))
	wc.Status.Blocked = strings.TrimSpace(c.FormValue("workStatus.blocked"))
	wc.Status.Cancelled = strings.TrimSpace(c.FormValue("workStatus.cancelled"))
	wc.Status.Done = strings.TrimSpace(c.FormValue("workStatus.done"))

	wc.RequiresReview = lastFormBool(c, "workRequiresReview")
	var err error
	if wc.FailureLimit, err = workIntField(c, "failureLimit", "Failure limit", 0); err != nil {
		return err
	}
	if wc.RevisionLimit, err = workIntField(c, "revisionLimit", "Revision limit", 0); err != nil {
		return err
	}
	if wc.RetryPolicy.MaxAttempts, err = workIntField(c, "maxAttempts", "Max attempts", 1); err != nil {
		return err
	}
	if wc.RetryPolicy.InitialIntervalMS, err = workIntField(c, "initialIntervalMs", "Initial interval", 0); err != nil {
		return err
	}
	if wc.RetryPolicy.BackoffCoefficient, err = workFloatField(c, "backoffCoefficient", "Backoff coefficient", 1); err != nil {
		return err
	}
	if wc.RetryPolicy.MaxIntervalMS, err = workIntField(c, "maxIntervalMs", "Max interval", 0); err != nil {
		return err
	}
	wc.WorkContract.RequireArtifacts = lastFormBool(c, "workRequireArtifacts")
	wc.WorkContract.RequiredDeliverableTypes = splitCSV(c.FormValue("requiredDeliverableType"))

	rules, err := parseObjectRules(c)
	if err != nil {
		return err
	}
	wc.ObjectRules = rules
	if len(rules) > 0 {
		wc.TriggerStatuses = nil
	} else {
		wc.TriggerStatuses = splitCSV(c.FormValue("triggerStatus"))
	}
	return nil
}

// parseObjectRules reads the repeated rule rows. Each rendered type submits a
// hidden ruleType marker plus its rule-<type>-* fields.
func parseObjectRules(c echo.Context) ([]AgentObjectRule, error) {
	types := c.Request().Form["ruleType"]
	var out []AgentObjectRule
	seen := map[string]bool{}
	for _, t := range types {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		r := AgentObjectRule{ObjectType: t}
		r.Fields = splitCSV(c.FormValue("rule-" + t + "-fields"))
		create := lastFormBool(c, "rule-"+t+"-create")
		update := lastFormBool(c, "rule-"+t+"-update")
		del := lastFormBool(c, "rule-"+t+"-delete")
		r.CanCreate, r.CanUpdate, r.CanDelete = &create, &update, &del
		if st := parseRuleStatus(c, t); st != nil {
			r.Status = st
		}
		r.Triggers = parseRuleTriggers(c.FormValue("rule-" + t + "-triggers"))
		rawInvocation := c.FormValue("rule-" + t + "-invocation")
		if strings.TrimSpace(rawInvocation) == "" {
			// Older rendered forms used the generic field name; keep them working.
			rawInvocation = c.FormValue("ruleInvocation")
		}
		invocation, invErr := parseRuleInvocation(rawInvocation)
		if invErr != nil {
			return nil, fmt.Errorf("%s invocation: %w", t, invErr)
		}
		if invocation != nil {
			for i := range r.Triggers {
				r.Triggers[i].Invocation = invocation
			}
		}
		r.Transitions = parseRuleTransitions(c.FormValue("rule-" + t + "-transitions"))
		if ruleHasConfig(r) {
			out = append(out, r)
		}
	}
	return out, nil
}

// ruleHasConfig reports whether a parsed row carries non-default configuration.
// Untouched rows are dropped so saving the form cannot silently flip a legacy
// agent into rules-based pickup with no triggers.
func ruleHasConfig(r AgentObjectRule) bool {
	hasInvocation := false
	for _, tr := range r.Triggers {
		if tr.Invocation != nil {
			hasInvocation = true
			break
		}
	}
	if r.Status != nil || len(r.Fields) > 0 || len(r.Triggers) > 0 || len(r.Transitions) > 0 || hasInvocation {
		return true
	}
	for _, f := range []*bool{r.CanCreate, r.CanUpdate, r.CanDelete} {
		if f != nil && !*f {
			return true
		}
	}
	return false
}

// parseRuleStatus builds a per-type phase map override, or nil when every field
// is blank (inherit the agent-level map).
func parseRuleStatus(c echo.Context, objectType string) *AgentWorkStatusConfig {
	prefix := "rule-" + objectType + "-status-"
	vals := AgentWorkStatusConfig{
		Ready:      strings.TrimSpace(c.FormValue(prefix + "ready")),
		InProgress: strings.TrimSpace(c.FormValue(prefix + "inProgress")),
		Review:     strings.TrimSpace(c.FormValue(prefix + "review")),
		Revision:   strings.TrimSpace(c.FormValue(prefix + "revision")),
		Blocked:    strings.TrimSpace(c.FormValue(prefix + "blocked")),
		Cancelled:  strings.TrimSpace(c.FormValue(prefix + "cancelled")),
		Done:       strings.TrimSpace(c.FormValue(prefix + "done")),
	}
	if vals == (AgentWorkStatusConfig{}) {
		return nil
	}
	return &vals
}

// parseRuleTriggers parses "status | prompt" lines, one trigger per line.
func parseRuleTriggers(raw string) []AgentWorkTrigger {
	var out []AgentWorkTrigger
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		status, prompt, _ := strings.Cut(line, "|")
		status = strings.TrimSpace(status)
		if status == "" {
			continue
		}
		out = append(out, AgentWorkTrigger{Status: status, Prompt: strings.TrimSpace(prompt)})
	}
	return out
}

// parseRuleTransitions parses "from -> to" lines.
func parseRuleTransitions(raw string) []AgentTransition {
	var out []AgentTransition
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		from, to, ok := strings.Cut(line, "->")
		if !ok {
			continue
		}
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if from == "" || to == "" {
			continue
		}
		out = append(out, AgentTransition{From: from, To: to})
	}
	return out
}

// reviewLaneObjectType is the object type the source review gate mints one lane
// per required reviewer from (sources.ensureReviewLanes). A review rule works
// that lane, so it cannot be authored on another type.
const reviewLaneObjectType = "GitHubReviewLane"

// validateGatewayWorkRules checks rules against the compiled type vocabulary and
// rejects non-pickup trigger statuses.
func validateGatewayWorkRules(def *AgentDefinition, compiled *CompiledSchemaTypes) error {
	if def == nil || def.WorkConfig == nil || len(def.WorkConfig.ObjectRules) == 0 {
		return nil
	}
	types := map[string]CompiledType{}
	if compiled != nil {
		for _, t := range visibleCompiledTypes(compiled.ObjectTypes) {
			types[t.Name] = t
		}
	}
	reviewRows := 0
	firstReviewType := ""
	for _, r := range def.WorkConfig.ObjectRules {
		if r.ObjectType == "" {
			return fmt.Errorf("object type is required for every rule row")
		}
		ct, ok := types[r.ObjectType]
		if !ok {
			return fmt.Errorf("%s: unknown object type", r.ObjectType)
		}
		allowed := map[string]bool{}
		for _, s := range ct.AllowedStatuses {
			allowed[s] = true
		}
		st := def.WorkConfig.EffectiveStatusForType(r.ObjectType)
		nonPickup := map[string]string{
			st.InProgress: "in-progress",
			st.Review:     "review",
			st.Revision:   "revision",
			st.Blocked:    "blocked",
			st.Cancelled:  "cancelled",
			st.Done:       "done",
		}
		seen := map[string]bool{}
		for _, tr := range r.Triggers {
			if phase, bad := nonPickup[tr.Status]; bad {
				return fmt.Errorf("%s: %q is the agent's %s status and cannot be a pickup trigger", r.ObjectType, tr.Status, phase)
			}
			if len(allowed) > 0 && !allowed[tr.Status] {
				return fmt.Errorf("%s: trigger status %q is not in the type's allowed statuses", r.ObjectType, tr.Status)
			}
			if seen[tr.Status] {
				return fmt.Errorf("%s: trigger status %q is declared more than once", r.ObjectType, tr.Status)
			}
			seen[tr.Status] = true
		}
		for _, t := range r.Transitions {
			if t.From == "" || t.To == "" || t.From == t.To {
				return fmt.Errorf("%s: transition edges require two different statuses", r.ObjectType)
			}
			if len(allowed) > 0 && (!allowed[t.From] || !allowed[t.To]) {
				return fmt.Errorf("%s: transition %q → %q uses a status outside the type's allowed statuses", r.ObjectType, t.From, t.To)
			}
		}
		if len(r.Fields) > 0 {
			props := compiledTypePropertyNames(ct)
			for _, f := range r.Fields {
				if len(props) > 0 && !props[f] {
					return fmt.Errorf("%s: writable field %q is not a declared property of the type", r.ObjectType, f)
				}
			}
		}
		if r.Review != nil {
			reviewRows++
			if reviewRows > 1 {
				return fmt.Errorf("only one rule may review a parent object (already %q, then %q)", firstReviewType, r.ObjectType)
			}
			firstReviewType = r.ObjectType
			if len(r.Triggers) == 0 {
				return fmt.Errorf("%s: a review rule requires a pickup trigger, or the reviewer is never woken", r.ObjectType)
			}
			if strings.TrimSpace(r.Review.SubjectType) == "" {
				return fmt.Errorf("%s: a review rule requires the object type it reviews", r.ObjectType)
			}
			if r.ObjectType != reviewLaneObjectType {
				return fmt.Errorf("%s: a review rule must use the review lane object type (%s), because that is the item the gate gives the reviewer", r.ObjectType, reviewLaneObjectType)
			}
			if err := validateGatewayPropertyMatches(r.ObjectType, "review condition", r.Review.Match); err != nil {
				return err
			}
		}
		if err := validateGatewayPropertyMatches(r.ObjectType, "condition", r.Match); err != nil {
			return err
		}
	}
	return nil
}

// validateGatewayPropertyMatches checks one rule's value predicates: every
// predicate needs a property path and a supported operator, and equals/contains
// need a value to compare against.
func validateGatewayPropertyMatches(objectType, label string, matches []ReactionPropertyMatch) error {
	for _, m := range matches {
		if strings.TrimSpace(m.Path) == "" {
			return fmt.Errorf("%s: a %s requires a property path", objectType, label)
		}
		op := strings.ToLower(strings.TrimSpace(m.Operator))
		switch op {
		case "", "equals", "eq", "contains", "exists":
		default:
			return fmt.Errorf("%s: %s operator %q must be equals, contains or exists", objectType, label, m.Operator)
		}
		if op != "exists" && matchValueMissing(m.Value) {
			return fmt.Errorf("%s: %s %q needs a value; write the property alone to mean \"is set\"", objectType, label, m.Path)
		}
	}
	return nil
}

// matchValueMissing reports whether a condition has nothing to compare against.
// A numeric or boolean zero is a real value; only nil and a blank string mean
// the operator was left without one.
func matchValueMissing(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	}
	return false
}

// compiledTypePropertyNames extracts the top-level property names from a
// compiled type's Properties JSON.
func compiledTypePropertyNames(t CompiledType) map[string]bool {
	out := map[string]bool{}
	if len(t.Properties) == 0 {
		return out
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(t.Properties, &m); err != nil {
		return out
	}
	for k := range m {
		out[k] = true
	}
	return out
}

// workConfigOf returns the definition's work config, or a zero value.
func workConfigOf(def *AgentDefinition) AgentWorkConfig {
	if def == nil || def.WorkConfig == nil {
		return AgentWorkConfig{}
	}
	return *def.WorkConfig
}

// ruleAllows resolves the tri-state action flag for the form: nil reads as
// checked (allowed).
func ruleAllows(flag *bool) bool {
	return flag == nil || *flag
}

// ruleTriggersText renders trigger rows as "status | prompt" lines.
func ruleTriggersText(r AgentObjectRule) string {
	var lines []string
	for _, t := range r.Triggers {
		if t.Prompt != "" {
			lines = append(lines, t.Status+" | "+t.Prompt)
		} else {
			lines = append(lines, t.Status)
		}
	}
	return strings.Join(lines, "\n")
}

func parseRuleInvocation(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var inv map[string]any
	if err := json.Unmarshal([]byte(raw), &inv); err != nil {
		return nil, fmt.Errorf("must be a JSON object")
	}
	return inv, nil
}

// ruleInvocationText serializes the row's invocation for the edit form. All
// triggers in a row share the same invocation, which is how the rule editor
// exposes it.
func ruleInvocationText(r AgentObjectRule) string {
	for _, tr := range r.Triggers {
		if tr.Invocation != nil {
			raw, err := json.MarshalIndent(tr.Invocation, "", "  ")
			if err == nil {
				return string(raw)
			}
		}
	}
	return ""
}

// ruleTransitionsText renders transition edges as "from -> to" lines.
func ruleTransitionsText(r AgentObjectRule) string {
	var lines []string
	for _, t := range r.Transitions {
		lines = append(lines, t.From+" -> "+t.To)
	}
	return strings.Join(lines, "\n")
}

// ruleFieldsText renders the writable-field allowlist as a comma list.
func ruleFieldsText(r AgentObjectRule) string {
	return strings.Join(r.Fields, ", ")
}

// reviewMatchText renders a review rule's gate predicates as one
// "path operator value" line each ("status equals ready"). `exists` takes no
// value.
func reviewMatchText(r AgentObjectRule) string {
	if r.Review == nil {
		return ""
	}
	return matchLinesText(r.Review.Match)
}

// ruleMatchText renders a rule's own conditions as one "path operator value"
// line each. It is the same text shape as the review conditions, because it is
// the same predicate.
func ruleMatchText(r AgentObjectRule) string {
	return matchLinesText(r.Match)
}

// matchLinesText renders value predicates as one "path operator value" line
// each. `exists` takes no value.
func matchLinesText(matches []ReactionPropertyMatch) string {
	var lines []string
	for _, m := range matches {
		op := strings.TrimSpace(m.Operator)
		if op == "" {
			op = "equals"
		}
		if strings.EqualFold(op, "exists") || m.Value == nil {
			lines = append(lines, strings.TrimSpace(m.Path+" "+op))
			continue
		}
		lines = append(lines, strings.TrimSpace(m.Path+" "+op+" "+fmt.Sprint(m.Value)))
	}
	return strings.Join(lines, "\n")
}

// parseReviewMatchLines reads a review rule's gate predicates from the form.
func parseReviewMatchLines(raw string) []ReactionPropertyMatch {
	return parseMatchLines(raw)
}

// parseMatchLines reads one predicate per line: "path [operator] value".
// `equals` is the default operator and `exists` takes no value; a bare property
// name asks for presence, because equality with no value would only match an
// explicit JSON null and would read as a condition that never holds. The value
// is everything after the operator, so it may contain spaces.
func parseMatchLines(raw string) []ReactionPropertyMatch {
	var out []ReactionPropertyMatch
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		path, rest, _ := strings.Cut(line, " ")
		m := ReactionPropertyMatch{Path: strings.TrimSpace(path), Operator: "equals"}
		rest = strings.TrimSpace(rest)
		if rest == "" {
			m.Operator = "exists"
			out = append(out, m)
			continue
		}
		op, value, _ := strings.Cut(rest, " ")
		switch strings.ToLower(strings.TrimSpace(op)) {
		case "equals", "eq", "==", "=":
			m.Operator = "equals"
		case "contains", "~", "has":
			m.Operator = "contains"
		case "exists", "?":
			m.Operator = "exists"
		default:
			// No operator keyword: the whole remainder is the value.
			value = rest
		}
		if value = strings.TrimSpace(value); value != "" {
			m.Value = value
		}
		// `equals`/`contains` with nothing to compare against would only match a
		// missing property, which is what `exists` says directly. Normalising it
		// here keeps a typo in the form from saving a condition that never holds.
		if m.Value == nil && (m.Operator == "equals" || m.Operator == "contains") {
			m.Operator = "exists"
		}
		out = append(out, m)
	}
	return out
}

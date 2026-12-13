package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
)

// --- schedule trigger condition + concurrency (config JSONB) ---
//
// Memory stores the scheduling-relevant behaviour of a runtime agent in the
// agent's free-form config JSONB (apps/server/domain/agents/trigger_conditions.go):
//
//	"config": {
//	  "triggerCondition": {"mode": "all", "checks": [
//	    {"type": "pending_work_min", "params": {"source": "consolidation_pairs", "min": 1}, "onError": "proceed"},
//	    {"type": "time_window", "params": {"from": "08:00", "to": "18:00", "tz": "UTC"}}
//	  ]},
//	  "concurrency": {"maxConcurrentRuns": 1, "onOverlap": "skip"}
//	}
//
// The check set is an OPEN registry server-side — RegisterTriggerCheck /
// RegisteredTriggerCheckNames in apps/server/domain/agents/trigger_conditions.go.
// This form still models exactly the two v1 checks (pending_work_min and
// time_window): a new check type needs a widget for its params, not just a
// name, so the widget set is necessarily curated.
//
// The pending-work SOURCE picker, by contrast, is registry-driven: the gateway
// reads GET /api/projects/:id/agent-trigger-metadata (a sibling of
// /agent-queues, built from RegisteredTriggerCheckNames and the work-source
// registry) and renders one option per registered source. A RegisterWorkSource
// call with no gateway change therefore makes the new source selectable. When
// that read fails (an older server, a transient blip) the form falls back to
// the v1 list in scheduleFallbackWorkSources, which is the one UI copy of the
// wire vocabulary left.
const (
	scheduleConfigTriggerConditionKey = "triggerCondition"
	scheduleConfigConcurrencyKey      = "concurrency"

	scheduleConditionModeAll = "all"
	scheduleConditionModeAny = "any"

	scheduleOnErrorProceed = "proceed"
	scheduleOnErrorSkip    = "skip"

	scheduleOnOverlapSkip     = "skip"
	scheduleOnOverlapParallel = "parallel"

	scheduleCheckPendingWorkMin = "pending_work_min"
	scheduleCheckTimeWindow     = "time_window"

	// scheduleDefaultWorkMin is the form's default minimum pending count: "at
	// least one piece of work", the useful default for a conditional tick.
	scheduleDefaultWorkMin = 1
	// scheduleDefaultTZ is the time_window default; an absent tz means UTC
	// server-side, so the form says it rather than leaving it blank.
	scheduleDefaultTZ = "UTC"
)

// scheduleWorkSourceOption is one entry of the pending-work source picker.
type scheduleWorkSourceOption struct {
	Name  string // the server's registered work source name
	Label string // what the picker shows
}

// scheduleWorkSourceLabels holds the friendly label for each work source the
// UI knows by name. It is presentation only: an unknown registered source still
// appears in the picker, labelled with its registry name, so a server-side
// RegisterWorkSource is selectable without a gateway change.
var scheduleWorkSourceLabels = map[string]string{
	"consolidation_pairs": "Consolidation pairs — proposed duplicate objects waiting for review",
}

// scheduleFallbackWorkSources is the v1 set the picker shows when the
// agent-trigger-metadata read fails (an older server, a transient blip). It is
// a fallback, not the source of truth: the endpoint's workSources list wins
// whenever it is available.
var scheduleFallbackWorkSources = []scheduleWorkSourceOption{
	{Name: "consolidation_pairs", Label: scheduleWorkSourceLabels["consolidation_pairs"]},
}

// scheduleWorkSourceLabel resolves a source's display label: the known friendly
// label when there is one, otherwise the registry name itself (honest, and it
// still identifies the source the server will accept).
func scheduleWorkSourceLabel(name string) string {
	if label, ok := scheduleWorkSourceLabels[name]; ok {
		return label
	}
	return name
}

// scheduleWorkSourceOptionsFromMetadata builds the picker from the server's
// registered sources. A nil or empty metadata read (an older server, a failed
// request) yields the v1 fallback.
func scheduleWorkSourceOptionsFromMetadata(meta *AgentTriggerMetadata) []scheduleWorkSourceOption {
	if meta == nil || len(meta.WorkSources) == 0 {
		return append([]scheduleWorkSourceOption(nil), scheduleFallbackWorkSources...)
	}
	out := make([]scheduleWorkSourceOption, 0, len(meta.WorkSources))
	for _, name := range meta.WorkSources {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		out = append(out, scheduleWorkSourceOption{Name: name, Label: scheduleWorkSourceLabel(name)})
	}
	if len(out) == 0 {
		return append([]scheduleWorkSourceOption(nil), scheduleFallbackWorkSources...)
	}
	return out
}

// scheduleTriggerForm is the state of the "Run only when there is work" section:
// either what the operator submitted, or what the agent's stored config says
// (the edit form prefills from it).
type scheduleTriggerForm struct {
	// WorkSources is the pending-work picker's option list, resolved from the
	// server's registry (scheduleWorkSourceOptionsFromMetadata) before render.
	// Nil means the v1 fallback; see workSourcesOrDefault.
	WorkSources []scheduleWorkSourceOption
	// MaxConcurrentRuns is the STORED concurrency.maxConcurrentRuns. The form
	// only toggles onOverlap, so this is carried through on save and annotated
	// next to the toggle when > 1 — restoring it to 1 would be a silent change
	// to how many runs memory actually allows.
	MaxConcurrentRuns int

	WorkEnabled   bool
	WorkSource    string
	WorkMin       int
	WorkOnError   string
	WindowEnabled bool
	WindowFrom    string
	WindowTo      string
	WindowTZ      string
	WindowOnError string
	Mode          string
	AllowOverlap  bool
}

// defaultScheduleTriggerForm is the empty form: no condition, single-flight
// (the server's default for a scheduled agent), "all" mode.
func defaultScheduleTriggerForm() scheduleTriggerForm {
	return scheduleTriggerForm{
		WorkSources:   append([]scheduleWorkSourceOption(nil), scheduleFallbackWorkSources...),
		WorkSource:    scheduleFallbackWorkSources[0].Name,
		WorkMin:       scheduleDefaultWorkMin,
		WorkOnError:   scheduleOnErrorProceed,
		WindowTZ:      scheduleDefaultTZ,
		WindowOnError: scheduleOnErrorProceed,
		Mode:          scheduleConditionModeAll,
	}
}

// hasCondition reports whether the form declares a condition at all. Both
// checks unticked means "run every tick", i.e. no triggerCondition key.
func (f scheduleTriggerForm) hasCondition() bool {
	return f.WorkEnabled || f.WindowEnabled
}

// modeOrDefault normalises mode for the wire: absent/unknown is "all", the
// server's default.
func (f scheduleTriggerForm) modeOrDefault() string {
	if f.Mode == scheduleConditionModeAny {
		return scheduleConditionModeAny
	}
	return scheduleConditionModeAll
}

// overlapOrDefault maps the "allow overlapping runs" toggle onto the concurrency
// policy: off (the default) is single-flight, on is parallel.
func (f scheduleTriggerForm) overlapOrDefault() string {
	if f.AllowOverlap {
		return scheduleOnOverlapParallel
	}
	return scheduleOnOverlapSkip
}

// conditionValue builds the triggerCondition object for the wire, or nil when
// no check is enabled.
func (f scheduleTriggerForm) conditionValue() map[string]any {
	if !f.hasCondition() {
		return nil
	}
	checks := make([]map[string]any, 0, 2)
	if f.WorkEnabled {
		checks = append(checks, map[string]any{
			"type":    scheduleCheckPendingWorkMin,
			"params":  map[string]any{"source": f.workSourceOrDefault(), "min": f.WorkMin},
			"onError": onErrorOrDefault(f.WorkOnError),
		})
	}
	if f.WindowEnabled {
		checks = append(checks, map[string]any{
			"type": scheduleCheckTimeWindow,
			"params": map[string]any{
				"from": f.WindowFrom,
				"to":   f.WindowTo,
				"tz":   f.tzOrDefault(),
			},
			"onError": onErrorOrDefault(f.WindowOnError),
		})
	}
	return map[string]any{"mode": f.modeOrDefault(), "checks": checks}
}

func (f scheduleTriggerForm) workSourceOrDefault() string {
	if s := strings.TrimSpace(f.WorkSource); s != "" {
		return s
	}
	opts := f.workSourcesOrDefault()
	return opts[0].Name
}

// workSourcesOrDefault returns the picker's options, falling back to the v1
// list when the form carries none (a form built by hand, or one rendered before
// the metadata read).
func (f scheduleTriggerForm) workSourcesOrDefault() []scheduleWorkSourceOption {
	if len(f.WorkSources) > 0 {
		return f.WorkSources
	}
	return scheduleFallbackWorkSources
}

func (f scheduleTriggerForm) tzOrDefault() string {
	if s := strings.TrimSpace(f.WindowTZ); s != "" {
		return s
	}
	return scheduleDefaultTZ
}

func onErrorOrDefault(v string) string {
	if v == scheduleOnErrorSkip {
		return scheduleOnErrorSkip
	}
	return scheduleOnErrorProceed
}

// applyTo returns the config to send with a create/update: base with the two
// scheduling keys replaced and every other key preserved.
//
// This is the load-bearing rule for updates. Memory's UpdateAgent REPLACES
// config wholesale when the field is present (`if dto.Config != nil {
// agent.Config = dto.Config }` — apps/server/domain/agents/handler.go), so a
// freshly-built minimal object would silently drop every key this form does not
// model: a consolidation lane's source, merge_cap and queue_limit, an agent's
// profiles, objectTypes, branchScope, … The form therefore merges its two keys
// into the config it fetched and sends the union.
//
// Clearing works because the two keys are deleted rather than set to a zero
// value, and the result is always non-nil (concurrency is always written), so
// the field is always present on the wire and always replaces. The concurrency
// object is written explicitly rather than omitted: the toggle's state is then
// visible in the stored config, and a future change to the server's default
// cannot silently flip an agent the operator chose to keep single-flight.
//
// maxConcurrentRuns is carried over from the stored config: only onOverlap is
// modelled here, so writing a fixed 1 would silently reset an agent that memory
// honours at a higher number (trigger_conditions.go resolves the stored value,
// not the default). 1 — memory's single-flight default — is written only when
// the stored value is absent or non-positive.
func (f scheduleTriggerForm) applyTo(base map[string]any) map[string]any {
	out := make(map[string]any, len(base)+2)
	for k, v := range base {
		out[k] = v
	}
	if cond := f.conditionValue(); cond != nil {
		out[scheduleConfigTriggerConditionKey] = cond
	} else {
		delete(out, scheduleConfigTriggerConditionKey)
	}
	out[scheduleConfigConcurrencyKey] = map[string]any{
		"maxConcurrentRuns": storedMaxConcurrentRuns(base),
		"onOverlap":         f.overlapOrDefault(),
	}
	return out
}

// storedMaxConcurrentRuns returns the agent's stored concurrency.maxConcurrentRuns
// when it is present and positive, else 1 (memory's single-flight default). The
// value is decoded rather than type-asserted so a JSONB number arrives as
// float64, a hand-built map as int, and both resolve.
func storedMaxConcurrentRuns(base map[string]any) int {
	var c struct {
		MaxConcurrentRuns int `json:"maxConcurrentRuns"`
	}
	if raw, ok := base[scheduleConfigConcurrencyKey]; ok && raw != nil {
		if b, err := json.Marshal(raw); err == nil {
			if json.Unmarshal(b, &c) == nil && c.MaxConcurrentRuns > 0 {
				return c.MaxConcurrentRuns
			}
		}
	}
	return 1
}

// scheduleTriggerFromConfig reads the agent's stored config back into the form
// so the edit form prefills what is actually set. A config that does not parse
// (written by an older binary, or by hand) degrades to the defaults rather than
// failing the page — memory fails open on such a condition too.
func scheduleTriggerFromConfig(a *ScheduledAgent) scheduleTriggerForm {
	f := defaultScheduleTriggerForm()
	if a == nil || a.Config == nil {
		return f
	}
	// A key that is present but unreadable (e.g. a hand-edited string) leaves the
	// defaults in place.
	var cond struct {
		Mode   string `json:"mode"`
		Checks []struct {
			Type    string          `json:"type"`
			Params  json.RawMessage `json:"params"`
			OnError string          `json:"onError"`
		} `json:"checks"`
	}
	if raw, err := json.Marshal(a.Config[scheduleConfigTriggerConditionKey]); err == nil {
		if json.Unmarshal(raw, &cond) == nil {
			if cond.Mode == scheduleConditionModeAny {
				f.Mode = scheduleConditionModeAny
			}
			for _, c := range cond.Checks {
				switch c.Type {
				case scheduleCheckPendingWorkMin:
					f.WorkEnabled = true
					f.WorkOnError = onErrorOrDefault(c.OnError)
					var p struct {
						Source string `json:"source"`
						Min    int    `json:"min"`
					}
					if json.Unmarshal(c.Params, &p) == nil {
						if s := strings.TrimSpace(p.Source); s != "" {
							f.WorkSource = s
						}
						// A stored 0 is the form's own default, so only a positive
						// value needs to move the field.
						if p.Min > 0 {
							f.WorkMin = p.Min
						}
					}
				case scheduleCheckTimeWindow:
					f.WindowEnabled = true
					f.WindowOnError = onErrorOrDefault(c.OnError)
					var p struct {
						From string `json:"from"`
						To   string `json:"to"`
						TZ   string `json:"tz"`
					}
					if json.Unmarshal(c.Params, &p) == nil {
						f.WindowFrom = p.From
						f.WindowTo = p.To
						if s := strings.TrimSpace(p.TZ); s != "" {
							f.WindowTZ = s
						}
					}
				}
			}
		}
	}
	var conc struct {
		MaxConcurrentRuns int    `json:"maxConcurrentRuns"`
		OnOverlap         string `json:"onOverlap"`
	}
	if raw, err := json.Marshal(a.Config[scheduleConfigConcurrencyKey]); err == nil {
		if json.Unmarshal(raw, &conc) == nil {
			if conc.OnOverlap == scheduleOnOverlapParallel {
				f.AllowOverlap = true
			}
			if conc.MaxConcurrentRuns > 0 {
				f.MaxConcurrentRuns = conc.MaxConcurrentRuns
			}
		}
	}
	return f
}

// scheduleTriggerFromForm parses the section's submitted fields. Values are
// assigned before validation so a rejected submission can be re-rendered with
// exactly what the operator typed.
func scheduleTriggerFromForm(c echo.Context, workSources []scheduleWorkSourceOption) (scheduleTriggerForm, error) {
	f := defaultScheduleTriggerForm()
	if len(workSources) > 0 {
		f.WorkSources = workSources
	}
	f.WorkEnabled = c.FormValue("workCheckEnabled") == "on"
	if s := strings.TrimSpace(c.FormValue("workCheckSource")); s != "" {
		f.WorkSource = s
	}
	// The minimum is only meaningful while the check is on. A disabled row keeps
	// whatever text the operator last typed (it is not cleared client-side), and
	// rejecting that stale text would block a save the user did not intend to
	// depend on it — the same reason the window's fields are not validated when
	// its check is off.
	if f.WorkEnabled {
		if raw := strings.TrimSpace(c.FormValue("workCheckMin")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil {
				return f, fmt.Errorf("minimum pending work must be a whole number")
			}
			if n < 0 {
				return f, fmt.Errorf("minimum pending work must be zero or more")
			}
			f.WorkMin = n
		}
	}
	f.WorkOnError = onErrorOrDefault(c.FormValue("workCheckOnError"))

	f.WindowEnabled = c.FormValue("windowCheckEnabled") == "on"
	f.WindowFrom = strings.TrimSpace(c.FormValue("windowCheckFrom"))
	f.WindowTo = strings.TrimSpace(c.FormValue("windowCheckTo"))
	if s := strings.TrimSpace(c.FormValue("windowCheckTZ")); s != "" {
		f.WindowTZ = s
	}
	f.WindowOnError = onErrorOrDefault(c.FormValue("windowCheckOnError"))

	f.Mode = c.FormValue("conditionMode")
	if f.Mode != scheduleConditionModeAny {
		f.Mode = scheduleConditionModeAll
	}
	f.AllowOverlap = c.FormValue("allowOverlap") == "on"

	if f.WorkEnabled && !f.workSourceKnown(f.WorkSource) {
		return f, fmt.Errorf("unknown pending-work source %q", f.WorkSource)
	}
	if f.WindowEnabled {
		if !isHourMinute(f.WindowFrom) {
			return f, fmt.Errorf("time window start must be HH:MM")
		}
		if !isHourMinute(f.WindowTo) {
			return f, fmt.Errorf("time window end must be HH:MM")
		}
		if f.WindowFrom == f.WindowTo {
			return f, fmt.Errorf("time window start and end must differ — a zero-length window never fires")
		}
	}
	return f, nil
}

// workSourceKnown reports whether name is one of the pending-work sources the
// picker offered. The picker is resolved from the server's registry, so this
// accepts exactly what the rendered form showed; the server still re-validates
// the name on write.
func (f scheduleTriggerForm) workSourceKnown(name string) bool {
	for _, s := range f.workSourcesOrDefault() {
		if s.Name == name {
			return true
		}
	}
	return false
}

// isHourMinute validates an "HH:MM" clock value (the shape the time_window
// check accepts server-side).
func isHourMinute(s string) bool {
	if len(s) != 5 || s[2] != ':' {
		return false
	}
	hm := func(v string) (int, bool) {
		if len(v) != 2 || v[0] < '0' || v[0] > '9' || v[1] < '0' || v[1] > '9' {
			return 0, false
		}
		return int(v[0]-'0')*10 + int(v[1]-'0'), true
	}
	h, ok := hm(s[0:2])
	if !ok || h > 23 {
		return false
	}
	m, ok := hm(s[3:5])
	return ok && m <= 59
}

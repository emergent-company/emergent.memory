package main

import (
	"context"
	"strconv"
	"strings"
)

// maxHealthFailureTextRunes bounds the failure line in a health row. The full
// message stays on the run page (/runs/:id), which is one click away; the row is
// a one-line diagnosis in a banner, and a provider error can embed a whole
// upstream response.
const maxHealthFailureTextRunes = 160

// boardAgentHealth is one row of the work board's agent-health readout: an agent
// that is disabled or carrying consecutive failures, resolved with the newest
// run that explains why and, when that run was bound to a board object, the
// item.
//
// The readout used to be a list of chips ("name · 2 failures · disabled") with
// no way forward: the operator could see that something was wrong and nothing
// about what happened or what to do. A row carries the three facts that make it
// actionable — the failure, the run that produced it, and the work it was bound
// to — plus the action the board already knows how to take.
type boardAgentHealth struct {
	ID             string
	Name           string
	TriggerType    string
	Enabled        bool
	Failures       int
	DisabledReason string

	// RunID/RunStatus/Failure describe the newest terminal run that explains
	// the readout: a failed run when there is one, else a cancelled run (a
	// cancellation is evidence, not a failure — see the server's worker-lost
	// classification). Empty when the history holds neither.
	RunID     string
	RunStatus string
	Failure   string
	Cancelled bool

	// SubjectID is the board object the evidence run was dispatched for, when
	// the run carries one. SubjectBound is true when that object is on this
	// board projection, so its title, status and block state are known.
	SubjectID      string
	SubjectLabel   string
	SubjectStatus  string
	SubjectBlocked bool
	SubjectBound   bool

	// RunsKnown is false when the agent's run history could not be read. The
	// row then says so instead of asserting "no failed run", which would be a
	// false all-clear.
	RunsKnown bool

	// Action is the row's one verb: "enable" (the agent is disabled), "retry"
	// or "continue" (a bound item stopped and nobody is on it), or "".
	Action string
}

// boardAgentHealthRows resolves the health readout from the agent list, each
// unhealthy agent's run history and the board's item projection. It is pure so
// the row policy is unit-testable without a server.
//
// A missing runsByAgent key means the history read failed for that agent; a
// present key with no terminal run means the counter is real but its cause is
// older than the history window, which the row states rather than hides.
func boardAgentHealthRows(unhealthy []ScheduledAgent, runsByAgent map[string][]ScheduledAgentRun, itemsByID map[string]WorkItem) []boardAgentHealth {
	if len(unhealthy) == 0 {
		return nil
	}
	rows := make([]boardAgentHealth, 0, len(unhealthy))
	for _, a := range unhealthy {
		row := boardAgentHealth{
			ID:             a.ID,
			Name:           a.Name,
			TriggerType:    a.TriggerType,
			Enabled:        a.Enabled,
			Failures:       a.ConsecutiveFailures,
			DisabledReason: stringValue(a.DisabledReason),
		}

		runs, ok := runsByAgent[a.ID]
		row.RunsKnown = ok
		if ok {
			if run, found := boardHealthEvidenceRun(runs); found {
				row.RunID = run.ID
				row.RunStatus = run.Status
				row.Cancelled = !runStatusFailed(run.Status)
				row.Failure = boardHealthFailureLine(run)
				if run.SubjectObjectID != nil && *run.SubjectObjectID != "" {
					row.SubjectID = *run.SubjectObjectID
				}
			}
		}

		if row.SubjectID != "" {
			if it, found := itemsByID[row.SubjectID]; found {
				row.SubjectBound = true
				row.SubjectLabel = workItemLabel(it)
				row.SubjectStatus = it.Status
				row.SubjectBlocked = it.Blocked
			} else {
				row.SubjectLabel = "#" + shortID(row.SubjectID)
			}
		}

		row.Action = boardAgentHealthAction(row, itemsByID)
		rows = append(rows, row)
	}
	return rows
}

// boardHealthEvidenceRun picks the run that explains an agent's readout: the
// newest failed run if there is one, else the newest cancelled run. A cancelled
// run is not a failure, but it is the only evidence a counter can have when the
// failure itself predates the history window — and after the worker-lost
// reclassification it is exactly what an interrupted run leaves behind.
func boardHealthEvidenceRun(runs []ScheduledAgentRun) (ScheduledAgentRun, bool) {
	var best *ScheduledAgentRun
	bestFailed := false
	for i := range runs {
		r := &runs[i]
		failed := runStatusFailed(r.Status)
		cancelled := strings.EqualFold(strings.TrimSpace(r.Status), "cancelled")
		if !failed && !cancelled {
			continue
		}
		if best == nil {
			best, bestFailed = r, failed
			continue
		}
		// A failure explains a failure counter better than a cancellation.
		if failed != bestFailed {
			if failed {
				best, bestFailed = r, true
			}
			continue
		}
		// ISO-8601 timestamps order lexicographically; the id breaks ties so
		// the answer does not depend on the API's ordering.
		if r.StartedAt > best.StartedAt || (r.StartedAt == best.StartedAt && r.ID > best.ID) {
			best, bestFailed = r, failed
		}
	}
	if best == nil {
		return ScheduledAgentRun{}, false
	}
	return *best, true
}

// boardHealthFailureLine renders the evidence run's one-line explanation. A
// failed run keeps its redacted error text (the most specific evidence); a
// cancelled run says so and, when the class is known, why it was stopped — the
// board must never render a cancellation as a failure.
func boardHealthFailureLine(run ScheduledAgentRun) string {
	if runStatusFailed(run.Status) {
		if text := runFailureText(run.Status, run.ErrorMessage, run.FailureClass, run.Summary); text != "" {
			return boundHealthFailureText(text)
		}
		return "Run failed"
	}
	class := ""
	if run.FailureClass != nil {
		class = strings.TrimSpace(*run.FailureClass)
	}
	if class == "" {
		if reason, ok := run.Summary["reason"].(string); ok {
			switch reason {
			case "worker_lost":
				class = "worker_lost"
			case "user_cancelled":
				class = "cancelled"
			}
		}
	}
	text := "Run was cancelled"
	if class != "" && class != "cancelled" {
		text += " — " + workAttentionText(class)
	}
	return boundHealthFailureText(text)
}

// boundHealthFailureText collapses an already-redacted line to the row's bound.
// runFailureText has redacted and capped at the longer card bound; this keeps
// the banner to one line-length while the run page carries the rest.
func boundHealthFailureText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= maxHealthFailureTextRunes {
		return text
	}
	return string(runes[:maxHealthFailureTextRunes-1]) + "…"
}

// boardAgentHealthAction chooses the row's verb. Enabling a disabled agent is
// the recovery path the breaker documents (it resets the failure counter and
// re-registers the trigger), so it outranks any item action. Otherwise a bound
// item that stopped with nobody on it offers the same verb the board's attention
// strip offers: continue a step-limit/budget park, retry anything else.
//
// No action is offered while the item is live — the agent's work is running,
// whatever the counter says — or when the bound object is not on this board, in
// which case its state cannot be read from here.
func boardAgentHealthAction(row boardAgentHealth, itemsByID map[string]WorkItem) string {
	if !row.Enabled {
		return "enable"
	}
	if !row.SubjectBound {
		return ""
	}
	it, ok := itemsByID[row.SubjectID]
	if !ok {
		return ""
	}
	if it.IsWorking {
		return ""
	}
	if it.Blocked || workRunNeedsAttention(it) {
		return workAttentionAction(it)
	}
	// An unblocked item whose latest run stopped without finishing can be
	// retried; the server allows exactly that case and refuses while a run is
	// live. A completed or skipped item is not a stopped item — re-dispatching it
	// would redo work nobody asked to redo — so it offers no verb.
	switch it.LatestRunStatus {
	case "failed", "cancelled":
		return "retry"
	default:
		return ""
	}
}

// boardHealthAlertMessage is the banner sentence. The old blanket "Some agents
// are unhealthy and their work is not running" was false for an enabled agent
// that was failing while its other runs were in flight, and it said nothing
// about the disabled case it was written for. The sentence now names the state
// the rows actually prove.
func boardHealthAlertMessage(rows []boardAgentHealth) string {
	disabled, failing := false, false
	for _, row := range rows {
		if !row.Enabled {
			disabled = true
		}
		if row.Failures > 0 {
			failing = true
		}
	}
	switch {
	case disabled && failing:
		return "Some agents are disabled or failing their runs."
	case disabled:
		return "Some agents are disabled, so their work is not running."
	default:
		return "Some agents are failing their runs."
	}
}

// workItemsByID indexes a board projection by canonical id for the health join.
func workItemsByID(items []WorkItem) map[string]WorkItem {
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]WorkItem, len(items))
	for _, it := range items {
		if it.CanonicalID != "" {
			out[it.CanonicalID] = it
		}
	}
	return out
}

// loadAgentHealthRuns reads the run history of each unhealthy agent, bounded in
// parallel. A failed read is "unknown", never "no failures", so that agent is
// left out of the map and its row says the history is unavailable.
func (s *Server) loadAgentHealthRuns(ctx context.Context, agents []ScheduledAgent) map[string][]ScheduledAgentRun {
	runsByAgent := make(map[string][]ScheduledAgentRun, len(agents))
	if len(agents) == 0 {
		return runsByAgent
	}
	var (
		results = make([][]ScheduledAgentRun, len(agents))
		errs    = make([]error, len(agents))
	)
	runConcurrently(len(agents), func(i int) {
		results[i], errs[i] = s.memory.ListScheduledAgentRuns(ctx, agents[i].ID)
	})
	for i, a := range agents {
		if errs[i] != nil {
			captureError(errs[i])
			continue
		}
		runsByAgent[a.ID] = results[i]
	}
	return runsByAgent
}

// boardAgentHealthSignature identifies the rendered rows, so an unchanged
// readout is not re-sent on every frame. It hashes the rendered facts (not the
// raw run history) so an item moving to blocked changes the signature — and the
// row's action — without a new run read. The queue signature is appended by the
// caller because the two readouts share one swap region.
func boardAgentHealthSignature(rows []boardAgentHealth) string {
	var b strings.Builder
	for _, row := range rows {
		b.WriteString(row.ID)
		b.WriteByte('\x00')
		b.WriteString(row.Name)
		b.WriteByte('\x00')
		if row.Enabled {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
		b.WriteString(strconv.Itoa(row.Failures))
		b.WriteByte('\x00')
		b.WriteString(row.RunID)
		b.WriteByte('\x00')
		b.WriteString(row.RunStatus)
		b.WriteByte('\x00')
		b.WriteString(row.Failure)
		b.WriteByte('\x00')
		if row.SubjectBound {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
		b.WriteString(row.SubjectID)
		b.WriteByte('\x00')
		b.WriteString(row.SubjectLabel)
		b.WriteByte('\x00')
		b.WriteString(row.SubjectStatus)
		b.WriteByte('\x00')
		if row.SubjectBlocked {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
		b.WriteByte('\x00')
		if row.RunsKnown {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
		b.WriteString(row.Action)
		b.WriteByte('\n')
	}
	return b.String()
}

// boardHealthFetchKey is the cheap invalidation key for an agent's cached run
// history: the facts the agent projection already holds. The readout is
// re-checked on every agent.updated event and on the idle heartbeat, so
// re-reading every unhealthy agent's runs each time would be a permanent N+1
// against the scheduling API; the history is re-read only when one of these
// facts moves. LastRunAt/LastRunStatus are part of the key because
// a cancelled run does not increment the failure counter (it is not a failure),
// yet it is the only evidence a counter can be explained by — without them a
// new cancellation would stay invisible until some unrelated change.
func boardHealthFetchKey(agents []ScheduledAgent) string {
	var b strings.Builder
	for _, a := range boardUnhealthyAgents(agents) {
		b.WriteString(a.ID)
		b.WriteByte('\x00')
		b.WriteString(a.Name)
		b.WriteByte('\x00')
		if a.Enabled {
			b.WriteByte('1')
		} else {
			b.WriteByte('0')
		}
		b.WriteString(strconv.Itoa(a.ConsecutiveFailures))
		b.WriteByte('\x00')
		b.WriteString(stringValue(a.LastRunAt))
		b.WriteByte('\x00')
		b.WriteString(stringValue(a.LastRunStatus))
		b.WriteByte('\n')
	}
	return b.String()
}

// stringValue dereferences a nullable string for display ("" when unset).
func stringValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

package agents

import (
	"context"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// WorkInvocationResolver resolves a source trigger's invocation from the
// server-owned trigger row. The board item only carries the trigger id; the
// invocation (model, context, env allowlist, credential request) is never
// trusted from graph properties, which project users and agents can write.
type WorkInvocationResolver interface {
	ResolveSourceTriggerInvocation(ctx context.Context, projectID, sourceID, triggerID string) (*AgentInvocation, error)
	// ResolveSourceTriggerRow proves a board item's writable
	// `source_trigger_id` property names a live row in kb.source_triggers,
	// scoped to the project (and to sourceID when non-empty). A property on its
	// own proves nothing; the row is what makes an item source-dispatched.
	ResolveSourceTriggerRow(ctx context.Context, projectID, sourceID, triggerID string) (*SourceTriggerRow, error)
}

// SourceTriggerRow is the server-owned trigger a board item's writable
// `source_trigger_id` property points at. Its existence is the authority for
// "a source trigger dispatched this item"; the property is project-writable, so
// on its own it can never establish that. AgentName is the lane the row is bound
// to, resolved from the server-owned agent row, so routing cannot be chosen by
// writing the `dispatched_by` property either.
type SourceTriggerRow struct {
	TriggerID string
	SourceID  string
	AgentName string
}

func workRunInvocation(ctx context.Context, resolver WorkInvocationResolver, projectID string, h *graph.WorkObjectHead, trigger *AgentWorkTrigger, def *AgentDefinition) *AgentInvocation {
	// Execution rules live in the agent/work configuration, so the work-rule
	// trigger's own invocation wins over any legacy source-trigger invocation.
	// The source trigger row is only a fallback for a rule that declares none
	// (an older definition migrated before invocation moved to work rules).
	var inv *AgentInvocation
	if trigger != nil && trigger.Invocation != nil {
		inv = NormalizeInvocation(trigger.Invocation)
	}
	if inv == nil && h != nil && h.Properties != nil && resolver != nil {
		if triggerID, _ := h.Properties["source_trigger_id"].(string); triggerID != "" {
			sourceID, _ := h.Properties["source_id"].(string)
			if resolved, err := resolver.ResolveSourceTriggerInvocation(ctx, projectID, sourceID, triggerID); err == nil && resolved != nil {
				inv = NormalizeInvocation(resolved)
			}
		}
	}
	return withReviewStepBudget(inv, h, def)
}

// ReviewLaneObjectType is the work-item type of a GitHub review lane. A lane is
// dispatched per reviewer agent and its run must read the whole pull request
// diff before it can record a verdict.
const ReviewLaneObjectType = "GitHubReviewLane"

// reviewStepBudget sizes an object-driven review lane's step run (#1078).
//
// The definition's budget is the base (the agent default when it sets none) and
// every changed file adds one step, because reading a changed set takes steps
// roughly proportional to its size: the production review of a 56-file pull
// request needed 32 steps against the 30-step agent default, and every lane
// that stopped one or two steps short recorded a false changes-requested
// verdict. The hard per-run cap still applies, so the derived budget can never
// exceed MaxTotalStepsPerRun.
func reviewStepBudget(def *AgentDefinition, changedFiles int) int {
	budget := DefaultReviewMaxStepsPerRun
	if def != nil && def.MaxSteps != nil && *def.MaxSteps > 0 {
		budget = *def.MaxSteps
	}
	if changedFiles > 0 {
		budget += changedFiles
	}
	if budget > MaxTotalStepsPerRun {
		budget = MaxTotalStepsPerRun
	}
	return budget
}

// withReviewStepBudget applies the sized review budget to a lane run's
// invocation snapshot. The snapshot is what the executor reads (the run row is
// object-driven and carries no max_steps of its own), so this is the dispatch
// point that decides the budget. A budget the caller set higher is kept: this
// only ever raises the lane's limit.
func withReviewStepBudget(inv *AgentInvocation, h *graph.WorkObjectHead, def *AgentDefinition) *AgentInvocation {
	if h == nil || h.Type != ReviewLaneObjectType {
		return inv
	}
	budget := reviewStepBudget(def, intProperty(h.Properties["changed_files"]))
	if budget <= 0 {
		return inv
	}
	if inv != nil {
		// The caller may hand us a snapshot it does not own (for example a
		// previous run's invocation), so never mutate the shared value.
		cp := *inv
		inv = &cp
	} else {
		inv = &AgentInvocation{}
	}
	if inv.MaxSteps == nil || *inv.MaxSteps < budget {
		value := budget
		inv.MaxSteps = &value
	}
	return inv
}

// requeueInvocation merges a requeued run's freshly resolved invocation with
// the previous attempt's snapshot (#1719). The fresh value wins wherever it sets
// a field, because it is what the trigger and the definition say now; the
// snapshot only fills what the fresh resolution cannot carry — a credential
// request, context or model whose trigger row was deleted or whose item lost its
// `source_trigger_id` pointer — so a retry of a source-dispatched item keeps the
// push credential its lane was minted for.
//
// The step budget is never inherited from the snapshot. `kb.agent_runs.max_steps`
// is a snapshot taken when the run is enqueued, so a retry that copied the
// previous row's invocation froze the item at the budget in force on its first
// attempt: a production item dispatched at 120 steps kept 120 on every retry
// after its trigger was raised to 200, indefinitely, while the configuration
// showed 200. A requeue re-resolves its budget the way a fresh dispatch would,
// from the configuration in force now — but it does not take the fresh-dispatch
// path that applies the issue-claim guard (see reenqueueWork).
//
// A review lane is the one exception, and there the previous budget is a floor
// rather than an inherited budget. A lane's run is sized from its changed-file
// count (reviewStepBudget) so it can read the whole diff before recording a
// verdict, and a same-head source event re-upserts the lane with `changed_files`
// cleared when its live read fails. Re-sizing down from the previous attempt's
// budget would review a large diff under a budget that no longer reflects it —
// the false changes-requested verdict of #1078 — so a review lane's requeue never
// lowers what it already had.
func requeueInvocation(fresh, prev *AgentInvocation, reviewLane bool) *AgentInvocation {
	if fresh == nil && prev == nil {
		return nil
	}
	out := &AgentInvocation{}
	if fresh != nil {
		cp := *fresh
		out = &cp
	}
	if prev != nil {
		if len(out.Context) == 0 && len(prev.Context) > 0 {
			out.Context = cloneAnyMap(prev.Context)
		}
		if len(out.EnvVars) == 0 && len(prev.EnvVars) > 0 {
			out.EnvVars = make(map[string]string, len(prev.EnvVars))
			for k, v := range prev.EnvVars {
				out.EnvVars[k] = v
			}
		}
		if out.Model == "" {
			out.Model = prev.Model
		}
		if out.Priority == 0 {
			out.Priority = prev.Priority
		}
		if out.Credential == nil && prev.Credential != nil {
			cred := *prev.Credential
			out.Credential = &cred
		}
	}
	// MaxSteps is deliberately not copied from prev: see above. The review lane
	// floor is the exception, and it can only raise the fresh value.
	if reviewLane && prev != nil && prev.MaxSteps != nil {
		if out.MaxSteps == nil || *out.MaxSteps < *prev.MaxSteps {
			floor := *prev.MaxSteps
			out.MaxSteps = &floor
		}
	}
	return NormalizeInvocation(out)
}

// workRunTrusted mirrors the source-event trust boundary for work items whose
// content comes from an external issue. A human assigning the item chooses the
// agent, but must not upgrade externally authored text to internal trust.
func workRunTrusted(h *graph.WorkObjectHead) bool {
	if h == nil {
		return true
	}
	return workRunTrustedType(h.Type)
}

func workRunTrustedType(objectType string) bool {
	return objectType != "GitHubIssue"
}

// SourceDispatchedByProperty is the server-written board marker naming the lane
// a source trigger dispatched an item to. It is the board-owned counterpart of
// the mirrored GitHub assignee: routing falls back to it when the mirrored
// assignee was lost (issue #1438). It is never authority on its own — see
// sourceDispatchedWorkObject.
const SourceDispatchedByProperty = "dispatched_by"

// skipUnassignedIssue keeps a bulk GitHub issue backfill idle: ready items wait
// for a human assignment, and only an assigned item may dispatch a coding run.
//
// An item a source trigger created is ours by construction, so it is never a
// backfill. That is decided from the server-owned trigger row the item's
// `source_trigger_id` property points at, not from the property bag: project
// users can write graph properties, so a bare property proves nothing and must
// not be able to mint a dispatch (issue #1438). Only an item with no assignee
// and no backing trigger waits for a human.
func skipUnassignedIssue(ctx context.Context, resolver WorkInvocationResolver, projectID, objectType, assignee string, head *graph.WorkObjectHead) bool {
	if objectType != "GitHubIssue" || assignee != "" {
		return false
	}
	return !sourceDispatchedWorkObject(ctx, resolver, projectID, head)
}

// unrouteableSourceDispatch reports a source-dispatched item that names no lane:
// its mirrored assignee is gone and its board-owned `dispatched_by` is too (or
// the marker was forged). Enqueuing it would wake every listener of the type,
// because routing with an empty assignee matches all of them — so a dispatch
// left in that state is skipped and surfaced by the board's stalled overlay
// instead of starting duplicate runs (issue #1438).
func unrouteableSourceDispatch(ctx context.Context, resolver WorkInvocationResolver, projectID string, head *graph.WorkObjectHead) bool {
	if !sourceDispatchedWorkObject(ctx, resolver, projectID, head) {
		return false
	}
	return workObjectDispatchAssignee(ctx, resolver, projectID, head) == ""
}

// sourceDispatchedWorkObject reports whether the board item was minted by a live
// source trigger. The `source_trigger_id` property is only a pointer: project
// users can write the property bag, so the resolver must prove the id names a
// row in kb.source_triggers (scoped to this project and the item's source)
// before the item counts as dispatched. A nil resolver fails closed — an
// unproven item is treated as a backfill and waits for a human.
func sourceDispatchedWorkObject(ctx context.Context, resolver WorkInvocationResolver, projectID string, head *graph.WorkObjectHead) bool {
	return resolvedSourceTrigger(ctx, resolver, projectID, head) != nil
}

// resolvedSourceTrigger returns the server-owned trigger row the board item
// points at, or nil when the item carries no trigger pointer or the row cannot
// be proved. It is the single authority for "this item is source-dispatched".
func resolvedSourceTrigger(ctx context.Context, resolver WorkInvocationResolver, projectID string, head *graph.WorkObjectHead) *SourceTriggerRow {
	if head == nil || head.Properties == nil || resolver == nil {
		return nil
	}
	triggerID, _ := head.Properties["source_trigger_id"].(string)
	if strings.TrimSpace(triggerID) == "" {
		return nil
	}
	sourceID, _ := head.Properties["source_id"].(string)
	row, err := resolver.ResolveSourceTriggerRow(ctx, projectID, sourceID, triggerID)
	if err != nil || row == nil || strings.TrimSpace(row.TriggerID) == "" {
		return nil
	}
	return row
}

// workObjectDispatchAssignee is the lane a board item dispatches to: its
// mirrored assignee when a human set one, else the lane the server-owned trigger
// row is bound to (an item whose mirrored assignee was lost still has exactly
// one owner). Empty when neither is resolvable. The writable `dispatched_by`
// property is deliberately not consulted: routing comes from the trigger row,
// so a property writer cannot send a backfilled issue to an agent of their
// choosing.
func workObjectDispatchAssignee(ctx context.Context, resolver WorkInvocationResolver, projectID string, head *graph.WorkObjectHead) string {
	if head == nil {
		return ""
	}
	if head.Assignee != "" {
		return head.Assignee
	}
	row := resolvedSourceTrigger(ctx, resolver, projectID, head)
	if row == nil {
		return ""
	}
	return strings.TrimSpace(row.AgentName)
}

// IssueClaimLane is the `manager:` lane the platform writes when its own coding
// agent claims a GitHub issue. The sources domain writes the same label
// (sources.issueClaimManagerLabel) on the issue-trigger path and treats every
// other manager as a peer claim. The agents domain cannot import sources
// (sources imports agents), so the value is exported here and a sources test
// asserts the two cannot drift.
const IssueClaimLane = "memory-coding"

const (
	issueClaimStatusLabel  = "status: in-progress"
	issueClaimBlockedLabel = "status: blocked"
	issueClaimManagerLabel = "manager: "
)

// issueLabels returns the mirrored GitHub label names carried on a work
// object's properties. The GitHub source stores them as []any; []string is
// accepted for objects written by tests and by the graph API.
func issueLabels(props map[string]any) []string {
	if props == nil {
		return nil
	}
	switch labels := props["labels"].(type) {
	case []string:
		return labels
	case []any:
		out := make([]string, 0, len(labels))
		for _, item := range labels {
			if name, ok := item.(string); ok && strings.TrimSpace(name) != "" {
				out = append(out, name)
			}
		}
		return out
	default:
		return nil
	}
}

// foreignIssueClaim reports whether a GitHub issue's mirrored labels show a live
// claim held by another lane: a blocked status, any `manager:` label naming a
// lane other than ours, or an in-progress lifecycle label with no manager at all
// (the legacy claim shape). It is the board-path counterpart of the peer-claim
// rule in sources.issueClaimConflict, and it is deliberately the stricter of the
// two: the trigger path reads the first manager label, while a lane claim that
// also carries our label must still block a second implementation here.
func foreignIssueClaim(labels []string) bool {
	managed := false
	inProgress := false
	foreignManager := false
	for _, label := range labels {
		lower := strings.ToLower(strings.TrimSpace(label))
		switch {
		case lower == issueClaimBlockedLabel:
			return true
		case lower == issueClaimStatusLabel:
			inProgress = true
		case strings.HasPrefix(lower, issueClaimManagerLabel):
			lane := strings.TrimSpace(lower[len(issueClaimManagerLabel):])
			if lane == "" {
				continue
			}
			managed = true
			if !strings.EqualFold(lane, IssueClaimLane) {
				foreignManager = true
			}
		}
	}
	if foreignManager {
		return true
	}
	if managed {
		return false
	}
	return inProgress
}

// skipForeignIssueClaim keeps an object-driven run from starting on a GitHub
// issue another lane already owns. Without it the board dispatches the coding
// agent on `status: ready` even though `status: in-progress` and `manager: <lane>`
// say a peer session has the issue: two implementations of one issue, the
// second of which can only conflict (emergent.memory #990/#987).
func skipForeignIssueClaim(objectType string, head *graph.WorkObjectHead) bool {
	if objectType != "GitHubIssue" || head == nil {
		return false
	}
	return foreignIssueClaim(issueLabels(head.Properties))
}

func workSourceTriggerID(h *graph.WorkObjectHead) *string {
	if h == nil || h.Properties == nil {
		return nil
	}
	id, _ := h.Properties["source_trigger_id"].(string)
	if id == "" {
		return nil
	}
	return &id
}

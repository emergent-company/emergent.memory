package agents

import (
	"context"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// AgentDisabledSkipEvent describes a queued run retired because its agent was
// disabled before the run could execute.
//
// The run itself is not a failure: a disabled agent is an operator or breaker
// decision, so the run is skipped and its item is left dispatchable. The event
// exists because the code that owns the run cannot repair the state around it:
// the source-event claim that gated the delivery, and the head-bound `reviewed`
// check waiting for a verdict, both live in the sources module. Without a
// listener the claim stayed pending for ever and the check stayed in_progress
// for ever (issue #1699).
type AgentDisabledSkipEvent struct {
	ProjectID string
	RunID     string
	AgentID   string
	AgentName string
	// Reason is the persisted disabled_reason, when the row carries one.
	Reason string
	// SubjectObjectID is the work object the run was dispatched for, if any.
	SubjectObjectID string
	ObjectType      string
	// Head is the subject's current head when the skip could read it. It lets a
	// listener bind a head-scoped state (the review lane's `reviewed` check).
	Head *graph.WorkObjectHead
	// SourceSubject is the verified source identity persisted on the run, if any.
	SourceSubject *SourceSubject
}

// AgentDisabledSkipListener observes a run skipped for a disabled agent. It runs
// on the claiming worker goroutine, so implementations must be quick and must
// not fail the skip.
type AgentDisabledSkipListener func(ctx context.Context, ev AgentDisabledSkipEvent)

// AddAgentDisabledSkipListener registers a listener for disabled-agent skips.
// Registered once at construction by the sources module; nil-safe.
func (r *Repository) AddAgentDisabledSkipListener(fn AgentDisabledSkipListener) {
	if r == nil || fn == nil {
		return
	}
	r.agentDisabledSkipMu.Lock()
	defer r.agentDisabledSkipMu.Unlock()
	r.agentDisabledSkipListeners = append(r.agentDisabledSkipListeners, fn)
}

// NotifyAgentDisabledSkip fans a disabled-agent skip out to every listener. A
// listener panic must not take down the worker goroutine, and a listener error
// is that listener's responsibility to log.
func (r *Repository) NotifyAgentDisabledSkip(ctx context.Context, ev AgentDisabledSkipEvent) {
	if r == nil {
		return
	}
	r.agentDisabledSkipMu.RLock()
	listeners := append([]AgentDisabledSkipListener(nil), r.agentDisabledSkipListeners...)
	r.agentDisabledSkipMu.RUnlock()
	for _, fn := range listeners {
		func() {
			defer func() { _ = recover() }()
			fn(ctx, ev)
		}()
	}
}

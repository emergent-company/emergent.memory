package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/notifications/taxonomy"
	"github.com/emergent-company/emergent.memory/domain/skills"
)

// skillResourceType is the related-resource type a skill notification points at,
// so a future resolve-by-resource can find these rows.
const skillResourceType = "skill"

// skillProposalGroupKey is the coalescing key of the project's staged-proposal
// queue. Every staged proposal in one project keeps a single inbox row whose
// title names the queue depth, because the reviewer triages one list: one row per
// proposal turned a 99-deep backlog into 106 separate action-required items in a
// single project, which is an inbox nobody can read.
func skillProposalGroupKey(projectID string) string {
	return "skill.proposals:" + projectID
}

// skillProposalQueueTitle names the queue depth. pending < 0 means the depth
// could not be read, and the title then states no number rather than an invented
// or empty one.
func skillProposalQueueTitle(pending int) string {
	switch {
	case pending < 0:
		return "Skill proposals waiting for review"
	case pending == 1:
		return "1 skill proposal waiting for review"
	default:
		return fmt.Sprintf("%d skill proposals waiting for review", pending)
	}
}

// skillEventNotifier adapts the notifications service to the slice of it the
// skills domain needs. It lives here because cmd/server is the only place the
// two domains meet, which is what lets the skills domain declare its own
// interface and stay usable without notifications (CLI, dev MCP, tests).
type skillEventNotifier struct {
	svc *notifications.Service
}

// newSkillEventNotifier provides the lifecycle announcer for skill writes.
func newSkillEventNotifier(svc *notifications.Service) skills.SkillEventNotifier {
	return &skillEventNotifier{svc: svc}
}

// NotifySkillEvent fans one skill lifecycle event out to the project's members.
// The actor is passed through to the fan-out, which skips them at write time: a
// member is never notified about a skill they just wrote. Background producers
// (capture auto-apply) have no actor, which is correct — nobody present did it.
func (n *skillEventNotifier) NotifySkillEvent(ctx context.Context, projectID string, notice skills.SkillEventNotice) error {
	if _, ok := taxonomy.Lookup(notice.EventKey); !ok {
		// A producer bug must not take the skill write down with it, and an
		// unknown key would be rejected by Create for every member anyway.
		return fmt.Errorf("unknown skill notification event key %q", notice.EventKey)
	}

	details, err := json.Marshal(map[string]any{
		"skill_id":    notice.SkillID,
		"skill_name":  notice.SkillName,
		"author":      notice.Author,
		"author_kind": notice.AuthorKind,
	})
	if err != nil {
		return fmt.Errorf("marshal skill notification details: %w", err)
	}

	resourceType := skillResourceType
	skillID := notice.SkillID
	actionURL := "/skills/" + notice.SkillID
	actionLabel := "Open skill"
	in := notifications.CreateInput{
		EventKey:            notice.EventKey,
		Title:               notice.Title,
		Message:             notice.Message,
		Severity:            "info",
		Importance:          "other",
		RelatedResourceType: &resourceType,
		RelatedResourceID:   &skillID,
		ActionURL:           &actionURL,
		ActionLabel:         &actionLabel,
		Details:             details,
	}

	return n.svc.CreateForProjectMembers(ctx, projectID, in, notifications.FanoutOptions{ActorUserID: notice.ActorUserID})
}

// proposalNotifier adapts the same service to skills.ProposalNotifier, the hook
// the capture loop calls when a candidate is staged for human review. It is a
// separate provider because fx binds one provider to one type result; the two
// adapters are stateless and share only the service.
type proposalNotifier struct {
	svc *notifications.Service
}

// newSkillProposalNotifier provides the staged-proposal announcer.
func newSkillProposalNotifier(svc *notifications.Service) skills.ProposalNotifier {
	return &proposalNotifier{svc: svc}
}

// NotifySkillProposal announces a proposal waiting for human review. It is the
// only delivery a capture-enabled project gets in suggest mode, and for an
// agent's first proposal under auto, so it is required and actionable: the
// taxonomy supplies both and Create refuses to soften them (#1364).
//
// One row per project, not per proposal. The row is the queue: its title carries
// the depth, its message names the candidate just staged, and it reopens (after a
// member resolved it) when a new candidate arrives, because a fresh staging is a
// fresh reason to look. Reopening is what CreateOrReopenForProjectMembers adds
// over CreateForProjectMembers.
func (n *proposalNotifier) NotifySkillProposal(ctx context.Context, projectID, agentName, proposalID, kind, name string, pending int) {
	detail := map[string]any{
		"proposal_id": proposalID,
		"skill_name":  name,
		"kind":        kind,
		"agent":       agentName,
	}
	// -1 means the depth could not be read. Omit it rather than publish a
	// negative count that the title deliberately does not state.
	if pending >= 0 {
		detail["pending"] = pending
	}
	details, err := json.Marshal(detail)
	if err != nil {
		return
	}

	groupKey := skillProposalGroupKey(projectID)
	resourceType := skillResourceType
	actionURL := "/skills?status=pending"
	actionLabel := "Review proposals"
	message := fmt.Sprintf("%s wants to learn %q", agentName, name)
	if agentName == "" {
		message = fmt.Sprintf("A capture review wants to learn %q", name)
	}
	in := notifications.CreateInput{
		EventKey:            taxonomy.EventSkillProposalStaged,
		Title:               skillProposalQueueTitle(pending),
		Message:             message,
		Severity:            "info",
		Importance:          "important",
		RelatedResourceType: &resourceType,
		RelatedResourceID:   &proposalID,
		ActionURL:           &actionURL,
		ActionLabel:         &actionLabel,
		GroupKey:            &groupKey,
		Details:             details,
	}

	// A failed fan-out is logged by the service, not propagated into the capture
	// loop: the proposal is already persisted and the review surface lists it.
	_ = n.svc.CreateOrReopenForProjectMembers(ctx, projectID, in)
}

// proposalResolver adapts the same service to skills.ProposalResolver, the hook
// the proposal service calls once a proposal is applied or rejected. It is a
// separate provider because fx binds one provider to one type result.
type proposalResolver struct {
	svc *notifications.Service
}

// newSkillProposalResolver provides the staged-proposal resolver.
func newSkillProposalResolver(svc *notifications.Service) skills.ProposalResolver {
	return &proposalResolver{svc: svc}
}

// ResolveSkillProposal reconciles the queue row a staged proposal raised once
// that proposal is decided — applied (by a reviewer or the auto-apply guardrail)
// or rejected. The row is per project, so the decision cannot clear it
// unconditionally: the queue is resolved when it empties, corrected when it
// shrinks, and left alone when the depth could not be read.
func (n *proposalResolver) ResolveSkillProposal(ctx context.Context, projectID, proposalID string, remaining int) error {
	groupKey := skillProposalGroupKey(projectID)

	// The ungrouped row this proposal raised before the queue was coalesced still
	// names it, and the group reconcile below can never reach it. Clearing it is
	// a no-op for rows written since, and it covers the rolling-deploy window in
	// which an old replica writes one last per-proposal row (migration 00349 does
	// the bulk backfill).
	var legacyErr error
	if _, err := n.svc.ResolveUngroupedResource(ctx, projectID,
		taxonomy.EventSkillProposalStaged, skillResourceType, proposalID); err != nil {
		legacyErr = err
	}

	var groupErr error
	switch {
	case remaining < 0:
		// Unknown depth. Resolving here would clear an item that may still name
		// real work, and staging will correct the row on the next candidate.
	case remaining == 0:
		_, groupErr = n.svc.ResolveProjectGroup(ctx, projectID, groupKey)
	default:
		// The count is the only thing that changed: keep the member's read mark,
		// its row's message and the structured detail of the last candidate.
		details, err := json.Marshal(map[string]any{"pending": remaining})
		if err != nil {
			groupErr = err
			break
		}
		_, groupErr = n.svc.UpdateProjectGroup(ctx, projectID, groupKey,
			skillProposalQueueTitle(remaining), "", details)
	}
	return errors.Join(legacyErr, groupErr)
}

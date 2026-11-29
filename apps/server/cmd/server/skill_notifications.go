package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/notifications/taxonomy"
	"github.com/emergent-company/emergent.memory/domain/skills"
)

// skillResourceType is the related-resource type a skill notification points at,
// so a future resolve-by-resource can find these rows.
const skillResourceType = "skill"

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
func (n *proposalNotifier) NotifySkillProposal(ctx context.Context, projectID, agentName, proposalID, kind, name string) {
	details, err := json.Marshal(map[string]any{
		"proposal_id": proposalID,
		"skill_name":  name,
		"kind":        kind,
		"agent":       agentName,
	})
	if err != nil {
		return
	}

	resourceType := skillResourceType
	actionURL := "/skills?status=pending"
	actionLabel := "Review proposal"
	message := fmt.Sprintf("%s wants to learn %q", agentName, name)
	if agentName == "" {
		message = fmt.Sprintf("A capture review wants to learn %q", name)
	}
	in := notifications.CreateInput{
		EventKey:            taxonomy.EventSkillProposalStaged,
		Title:               "Skill proposal ready for review",
		Message:             message,
		Severity:            "info",
		Importance:          "important",
		RelatedResourceType: &resourceType,
		RelatedResourceID:   &proposalID,
		ActionURL:           &actionURL,
		ActionLabel:         &actionLabel,
		Details:             details,
	}

	// NotImplemented-style failure is not the caller's problem: the proposal is
	// already persisted and the review surface lists it, so a failed fan-out is
	// logged by the service, not propagated into the capture loop.
	_ = n.svc.CreateForProjectMembers(ctx, projectID, in)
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

// ResolveSkillProposal clears the action-required row a staged proposal raised.
// It matches on (project, resource type, resource id), which is why the publish
// side names the proposal as the related resource; resolving on the decision
// rather than on the click means an auto-applied proposal clears too.
func (n *proposalResolver) ResolveSkillProposal(ctx context.Context, projectID, proposalID string) error {
	_, err := n.svc.ResolveResource(ctx, projectID, skillResourceType, proposalID)
	return err
}

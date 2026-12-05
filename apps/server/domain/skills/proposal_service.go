package skills

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// ProposalResolver is an optional hook that keeps the inbox row a staged
// proposal raised in step with the queue behind it: corrected when the queue
// shrinks, resolved when it empties. Without it the row stays in the Action
// required tab and counts in the badge forever, because nothing else touches it.
//
// remaining is how many proposals the project still has pending after this
// decision. 0 resolves the row, a positive value corrects its text without
// reopening it, and -1 means the caller could not read the queue, so the row
// must be left exactly as it is — resolving on an unknown would clear an item
// that may still name real work.
//
// Wiring is optional for the same reason as ProposalNotifier: the core loop must
// work in a process with no notifications domain (CLI, dev MCP, tests).
type ProposalResolver interface {
	ResolveSkillProposal(ctx context.Context, projectID, proposalID string, remaining int) error
}

// pendingProposalDepth reads how many proposals the project still has undecided
// (staged or being applied). -1 means the read failed: a notification then
// states no number rather than claim an empty queue, and a resolver leaves its
// row alone rather than clear work that may still be real. Every caller on the
// notify/resolve path shares this, so the count a title reports and the count a
// decision measures against cannot disagree.
func pendingProposalDepth(ctx context.Context, repo *Repository, log *slog.Logger, projectID uuid.UUID) int {
	if repo == nil {
		return -1
	}
	n, err := repo.CountUndecidedProposals(ctx, projectID)
	if err != nil {
		log.Warn("failed to count pending skill proposals",
			logger.Error(err),
			slog.String("project_id", projectID.String()))
		return -1
	}
	return n
}

// LearnedSkillEnabler turns on the learned-skill loader for the agent that
// learned a skill. Applying a capture must make the skill available on that
// agent's next run with no second configuration step; the loader is the agent's
// own auto-load flag, and only the agents domain may write it. The interface
// lives here, implemented by agents, so this domain never imports agents.
//
// Optional: a process without the agents domain (tests, standalone tooling)
// still applies proposals; it just cannot flip the loader.
type LearnedSkillEnabler interface {
	EnsureLoadsLearnedSkills(ctx context.Context, projectID, agentID uuid.UUID) error
}

// ProposalService applies and rejects staged skill proposals. Apply is the one
// write path: it goes through the normal skills store so embeddings,
// content_hash and provenance stay consistent.
type ProposalService struct {
	repo     *Repository
	log      *slog.Logger
	resolver ProposalResolver
	notifier ProposalNotifier
	enabler  LearnedSkillEnabler
}

// NewProposalService creates the proposal applier.
func NewProposalService(repo *Repository, log *slog.Logger) *ProposalService {
	return &ProposalService{repo: repo, log: log.With(logger.Scope("skills.proposals"))}
}

// SetResolver installs the optional staged-proposal notification resolver.
func (s *ProposalService) SetResolver(r ProposalResolver) { s.resolver = r }

// SetNotifier installs the optional inbox notifier raised when an install
// proposal is staged. Without it the row is still reviewable from the API; it
// just does not raise the project's action-required item.
func (s *ProposalService) SetNotifier(n ProposalNotifier) { s.notifier = n }

// SetLearnedSkillEnabler installs the optional hook that turns on the learning
// agent's loader when its capture is applied.
func (s *ProposalService) SetLearnedSkillEnabler(e LearnedSkillEnabler) { s.enabler = e }

// ensureLoadsLearnedSkills makes an applied capture available to the agent that
// learned it. It runs after the proposal is marked applied, so a failure here
// reports a half-done review rather than undoing a committed write; the skill
// still exists, and the next apply (or a save from the agent page) flips the
// flag again.
func (s *ProposalService) ensureLoadsLearnedSkills(ctx context.Context, p *SkillProposal) {
	if s.enabler == nil || p == nil || p.AgentID == nil {
		return
	}
	// An install is a bundle a human chose from a source; it is never
	// auto-applied and is not this agent's learning. Deletes have nothing to
	// load. Creates and patches are the capture loop's own writes.
	if p.Kind != ProposalKindCreate && p.Kind != ProposalKindPatch {
		return
	}
	if err := s.enabler.EnsureLoadsLearnedSkills(ctx, p.ProjectID, *p.AgentID); err != nil {
		s.log.Warn("skill proposal applied but the learning agent's loader could not be enabled",
			slog.String("proposal_id", p.ID.String()),
			slog.String("agent_id", p.AgentID.String()),
			logger.Error(err),
		)
	}
}

// resolveProposal clears the staged-proposal notification after a decision. A
// failed resolve is logged, never returned: the decision has already committed,
// and a stale inbox row is not a failed review.
func (s *ProposalService) resolveProposal(ctx context.Context, p *SkillProposal) {
	if s.resolver == nil || p == nil {
		return
	}
	remaining := pendingProposalDepth(ctx, s.repo, s.log, p.ProjectID)
	if err := s.resolver.ResolveSkillProposal(ctx, p.ProjectID.String(), p.ID.String(), remaining); err != nil {
		s.log.Warn("failed to reconcile skill proposal notification",
			logger.Error(err),
			slog.String("proposal_id", p.ID.String()))
	}
}

// List returns proposals for a project (status "" means all).
func (s *ProposalService) List(ctx context.Context, projectID uuid.UUID, status string, limit int) ([]*SkillProposal, error) {
	// Sweep rows stranded mid-apply back to pending before reading, so a crash
	// between claim and write does not hide a proposal from the inbox forever.
	if n, err := s.repo.ReleaseStaleProposals(ctx, projectID); err != nil {
		s.log.Warn("failed to release stale proposals", logger.Error(err))
	} else if n > 0 {
		s.log.Info("released stale skill proposals", slog.Int64("count", n))
	}
	rows, err := s.repo.ListProposals(ctx, projectID, status, limit)
	if err != nil {
		return nil, err
	}
	// Compute live findings for pending rows so the reviewer sees the current
	// linter verdict even for proposals staged before a rule changed.
	for _, p := range rows {
		if p.Status == ProposalStatusPending && p.Kind != ProposalKindDelete {
			content, err := s.effectiveContent(ctx, p)
			if err != nil {
				continue
			}
			lint := LintSkill(p.Name, p.Description, content, s.repo.MaxContentSize())
			scan := ScanSkill(p.Name, content)
			if p.Kind == ProposalKindInstall {
				scan = ScanProposalBundle(p.Name, content, p.Files)
			}
			p.Findings = append(lint.Findings, scan.Findings...)
		}
	}
	return rows, nil
}

// Get loads one proposal scoped to a project.
func (s *ProposalService) Get(ctx context.Context, projectID, id uuid.UUID) (*SkillProposal, error) {
	p, err := s.repo.FindProposalByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.ProjectID != projectID {
		return nil, apperror.NewNotFound("skill proposal", id.String())
	}
	return p, nil
}

// Approve applies a pending proposal on behalf of a human reviewer.
func (s *ProposalService) Approve(ctx context.Context, projectID, proposalID, actorID uuid.UUID, note string) (*Skill, error) {
	if agentActor(ctx) {
		return nil, apperror.ErrForbidden.WithMessage("an agent may not approve its own proposal")
	}
	p, err := s.Get(ctx, projectID, proposalID)
	if err != nil {
		return nil, err
	}
	if p.Status != ProposalStatusPending && !staleApplying(p) {
		return nil, apperror.ErrConflict.WithMessage(fmt.Sprintf("proposal is %s, not pending", p.Status))
	}
	// Security scan is a hard gate even for a human approval: a credential leak
	// must never reach the library by clicking Approve. It judges the bytes the
	// proposal will actually write (patch fields win over the model's content).
	if p.Kind != ProposalKindDelete {
		content, err := s.effectiveContent(ctx, p)
		if err != nil {
			return nil, err
		}
		scan := ScanSkill(p.Name, content)
		if p.Kind == ProposalKindInstall {
			scan = ScanProposalBundle(p.Name, content, p.Files)
		}
		if !scan.Passed() {
			return nil, apperror.ErrValidation.WithMessage("proposal failed the security scan: " + scan.Findings[0].Message)
		}
	}
	return s.apply(ctx, p, &actorID, false, note)
}

// Reject marks a proposal rejected without touching the library.
func (s *ProposalService) Reject(ctx context.Context, projectID, proposalID, actorID uuid.UUID, note string) error {
	if agentActor(ctx) {
		return apperror.ErrForbidden.WithMessage("an agent may not review its own proposal")
	}
	p, err := s.Get(ctx, projectID, proposalID)
	if err != nil {
		return err
	}
	if p.Status != ProposalStatusPending && !staleApplying(p) {
		return apperror.ErrConflict.WithMessage(fmt.Sprintf("proposal is %s, not pending", p.Status))
	}
	ok, err := s.repo.MarkProposalRejected(ctx, p.ID, actorID, note)
	if err != nil {
		return err
	}
	if !ok {
		return apperror.ErrConflict.WithMessage("proposal is no longer reviewable")
	}
	s.resolveProposal(ctx, p)
	return nil
}

// Apply executes a proposal. auto=true is the background guardrail path and
// tightens (never relaxes) the checks: it refuses non-agent-created targets,
// locked/pinned drafts and deletes.
func (s *ProposalService) Apply(ctx context.Context, p *SkillProposal, actorID *uuid.UUID, auto bool) (*Skill, error) {
	if p == nil {
		return nil, apperror.ErrBadRequest.WithMessage("proposal is required")
	}
	if p.ID != uuid.Nil {
		if fresh, err := s.repo.FindProposalByID(ctx, p.ID); err == nil {
			p = fresh
		}
	}
	if p.Status != ProposalStatusPending && !staleApplying(p) {
		return nil, apperror.ErrConflict.WithMessage(fmt.Sprintf("proposal is %s, not pending", p.Status))
	}
	return s.apply(ctx, p, actorID, auto, "")
}

func (s *ProposalService) apply(ctx context.Context, p *SkillProposal, actorID *uuid.UUID, auto bool, note string) (*Skill, error) {
	// Claim before writing: two concurrent reviewers must not both apply.
	claimed, err := s.repo.ClaimProposal(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, apperror.ErrConflict.WithMessage("proposal is no longer reviewable (another reviewer may be applying it)")
	}

	var applied *Skill
	switch p.Kind {
	case ProposalKindCreate:
		applied, err = s.applyCreate(ctx, p)
	case ProposalKindPatch:
		applied, err = s.applyPatch(ctx, p, auto)
	case ProposalKindDelete:
		err = s.applyDelete(ctx, p, auto)
	case ProposalKindInstall:
		if auto {
			err = apperror.NewForbidden("an install is never auto-applied; a human must approve it")
			break
		}
		applied, err = s.applyInstall(ctx, p)
	default:
		err = apperror.ErrValidation.WithMessage("unknown proposal kind: " + p.Kind)
	}
	if err != nil {
		if auto {
			if markErr := s.repo.MarkProposalFailed(ctx, p.ID, err.Error()); markErr != nil {
				s.log.Warn("failed to mark proposal failed", logger.Error(markErr))
			}
		} else if markErr := s.repo.MarkProposalPending(ctx, p.ID, err.Error()); markErr != nil {
			s.log.Warn("failed to release proposal claim", logger.Error(markErr))
		}
		return nil, err
	}
	if err := s.repo.MarkProposalApplied(ctx, p.ID, actorID, auto, note); err != nil {
		// The mutation landed but the row could not be marked applied: only a
		// human decision that raced a slow apply (rejected/applied meanwhile)
		// reaches here. Surface it loudly — the library changed even though the
		// proposal's recorded status does not say so.
		s.log.Error("skill proposal write landed but the proposal could not be marked applied",
			slog.String("proposal_id", p.ID.String()),
			slog.String("kind", p.Kind),
			logger.Error(err),
		)
		return nil, err
	}
	// The proposal is decided: clear the action-required inbox item it raised,
	// whichever path decided it.
	s.resolveProposal(ctx, p)
	// Accepting a capture is the only configuration step: the agent that
	// learned it starts loading it from the next run.
	s.ensureLoadsLearnedSkills(ctx, p)
	if note != "" {
		s.log.Info("skill proposal applied", slog.String("proposal_id", p.ID.String()), slog.String("note", note))
	}
	return applied, nil
}

func (s *ProposalService) applyCreate(ctx context.Context, p *SkillProposal) (*Skill, error) {
	dto := CreateSkillDTO{Name: p.Name, Description: p.Description, Content: p.Content}
	if err := ValidateCreateSkill(dto, s.repo.MaxContentSize()); err != nil {
		return nil, err
	}
	if p.AgentName != "" && !strings.HasPrefix(p.Name, AgentSkillPrefix(p.AgentName)) {
		return nil, apperror.ErrValidation.WithMessage("learned skill name must start with the agent prefix")
	}
	meta := &SkillMetadata{
		Source:         SourceAgent,
		CreatedBy:      "agent",
		Author:         p.AgentName,
		LifecycleState: SkillLifecycleActive,
	}
	if p.AgentRunID != nil {
		meta.RunID = p.AgentRunID.String()
	}
	pid := p.ProjectID.String()
	sk := &Skill{
		Name:        p.Name,
		Description: p.Description,
		Content:     p.Content,
		Metadata:    meta,
		ProjectID:   &pid,
	}
	if err := s.repo.Create(ctx, sk); err != nil {
		return nil, err
	}
	return sk, nil
}

func (s *ProposalService) applyPatch(ctx context.Context, p *SkillProposal, auto bool) (*Skill, error) {
	if p.BaseSkillID == nil {
		return nil, apperror.ErrValidation.WithMessage("patch proposal has no target skill")
	}
	base, err := s.repo.FindByID(ctx, *p.BaseSkillID)
	if err != nil {
		return nil, err
	}
	if base.ProjectID == nil || *base.ProjectID != p.ProjectID.String() {
		return nil, apperror.ErrValidation.WithMessage("patch target is not in the proposal's project")
	}
	if auto {
		if !base.IsAgentCreated() || base.IsPinned() || base.IsLocked() ||
			base.LifecycleStateOrDefault() == SkillLifecycleArchived {
			return nil, apperror.ErrForbidden.WithMessage("auto-apply may only patch unpinned, unlocked, agent-created skills")
		}
	}
	if p.BaseContentHash != "" && base.ContentHashOf() != "" && p.BaseContentHash != base.ContentHashOf() {
		return nil, apperror.ErrConflict.WithMessage("skill changed since the proposal was staged; re-review it")
	}

	content, err := s.effectiveContent(ctx, p)
	if err != nil {
		return nil, apperror.ErrValidation.WithMessage(err.Error())
	}
	if strings.TrimSpace(content) == "" {
		return nil, apperror.ErrValidation.WithMessage("patch produced empty content")
	}
	desc := p.Description
	if strings.TrimSpace(desc) == "" {
		desc = base.Description
	}
	meta := SkillMetadata{}
	if base.Metadata != nil {
		meta = *base.Metadata
	}
	meta.LifecycleState = SkillLifecycleActive
	// Provenance of the original author is preserved; a patch does not
	// reassign ownership.
	updated, err := s.repo.Update(ctx, base.ID, &UpdateSkillDTO{
		Description: &desc,
		Content:     &content,
		Metadata:    &meta,
	})
	if err != nil {
		return nil, err
	}
	s.repo.RecordSkillPatch(ctx, base.ID, p.ProjectID.String())
	return updated, nil
}

func (s *ProposalService) applyDelete(ctx context.Context, p *SkillProposal, auto bool) error {
	if auto {
		return apperror.ErrForbidden.WithMessage("delete is never auto-applied")
	}
	if p.BaseSkillID == nil {
		return apperror.ErrValidation.WithMessage("delete proposal has no target skill")
	}
	base, err := s.repo.FindByID(ctx, *p.BaseSkillID)
	if err != nil {
		return err
	}
	if base.ProjectID == nil || *base.ProjectID != p.ProjectID.String() {
		return apperror.ErrValidation.WithMessage("delete target is not in the proposal's project")
	}
	if base.IsLocked() {
		return apperror.ErrForbidden.WithMessage("skill is locked; unlock it before deleting")
	}
	return s.repo.Delete(ctx, base.ID)
}

// agentActor reports whether the call is attributed to an agent run. Approval
// and rejection are human-only; the capture loop applies through Apply, which
// is the one path that may run as the agent.
func agentActor(ctx context.Context) bool {
	actorType, _, ok := auth.ActorFromContext(ctx)
	return ok && strings.EqualFold(actorType, "agent")
}

// staleApplying reports whether a proposal is stuck in `applying` with a claim
// old enough to be reclaimed. The pre-checks use it only to give a clear error;
// the atomic conditional update is the final authority, so a FRESH `applying`
// row is still refused there (the double-review guard). The age threshold is
// proposalClaimStaleAfter, shared with the SQL predicate and the inbox sweep.
func staleApplying(p *SkillProposal) bool {
	if p == nil || p.Status != ProposalStatusApplying {
		return false
	}
	return p.ClaimedAt == nil || p.ClaimedAt.Before(time.Now().Add(-proposalClaimStaleAfter))
}

// effectiveContent returns the bytes the proposal will write. Patch fields win
// over the model's `content`, because applyPatch rewrites the base from them;
// scanning or linting `content` instead would judge different bytes.
func (s *ProposalService) effectiveContent(ctx context.Context, p *SkillProposal) (string, error) {
	if p.Kind == ProposalKindDelete {
		return "", nil
	}
	if p.Kind == ProposalKindPatch && (p.PatchOld != "" || p.PatchNew != "") {
		if p.BaseSkillID == nil {
			return "", apperror.ErrValidation.WithMessage("patch proposal has no target skill")
		}
		base, err := s.repo.FindByID(ctx, *p.BaseSkillID)
		if err != nil {
			return "", err
		}
		return applyPatchContent(base.Content, p.PatchOld, p.PatchNew)
	}
	return p.Content, nil
}

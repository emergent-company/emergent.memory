package agents

import (
	"context"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/skills"
)

// NewLearnedSkillEnabler exposes "accepting a capture makes it available" to
// the skills review. The review writes the skill; this flips the one flag the
// next run's selection reads, so an approval needs no assign or settings save.
//
// The interface is declared by skills and depends on nothing here, so the
// dependency stays one-way (agents -> skills) and the composition root wires
// the two together.
func NewLearnedSkillEnabler(repo *Repository) skills.LearnedSkillEnabler {
	return learnedSkillEnabler{repo: repo}
}

type learnedSkillEnabler struct{ repo *Repository }

// EnsureLoadsLearnedSkills is nil-safe: a process that built this adapter
// without a repository (tests, partial wiring) has nothing to flip, and the
// proposal apply must still succeed.
func (e learnedSkillEnabler) EnsureLoadsLearnedSkills(ctx context.Context, projectID, agentID uuid.UUID) error {
	if e.repo == nil {
		return nil
	}
	return e.repo.EnableAutoLoadSkills(ctx, projectID.String(), agentID.String())
}

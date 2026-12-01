package skills

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallProposal_StageApproveWritesBundle(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)
	svc := NewProposalService(repo, slog.Default())

	plan, p, err := svc.StageInstall(ctx, InstallStageRequest{
		ProjectID: pid,
		AgentName: "diane",
		SourceRef: "https://example.com/skills/deploy-checklist",
		Evidence:  "the run is stuck on a deploy",
		SkillMD:   testSkillMD,
		Files: []InstallFileInput{{
			Path:    "scripts/deploy.sh",
			Content: "#!/bin/sh\necho deploy\n",
			Mode:    0o755,
		}},
	})
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.Equal(t, "deploy-checklist", plan.Name)
	assert.Equal(t, ProposalKindInstall, p.Kind)

	stored, err := repo.FindProposalByID(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, ProposalKindInstall, stored.Kind)
	assert.Equal(t, "https://example.com/skills/deploy-checklist", stored.SourceRef)
	require.Len(t, stored.Files, 1)
	assert.Equal(t, "scripts/deploy.sh", stored.Files[0].Path)
	assert.Equal(t, 0o755, stored.Files[0].Mode)

	applied, err := svc.Approve(ctx, pid, p.ID, uuid.New(), "looks good")
	require.NoError(t, err)
	require.NotNil(t, applied)
	assert.Equal(t, "deploy-checklist", applied.Name)
	require.NotNil(t, applied.Metadata)
	assert.Equal(t, SourceInstall, applied.Metadata.Source)
	assert.Equal(t, "agent", applied.Metadata.CreatedBy)

	files, err := repo.ListFilesWithContent(ctx, applied.ID)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "scripts/deploy.sh", files[0].Path)
	assert.Equal(t, 0o755, files[0].Mode)
	assert.Equal(t, "#!/bin/sh\necho deploy\n", string(files[0].Content))

	settled, err := repo.FindProposalByID(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, ProposalStatusApplied, settled.Status)
}

func TestInstallProposal_RejectWritesNothing(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)
	svc := NewProposalService(repo, slog.Default())

	_, p, err := svc.StageInstall(ctx, InstallStageRequest{
		ProjectID: pid,
		AgentName: "diane",
		SkillMD:   testSkillMD,
	})
	require.NoError(t, err)

	require.NoError(t, svc.Reject(ctx, pid, p.ID, uuid.New(), "not needed"))

	var count int
	require.NoError(t, db.NewSelect().TableExpr("kb.skills").
		Where("project_id = ? AND name = ?", pid, "deploy-checklist").
		ColumnExpr("count(*)").
		Scan(ctx, &count))
	assert.Zero(t, count, "a rejected install must write no skill")

	rejected, err := repo.FindProposalByID(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, ProposalStatusRejected, rejected.Status)
}

func TestInstallProposal_StageRefusesSecret(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)
	svc := NewProposalService(repo, slog.Default())

	_, p, err := svc.StageInstall(ctx, InstallStageRequest{
		ProjectID: pid,
		AgentName: "diane",
		SkillMD:   testSkillMD,
		Files: []InstallFileInput{{
			Path:    "scripts/leak.sh",
			Content: "TOKEN=ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n",
		}},
	})
	require.Error(t, err)
	assert.Nil(t, p)
	assert.Contains(t, err.Error(), "security scan")

	var count int
	require.NoError(t, db.NewSelect().TableExpr("kb.skill_proposals").
		Where("project_id = ?", pid).
		ColumnExpr("count(*)").
		Scan(ctx, &count))
	assert.Zero(t, count, "a refused install must create no proposal")
}

package skills

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type fakeInstallStager struct {
	gotReq *InstallStageRequest
	plan   *InstallPlan
	prop   *SkillProposal
	err    error
	calls  int
}

func (f *fakeInstallStager) StageInstall(_ context.Context, req InstallStageRequest) (*InstallPlan, *SkillProposal, error) {
	f.calls++
	f.gotReq = &req
	if f.err != nil {
		return nil, nil, f.err
	}
	return f.plan, f.prop, nil
}

func TestBuildSkillInstallToolNilStager(t *testing.T) {
	tool, err := BuildSkillInstallTool(SkillInstallToolDeps{})
	if err != nil {
		t.Fatalf("BuildSkillInstallTool: %v", err)
	}
	if tool != nil {
		t.Fatal("expected no tool without a stager")
	}
}

func TestInstallProposerStagesPlan(t *testing.T) {
	projectID := uuid.New()
	stager := &fakeInstallStager{
		plan: &InstallPlan{
			Name:        "deploy-checklist",
			Description: "Steps to run before deploying a service",
			SourceRef:   "https://example.com/skills/deploy-checklist",
			Files:       []ProposalFileMeta{{Path: "scripts/deploy.sh", Mode: 0o755, Size: 20, Executable: true}},
			Warnings:    []string{"scripts/deploy.sh is executable and will run inside the sandbox"},
			Findings:    []LintFinding{{Severity: LintSeverityWarning, Code: "missing_sections", Message: "add sections"}},
		},
		prop: &SkillProposal{ID: uuid.New()},
	}
	p := &installProposer{deps: SkillInstallToolDeps{
		Stager:    stager,
		ProjectID: projectID.String(),
		AgentName: "diane",
	}}

	out := p.propose(context.Background(), map[string]any{
		"skill_md": testSkillMD,
		"files": []any{map[string]any{
			"path":    "scripts/deploy.sh",
			"content": "#!/bin/sh\necho deploy\n",
			"mode":    float64(0o755),
		}},
		"source": "https://example.com/skills/deploy-checklist",
		"reason": "the run is stuck on a deploy",
	})

	if got := out["error"]; got != nil {
		t.Fatalf("error result: %v", got)
	}
	if stager.calls != 1 {
		t.Fatalf("stager calls = %d, want 1", stager.calls)
	}
	req := stager.gotReq
	if req.ProjectID != projectID {
		t.Errorf("project = %v", req.ProjectID)
	}
	if req.SkillMD != testSkillMD {
		t.Errorf("skill_md was not forwarded")
	}
	if len(req.Files) != 1 || req.Files[0].Path != "scripts/deploy.sh" || req.Files[0].Mode != 0o755 {
		t.Errorf("files = %+v", req.Files)
	}
	if req.SourceRef != "https://example.com/skills/deploy-checklist" {
		t.Errorf("source = %q", req.SourceRef)
	}
	if req.Evidence != "the run is stuck on a deploy" {
		t.Errorf("evidence = %q", req.Evidence)
	}
	if out["status"] != "pending_approval" {
		t.Errorf("status = %v", out["status"])
	}
	if out["proposal_id"] != stager.prop.ID.String() {
		t.Errorf("proposal_id = %v", out["proposal_id"])
	}
	if msg, _ := out["message"].(string); !strings.Contains(msg, "Nothing was installed") {
		t.Errorf("message = %q", msg)
	}
	if _, ok := out["files"]; !ok {
		t.Error("expected the plan's file list")
	}
	if _, ok := out["warnings"]; !ok {
		t.Error("expected the plan's warnings")
	}
	if _, ok := out["findings"]; !ok {
		t.Error("expected the plan's findings")
	}
}

func TestInstallProposerRefusesBadArguments(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		sub  string
	}{
		{name: "missing skill_md", args: map[string]any{}, sub: "skill_md"},
		{
			name: "files not an array",
			args: map[string]any{"skill_md": testSkillMD, "files": "nope"},
			sub:  "files must be an array",
		},
		{
			name: "file entry not an object",
			args: map[string]any{"skill_md": testSkillMD, "files": []any{"nope"}},
			sub:  "files[0]",
		},
		{
			name: "file path missing",
			args: map[string]any{"skill_md": testSkillMD, "files": []any{map[string]any{"content": "x"}}},
			sub:  "path is required",
		},
		{
			name: "mode not an integer",
			args: map[string]any{"skill_md": testSkillMD, "files": []any{map[string]any{
				"path": "a.sh", "content": "x", "mode": 1.5,
			}}},
			sub: "integer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stager := &fakeInstallStager{}
			p := &installProposer{deps: SkillInstallToolDeps{Stager: stager, ProjectID: uuid.New().String()}}
			out := p.propose(context.Background(), tc.args)
			msg, _ := out["error"].(string)
			if !strings.Contains(msg, tc.sub) {
				t.Errorf("error = %q, want it to contain %q", msg, tc.sub)
			}
			if stager.calls != 0 {
				t.Errorf("stager was called %d times; a refused call must write nothing", stager.calls)
			}
		})
	}
}

func TestInstallProposerSurfacesStagerRefusal(t *testing.T) {
	stager := &fakeInstallStager{err: errors.New("proposed skill failed the security scan: aws_access_key")}
	p := &installProposer{deps: SkillInstallToolDeps{Stager: stager, ProjectID: uuid.New().String()}}
	out := p.propose(context.Background(), map[string]any{"skill_md": testSkillMD})
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "security scan") {
		t.Errorf("error = %q", msg)
	}
}

func TestInstallProposerRequiresProject(t *testing.T) {
	stager := &fakeInstallStager{}
	p := &installProposer{deps: SkillInstallToolDeps{Stager: stager}}
	out := p.propose(context.Background(), map[string]any{"skill_md": testSkillMD})
	if msg, _ := out["error"].(string); !strings.Contains(msg, "no project") {
		t.Errorf("error = %q", msg)
	}
	if stager.calls != 0 {
		t.Errorf("stager was called %d times", stager.calls)
	}
}

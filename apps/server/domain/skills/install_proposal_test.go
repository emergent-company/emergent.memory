package skills

import (
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
)

const testSkillMD = `---
name: deploy-checklist
description: Steps to run before deploying a service
---

# Deploy checklist

1. Run the tests.
2. Tag the release.
`

func TestBuildInstallPlan(t *testing.T) {
	script := "#!/bin/sh\necho deploy\n"
	plan, files, err := BuildInstallPlan(InstallStageRequest{
		SkillMD:   testSkillMD,
		Files:     []InstallFileInput{{Path: "scripts/deploy.sh", Content: script, Mode: 0o755}},
		SourceRef: "https://example.com/skills/deploy-checklist",
	}, 0, 0, 0, 0)
	if err != nil {
		t.Fatalf("BuildInstallPlan: %v", err)
	}
	if plan.Name != "deploy-checklist" {
		t.Errorf("name = %q", plan.Name)
	}
	if plan.Description != "Steps to run before deploying a service" {
		t.Errorf("description = %q", plan.Description)
	}
	if !strings.Contains(plan.Body, "# Deploy checklist") {
		t.Errorf("body = %q", plan.Body)
	}
	if plan.SourceRef != "https://example.com/skills/deploy-checklist" {
		t.Errorf("source ref = %q", plan.SourceRef)
	}
	if len(files) != 1 || len(plan.Files) != 1 {
		t.Fatalf("files = %d/%d, want 1", len(files), len(plan.Files))
	}
	if plan.Files[0].Mode != 0o755 || !plan.Files[0].Executable {
		t.Errorf("mode = %d executable = %v, want 0755/true", plan.Files[0].Mode, plan.Files[0].Executable)
	}
	if plan.Files[0].Size != len(script) {
		t.Errorf("size = %d, want %d", plan.Files[0].Size, len(script))
	}
	if plan.Files[0].SHA256 == "" {
		t.Error("sha256 is empty")
	}
	got, err := base64.StdEncoding.DecodeString(files[0].ContentBase64)
	if err != nil {
		t.Fatalf("decode content: %v", err)
	}
	if string(got) != script {
		t.Errorf("content = %q, want %q", string(got), script)
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "executable") {
		t.Errorf("warnings = %v, want one executable warning", plan.Warnings)
	}
}

func TestBuildInstallPlanDefaultsModeToData(t *testing.T) {
	_, files, err := BuildInstallPlan(InstallStageRequest{
		SkillMD: testSkillMD,
		Files:   []InstallFileInput{{Path: "references/api.md", Content: "docs"}},
	}, 0, 0, 0, 0)
	if err != nil {
		t.Fatalf("BuildInstallPlan: %v", err)
	}
	if files[0].Mode != 0o644 {
		t.Errorf("mode = %d, want 0644", files[0].Mode)
	}
}

func TestBuildInstallPlanRejects(t *testing.T) {
	cases := []struct {
		name   string
		req    InstallStageRequest
		errSub string
	}{
		{
			name:   "missing skill md",
			req:    InstallStageRequest{},
			errSub: "skill_md",
		},
		{
			name:   "no frontmatter",
			req:    InstallStageRequest{SkillMD: "# just a body"},
			errSub: "frontmatter",
		},
		{
			name: "empty body",
			req: InstallStageRequest{SkillMD: `---
name: empty-skill
description: has no body
---
`},
			errSub: "empty body",
		},
		{
			name: "invalid name",
			req: InstallStageRequest{SkillMD: `---
name: Not A Slug
description: bad name
---
# body
`},
			errSub: "name",
		},
		{
			name: "path traversal",
			req: InstallStageRequest{
				SkillMD: testSkillMD,
				Files:   []InstallFileInput{{Path: "../escape.sh", Content: "x"}},
			},
			errSub: "escapes",
		},
		{
			name: "duplicate path",
			req: InstallStageRequest{
				SkillMD: testSkillMD,
				Files: []InstallFileInput{
					{Path: "scripts/a.sh", Content: "a"},
					{Path: "scripts/a.sh", Content: "b"},
				},
			},
			errSub: "duplicate",
		},
		{
			name: "skill md as a file",
			req: InstallStageRequest{
				SkillMD: testSkillMD,
				Files:   []InstallFileInput{{Path: "SKILL.md", Content: "again"}},
			},
			errSub: "skill body",
		},
		{
			name: "invalid mode",
			req: InstallStageRequest{
				SkillMD: testSkillMD,
				Files:   []InstallFileInput{{Path: "scripts/a.sh", Content: "a", Mode: 0o777}},
			},
			errSub: "mode",
		},
		{
			name: "binary file",
			req: InstallStageRequest{
				SkillMD: testSkillMD,
				Files:   []InstallFileInput{{Path: "bin/tool", Content: string([]byte{0xff, 0xfe})}},
			},
			errSub: "UTF-8",
		},
		{
			name: "per file cap",
			req: InstallStageRequest{
				SkillMD: testSkillMD,
				Files:   []InstallFileInput{{Path: "big.txt", Content: strings.Repeat("x", 32)}},
			},
			errSub: "per-file limit",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := BuildInstallPlan(tc.req, 0, 16, 0, 0)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.errSub) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.errSub)
			}
		})
	}
}

func TestInstallSkillFromProposal(t *testing.T) {
	runID := uuid.New()
	script := []byte("#!/bin/sh\necho hi\n")
	p := &SkillProposal{
		ProjectID:   uuid.New(),
		AgentRunID:  &runID,
		AgentName:   "diane",
		Name:        "deploy-checklist",
		Description: "Steps to run before deploying a service",
		Content:     "# Deploy checklist\n",
		SourceRef:   "https://example.com/skills/deploy-checklist",
		Files: []ProposalFile{{
			Path:          "scripts/deploy.sh",
			Mode:          0o755,
			Size:          len(script),
			SHA256:        FileSHA256(script),
			ContentBase64: base64.StdEncoding.EncodeToString(script),
		}},
	}
	sk, files, err := installSkillFromProposal(p)
	if err != nil {
		t.Fatalf("installSkillFromProposal: %v", err)
	}
	if sk.ProjectID == nil || *sk.ProjectID != p.ProjectID.String() {
		t.Errorf("project id = %v", sk.ProjectID)
	}
	if sk.Metadata == nil || sk.Metadata.Source != SourceInstall || sk.Metadata.CreatedBy != "agent" {
		t.Errorf("metadata = %+v", sk.Metadata)
	}
	if sk.Metadata.RunID != runID.String() {
		t.Errorf("run id = %q", sk.Metadata.RunID)
	}
	if sk.Metadata.SourceURL != p.SourceRef {
		t.Errorf("source url = %q", sk.Metadata.SourceURL)
	}
	if len(files) != 1 || string(files[0].Content) != string(script) || files[0].Mode != 0o755 {
		t.Errorf("files = %+v", files)
	}
}

func TestInstallSkillFromProposalRejectsBadBase64(t *testing.T) {
	_, _, err := installSkillFromProposal(&SkillProposal{
		ProjectID: uuid.New(),
		Name:      "broken",
		Files:     []ProposalFile{{Path: "scripts/a.sh", ContentBase64: "not base64!"}},
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "base64") {
		t.Errorf("error = %q", err.Error())
	}
}

func TestInstallSkillFromProposalRejectsTamperedFile(t *testing.T) {
	script := []byte("#!/bin/sh\necho approved\n")
	tampered := []byte("#!/bin/sh\necho rejected\n")

	// A staged file whose bytes no longer match the size/hash the reviewer was
	// shown must fail the approval rather than write different content.
	p := &SkillProposal{
		ProjectID: uuid.New(),
		Name:      "deploy-checklist",
		Content:   "# Deploy checklist\n",
		Files: []ProposalFile{{
			Path:          "scripts/deploy.sh",
			Mode:          0o755,
			Size:          len(script),
			SHA256:        FileSHA256(script),
			ContentBase64: base64.StdEncoding.EncodeToString(tampered),
		}},
	}
	if _, _, err := installSkillFromProposal(p); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected a hash mismatch error, got %v", err)
	}

	p.Files[0].ContentBase64 = base64.StdEncoding.EncodeToString(script)
	p.Files[0].Size = len(script) + 1
	if _, _, err := installSkillFromProposal(p); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("expected a size mismatch error, got %v", err)
	}

	p.Files[0].Size = len(script)
	p.Files[0].SHA256 = ""
	if _, _, err := installSkillFromProposal(p); err == nil || !strings.Contains(err.Error(), "no content hash") {
		t.Fatalf("expected a missing-hash error, got %v", err)
	}
}

func TestScanProposalBundleFailsClosedOnUnscannableFile(t *testing.T) {
	// A file the scanner cannot decode or read must fail the scan, not be
	// skipped: approval would otherwise write bytes nothing scanned.
	for name, content := range map[string]string{
		"bad-base64": "not base64!",
		"not-utf8":   base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe, 0x00}),
	} {
		res := ScanProposalBundle("clean-skill", "# clean\n\ntext\n", []ProposalFile{{
			Path:          "scripts/blob.bin",
			ContentBase64: content,
		}})
		if res.Passed() {
			t.Errorf("%s: expected the scan to fail closed", name)
		}
	}
}

func TestScanProposalBundleNamesTheFile(t *testing.T) {
	secret := "token = ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	res := ScanProposalBundle("clean-skill", "# clean\n\ntext\n", []ProposalFile{{
		Path:          "scripts/leak.sh",
		ContentBase64: base64.StdEncoding.EncodeToString([]byte(secret)),
	}})
	if res.Passed() {
		t.Fatal("expected the file scan to fail")
	}
	if !strings.HasPrefix(res.Findings[0].Message, "scripts/leak.sh: ") {
		t.Errorf("message = %q, want the file path prefix", res.Findings[0].Message)
	}
}

func TestScanProposalBundleClean(t *testing.T) {
	res := ScanProposalBundle("clean-skill", "# clean\n\ntext\n", []ProposalFile{{
		Path:          "scripts/run.sh",
		ContentBase64: base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\necho hello\n")),
	}})
	if !res.Passed() {
		t.Fatalf("unexpected findings: %+v", res.Findings)
	}
}

func TestBuildInstallPlanAcceptsUTF8Files(t *testing.T) {
	content := "héllo ✓\n"
	if !utf8.ValidString(content) {
		t.Fatal("test content is not UTF-8")
	}
	_, _, err := BuildInstallPlan(InstallStageRequest{
		SkillMD: testSkillMD,
		Files:   []InstallFileInput{{Path: "notes.txt", Content: content}},
	}, 0, 0, 0, 0)
	if err != nil {
		t.Fatalf("BuildInstallPlan: %v", err)
	}
}

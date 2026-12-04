package skills

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// InstallFileInput is one supporting file an agent wants to install, as it
// arrives from the model: a skill-relative path, its text content and the
// stored mode (0 defaults to 0644).
type InstallFileInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Mode    int    `json:"mode,omitempty"`
}

// InstallStageRequest is one agent-initiated install proposal. The bundle is
// captured here, at propose time; approval writes these exact bytes and never
// re-resolves SourceRef.
type InstallStageRequest struct {
	ProjectID uuid.UUID
	// AgentID is the agent definition id; AgentRunID the run that proposed it.
	AgentID    *uuid.UUID
	AgentRunID *uuid.UUID
	AgentName  string
	// SourceRef is where the agent found the skill (URL, repo@ref#path, catalog
	// name). Provenance only: nothing fetches it.
	SourceRef string
	// Evidence is the agent's reason for wanting the skill, rendered to the
	// reviewer.
	Evidence string
	// SkillMD is the complete SKILL.md document, including YAML frontmatter.
	SkillMD string
	// Files are the supporting files; SKILL.md must not be repeated here.
	Files []InstallFileInput
}

// ProposalFile is one staged bundle file. Content is base64 so a bundle can
// carry bytes that are not valid UTF-8 and so the value survives JSONB.
type ProposalFile struct {
	Path          string `json:"path"`
	Mode          int    `json:"mode"`
	Size          int    `json:"size"`
	SHA256        string `json:"sha256"`
	ContentBase64 string `json:"content_base64"`
}

// ProposalFileMeta is the metadata-only view of a staged bundle file: what the
// reviewer sees, never the bytes.
type ProposalFileMeta struct {
	Path       string `json:"path"`
	Size       int    `json:"size"`
	Mode       int    `json:"mode"`
	SHA256     string `json:"sha256"`
	Executable bool   `json:"executable"`
}

// proposalFileMetas maps staged files to their metadata-only view.
func proposalFileMetas(files []ProposalFile) []ProposalFileMeta {
	if len(files) == 0 {
		return nil
	}
	out := make([]ProposalFileMeta, len(files))
	for i, f := range files {
		out[i] = ProposalFileMeta{
			Path:       f.Path,
			Size:       f.Size,
			Mode:       f.Mode,
			SHA256:     f.SHA256,
			Executable: f.Mode&0o111 != 0,
		}
	}
	return out
}

// InstallPlan is the rendered plan of an install proposal: exactly what a
// reviewer is asked to approve. It is computed by the same bundle rules
// ingestion applies, so a plan that builds is a bundle that can be stored.
type InstallPlan struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Body        string             `json:"-"`
	Files       []ProposalFileMeta `json:"files,omitempty"`
	SourceRef   string             `json:"sourceRef,omitempty"`
	Warnings    []string           `json:"warnings,omitempty"`
	Findings    []LintFinding      `json:"findings,omitempty"`
}

// BuildInstallPlan parses and validates an agent's proposed bundle. It writes
// nothing; a rejected plan is a refusal with no side effect.
func BuildInstallPlan(req InstallStageRequest, maxContentSize, maxFileBytes, maxBundleBytes, maxBundleFiles int) (*InstallPlan, []ProposalFile, error) {
	if strings.TrimSpace(req.SkillMD) == "" {
		return nil, nil, apperror.NewValidation("skill_md (a SKILL.md document with YAML frontmatter) is required")
	}

	bundle, err := skillbundle.ParseSkillMarkdown([]byte(req.SkillMD))
	if err != nil {
		return nil, nil, apperror.NewValidation("invalid SKILL.md: " + err.Error())
	}
	if strings.TrimSpace(bundle.Body) == "" {
		return nil, nil, apperror.NewValidation("SKILL.md has an empty body")
	}
	if err := ValidateCreateSkill(CreateSkillDTO{
		Name:        bundle.Frontmatter.Name,
		Description: bundle.Frontmatter.Description,
		Content:     bundle.Body,
	}, maxContentSize); err != nil {
		return nil, nil, err
	}

	files := make([]ProposalFile, 0, len(req.Files))
	ruleFiles := make([]skillbundle.File, 0, len(req.Files))
	for _, f := range req.Files {
		if !utf8.ValidString(f.Content) {
			return nil, nil, apperror.NewValidation(fmt.Sprintf("file %q is not valid UTF-8; an agent-proposed install carries text files only", f.Path))
		}
		mode := f.Mode
		if mode == 0 {
			mode = skillbundle.FileModeData
		}
		files = append(files, ProposalFile{
			Path:          f.Path,
			Mode:          mode,
			Size:          len(f.Content),
			SHA256:        skillbundle.FileSHA256([]byte(f.Content)),
			ContentBase64: base64.StdEncoding.EncodeToString([]byte(f.Content)),
		})
		ruleFiles = append(ruleFiles, skillbundle.File{Path: f.Path, Mode: mode, Content: []byte(f.Content)})
	}
	if err := skillbundle.ValidateFiles(ruleFiles, maxFileBytes, maxBundleBytes, maxBundleFiles); err != nil {
		return nil, nil, apperror.NewValidation(err.Error())
	}

	plan := &InstallPlan{
		Name:        bundle.Frontmatter.Name,
		Description: bundle.Frontmatter.Description,
		Body:        bundle.Body,
		Files:       proposalFileMetas(files),
		SourceRef:   req.SourceRef,
	}
	for _, f := range files {
		if f.Size > 0 && f.Mode == skillbundle.FileModeExec {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s is executable and will run inside the sandbox", f.Path))
		}
	}
	return plan, files, nil
}

// ScanProposalBundle runs the deterministic security scan over an install
// proposal's body and every staged text file. A finding names the file it came
// from, so the reviewer can act on it.
func ScanProposalBundle(name, content string, files []ProposalFile) LintResult {
	r := ScanSkill(name, content)
	for _, f := range files {
		raw, err := base64.StdEncoding.DecodeString(f.ContentBase64)
		if err != nil {
			// Fail closed: a staged file the scanner cannot decode might still be
			// written by approval, so an unreadable file is a finding, not a skip.
			r.Add(LintSeverityError, "unreadable_file",
				fmt.Sprintf("%s: staged file is not valid base64 and cannot be scanned", f.Path))
			continue
		}
		if !utf8.Valid(raw) {
			r.Add(LintSeverityError, "unreadable_file",
				fmt.Sprintf("%s: staged file is not valid UTF-8 and cannot be scanned", f.Path))
			continue
		}
		fileResult := ScanSkill(name, string(raw))
		for _, finding := range fileResult.Findings {
			r.Add(finding.Severity, finding.Code, f.Path+": "+finding.Message)
		}
	}
	return r
}

// installSkillFiles decodes a proposal's staged files into the store's shape.
// The proposal was validated when it was staged, but a malformed row must fail
// the approval rather than write a partial bundle.
func installSkillFiles(p *SkillProposal) ([]SkillFile, error) {
	if len(p.Files) == 0 {
		return nil, nil
	}
	out := make([]SkillFile, 0, len(p.Files))
	for _, f := range p.Files {
		raw, err := base64.StdEncoding.DecodeString(f.ContentBase64)
		if err != nil {
			return nil, apperror.NewValidation(fmt.Sprintf("staged file %q is not valid base64", f.Path))
		}
		// The reviewer approved a size and hash, not an opaque blob. Verify the
		// bytes still match them so a row altered after staging cannot write
		// different content than the human approving the plan was shown.
		if f.SHA256 == "" {
			return nil, apperror.NewValidation(fmt.Sprintf("staged file %q has no content hash; refusing to write unverified bytes", f.Path))
		}
		if len(raw) != f.Size {
			return nil, apperror.NewValidation(fmt.Sprintf("staged file %q is %d bytes, not the %d the reviewer approved", f.Path, len(raw), f.Size))
		}
		if !strings.EqualFold(FileSHA256(raw), f.SHA256) {
			return nil, apperror.NewValidation(fmt.Sprintf("staged file %q does not match its approved content hash", f.Path))
		}
		out = append(out, SkillFile{Path: f.Path, Mode: f.Mode, Content: raw})
	}
	return out, nil
}

// installSkillFromProposal builds the skill an approval will write. It is pure
// so the provenance and bundle mapping are testable without a database.
func installSkillFromProposal(p *SkillProposal) (*Skill, []SkillFile, error) {
	files, err := installSkillFiles(p)
	if err != nil {
		return nil, nil, err
	}
	meta := &SkillMetadata{
		Source:         SourceInstall,
		CreatedBy:      "agent",
		Author:         p.AgentName,
		LifecycleState: SkillLifecycleActive,
		Location:       p.SourceRef,
	}
	if strings.HasPrefix(p.SourceRef, "http://") || strings.HasPrefix(p.SourceRef, "https://") {
		meta.SourceURL = p.SourceRef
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
	return sk, files, nil
}

// StageInstall validates an agent-proposed bundle and stages it for human
// approval. Nothing is written to the skill library: a refused plan returns an
// error and creates no row.
func (s *ProposalService) StageInstall(ctx context.Context, req InstallStageRequest) (*InstallPlan, *SkillProposal, error) {
	if req.ProjectID == uuid.Nil {
		return nil, nil, apperror.NewBadRequest("an install proposal requires a project")
	}
	plan, files, err := BuildInstallPlan(req,
		s.repo.MaxContentSize(), s.repo.MaxFileBytes(), s.repo.MaxBundleBytes(), s.repo.MaxBundleFiles())
	if err != nil {
		return nil, nil, err
	}
	// The security scan is a hard gate at stage time as well as approval time:
	// a credential leak is never worth staging for a reviewer to wave through.
	scan := ScanProposalBundle(plan.Name, plan.Body, files)
	if !scan.Passed() {
		return nil, nil, apperror.NewValidation("the proposed skill failed the security scan: " + scan.Findings[0].Message)
	}
	lint := LintSkill(plan.Name, plan.Description, plan.Body, s.repo.MaxContentSize())
	plan.Findings = append(lint.Findings, scan.Findings...)

	p := &SkillProposal{
		ProjectID:   req.ProjectID,
		AgentID:     req.AgentID,
		AgentRunID:  req.AgentRunID,
		AgentName:   req.AgentName,
		Kind:        ProposalKindInstall,
		Name:        plan.Name,
		Description: plan.Description,
		Content:     plan.Body,
		Files:       files,
		SourceRef:   req.SourceRef,
		Evidence:    req.Evidence,
		Source:      ProposalSourceForeground,
		Status:      ProposalStatusPending,
	}
	// StageInstall is deliberately exempt from skill_capture.maxPending: that cap
	// bounds the background capture producer, which has no human in the loop. An
	// install is staged by a foreground request naming the skill and its files, so
	// refusing it because the review queue is deep would block the thing the
	// caller explicitly asked for. The queue it lands in still shows the real
	// depth, and rejecting installs is the reviewer's call.
	if err := s.repo.CreateProposal(ctx, p); err != nil {
		return nil, nil, err
	}
	plan.SourceRef = p.SourceRef
	if s.notifier != nil {
		s.notifier.NotifySkillProposal(ctx, p.ProjectID.String(), p.AgentName, p.ID.String(), p.Kind, p.Name,
			pendingProposalDepth(ctx, s.repo, s.log, p.ProjectID))
	}
	s.log.Info("skill install proposal staged",
		"proposal_id", p.ID.String(),
		"name", p.Name,
		"files", len(files),
	)
	return plan, p, nil
}

// applyInstall writes an approved install proposal through the normal store, in
// one transaction with its bundle.
func (s *ProposalService) applyInstall(ctx context.Context, p *SkillProposal) (*Skill, error) {
	if err := ValidateCreateSkill(CreateSkillDTO{
		Name:        p.Name,
		Description: p.Description,
		Content:     p.Content,
	}, s.repo.MaxContentSize()); err != nil {
		return nil, err
	}
	sk, files, err := installSkillFromProposal(p)
	if err != nil {
		return nil, err
	}
	if err := s.repo.CreateWithFiles(ctx, sk, files); err != nil {
		return nil, err
	}
	return sk, nil
}

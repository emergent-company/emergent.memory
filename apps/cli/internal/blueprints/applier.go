package blueprints

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	sdkagents "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/agentdefinitions"
	sdkruntime "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/agents"
	sdkprojects "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/projects"
	sdkschemas "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemas"
	sdkskills "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
)

// Blueprinter orchestrates creating or updating packs, agent definitions, and skills.
type Blueprinter struct {
	projects      *sdkprojects.Client
	projectID     string
	packs         *sdkschemas.Client
	agents        *sdkagents.Client
	runtimeAgents *sdkruntime.Client
	skills        *sdkskills.Client
	dryRun        bool
	upgrade       bool
	mergeTypes    bool
	out           io.Writer

	// packsByName is populated at the start of Run so printResult can show type counts.
	packsByName map[string]PackFile
}

// NewBlueprintsApplier creates a Blueprinter. out receives human-readable
// progress lines; if nil, os.Stdout is used.
func NewBlueprintsApplier(
	projects *sdkprojects.Client,
	projectID string,
	packs *sdkschemas.Client,
	agents *sdkagents.Client,
	runtimeAgents *sdkruntime.Client,
	skills *sdkskills.Client,
	dryRun bool,
	upgrade bool,
	out io.Writer,
) *Blueprinter {
	if out == nil {
		out = os.Stdout
	}
	return &Blueprinter{
		projects:      projects,
		projectID:     projectID,
		packs:         packs,
		agents:        agents,
		runtimeAgents: runtimeAgents,
		skills:        skills,
		dryRun:        dryRun,
		upgrade:       upgrade,
		out:           out,
	}
}

// SetMergeTypes controls whether pack assignment merges incoming object types
// into existing registered types (AssignPackRequest.Merge). It must only be set
// after the user has confirmed the merge (or passed --merge-types).
func (b *Blueprinter) SetMergeTypes(merge bool) {
	b.mergeTypes = merge
}

// Run applies the given project config, packs, agents, and skills, returning one BlueprintsResult per resource.
func (b *Blueprinter) Run(ctx context.Context, project *ProjectFile, packs []PackFile, agents []AgentFile, skills []SkillFile) ([]BlueprintsResult, error) {
	var results []BlueprintsResult

	// Build name→pack lookup for richer output.
	b.packsByName = make(map[string]PackFile, len(packs))
	for _, p := range packs {
		b.packsByName[p.Name] = p
	}

	if b.dryRun {
		// Dry-run: print what would happen, make zero API calls.
		if project != nil {
			results = append(results, b.dryRunProject(project))
		}
		results = append(results, b.dryRunPacks(packs)...)
		results = append(results, b.dryRunAgents(agents)...)
		results = append(results, b.dryRunSkills(skills)...)
		b.printSummary(results, true)
		return results, nil
	}

	// Apply project config first (if present).
	if project != nil {
		r := b.applyProject(ctx, project)
		results = append(results, r)
		b.printResult(r)
	}

	// Fetch existing resources once up front (only when there are items to apply).
	existingPacks, err := b.fetchExistingPacks(ctx)
	if err != nil {
		return nil, fmt.Errorf("list existing packs: %w", err)
	}

	var existingAgents map[string]sdkagents.AgentDefinitionSummary
	if len(agents) > 0 {
		existingAgents, err = b.fetchExistingAgents(ctx)
		if err != nil {
			return nil, fmt.Errorf("list existing agents: %w", err)
		}
	}

	var existingSkills map[string]*sdkskills.Skill
	if len(skills) > 0 {
		existingSkills, err = b.fetchExistingSkills(ctx)
		if err != nil {
			return nil, fmt.Errorf("list existing skills: %w", err)
		}
	}

	// Apply packs.
	for _, p := range packs {
		r := b.blueprintPack(ctx, p, existingPacks)
		results = append(results, r)
		b.printResult(r)
	}

	// Apply agents.
	for _, ag := range agents {
		r := b.blueprintAgent(ctx, ag, existingAgents)
		results = append(results, r)
		b.printResult(r)
	}

	// Apply skills.
	for _, sk := range skills {
		r := b.blueprintSkill(ctx, sk, existingSkills)
		results = append(results, r)
		b.printResult(r)
	}

	b.printSummary(results, false)
	return results, nil
}

// ──────────────────────────────────────────────
// Project application
// ──────────────────────────────────────────────

// applyProject sets project-level settings from the blueprint project file.
// It always applies (no skip/upgrade logic — the operation is idempotent).
func (b *Blueprinter) applyProject(ctx context.Context, pf *ProjectFile) BlueprintsResult {
	if strings.TrimSpace(pf.ProjectInfo) == "" {
		return BlueprintsResult{
			ResourceType: "project",
			Name:         "project info",
			SourceFile:   pf.SourceFile,
			Action:       BlueprintsActionSkipped,
		}
	}

	info := pf.ProjectInfo
	_, err := b.projects.Update(ctx, b.projectID, &sdkprojects.UpdateProjectRequest{
		ProjectInfo: &info,
	})
	if err != nil {
		return BlueprintsResult{
			ResourceType: "project",
			Name:         "project info",
			SourceFile:   pf.SourceFile,
			Action:       BlueprintsActionError,
			Error:        fmt.Errorf("update project info: %w", err),
		}
	}
	return BlueprintsResult{
		ResourceType: "project",
		Name:         "project info",
		SourceFile:   pf.SourceFile,
		Action:       BlueprintsActionUpdated,
	}
}

// ──────────────────────────────────────────────
// Pack application
// ──────────────────────────────────────────────

func (b *Blueprinter) blueprintPack(ctx context.Context, p PackFile, existing map[string]sdkschemas.MemorySchemaListItem) BlueprintsResult {
	item, found := existing[p.Name]

	if !found {
		return b.createPack(ctx, p)
	}

	if b.upgrade {
		return b.updatePack(ctx, p, item.ID)
	}

	return BlueprintsResult{
		ResourceType: "pack",
		Name:         p.Name,
		SourceFile:   p.SourceFile,
		Action:       BlueprintsActionSkipped,
	}
}

func (b *Blueprinter) createPack(ctx context.Context, p PackFile) BlueprintsResult {
	objSchemas, relSchemas, uiCfgs, exPrompts, err := marshalPackSchemas(p)
	if err != nil {
		return BlueprintsResult{ResourceType: "pack", Name: p.Name, SourceFile: p.SourceFile,
			Action: BlueprintsActionError, Error: err}
	}

	req := &sdkschemas.CreatePackRequest{
		Name:                         p.Name,
		Version:                      p.Version,
		ObjectTypeSchemasSnake:       objSchemas,
		RelationshipTypeSchemasSnake: relSchemas,
		UIConfigsSnake:               uiCfgs,
		ExtractionPromptsSnake:       exPrompts,
		Migrations:                   p.Migrations,
	}
	if p.Description != "" {
		req.Description = &p.Description
	}
	if p.Author != "" {
		req.Author = &p.Author
	}
	if p.License != "" {
		req.License = &p.License
	}
	if p.RepositoryURL != "" {
		req.RepositoryURL = &p.RepositoryURL
	}
	if p.DocumentationURL != "" {
		req.DocumentationURL = &p.DocumentationURL
	}

	created, err := b.packs.CreatePack(ctx, req)
	if err != nil {
		return BlueprintsResult{ResourceType: "pack", Name: p.Name, SourceFile: p.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("create pack: %w", err)}
	}

	// Assign to current project.
	assigned, err := b.packs.AssignPack(ctx, &sdkschemas.AssignPackRequest{
		SchemaID: created.ID,
		Merge:    b.mergeTypes,
	})
	if err != nil {
		return BlueprintsResult{ResourceType: "pack", Name: p.Name, SourceFile: p.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("assign pack: %w", err)}
	}

	return BlueprintsResult{
		ResourceType:  "pack",
		Name:          p.Name,
		SourceFile:    p.SourceFile,
		Action:        BlueprintsActionCreated,
		ShadowedTypes: assigned.ShadowedTypes,
	}
}

func (b *Blueprinter) updatePack(ctx context.Context, p PackFile, packID string) BlueprintsResult {
	objSchemas, relSchemas, uiCfgs, exPrompts, err := marshalPackSchemas(p)
	if err != nil {
		return BlueprintsResult{ResourceType: "pack", Name: p.Name, SourceFile: p.SourceFile,
			Action: BlueprintsActionError, Error: err}
	}

	ver := p.Version
	req := &sdkschemas.UpdatePackRequest{
		Version:                 &ver,
		ObjectTypeSchemas:       objSchemas,
		RelationshipTypeSchemas: relSchemas,
		UIConfigs:               uiCfgs,
		ExtractionPrompts:       exPrompts,
		Migrations:              p.Migrations,
	}
	if p.Description != "" {
		req.Description = &p.Description
	}
	if p.Author != "" {
		req.Author = &p.Author
	}
	if p.License != "" {
		req.License = &p.License
	}
	if p.RepositoryURL != "" {
		req.RepositoryURL = &p.RepositoryURL
	}
	if p.DocumentationURL != "" {
		req.DocumentationURL = &p.DocumentationURL
	}

	if _, err := b.packs.UpdatePack(ctx, packID, req); err != nil {
		return BlueprintsResult{ResourceType: "pack", Name: p.Name, SourceFile: p.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("update pack: %w", err)}
	}

	// Re-assign after every upgrade so the updated pack's type definitions reach
	// the project registry (an upgrade is an idempotent "refresh this pack"
	// operation). The server replaces types this pack owns and follows
	// Merge for types owned by other packs, so Merge only needs to be set when
	// the caller confirmed a cross-pack merge in the preflight.
	assigned, err := b.packs.AssignPack(ctx, &sdkschemas.AssignPackRequest{
		SchemaID: packID,
		Merge:    b.mergeTypes,
	})
	if err != nil {
		return BlueprintsResult{ResourceType: "pack", Name: p.Name, SourceFile: p.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("assign pack: %w", err)}
	}

	return BlueprintsResult{
		ResourceType:  "pack",
		Name:          p.Name,
		SourceFile:    p.SourceFile,
		Action:        BlueprintsActionUpdated,
		ShadowedTypes: assigned.ShadowedTypes,
	}
}

// ──────────────────────────────────────────────
// Agent application
// ──────────────────────────────────────────────

func (b *Blueprinter) blueprintAgent(ctx context.Context, ag AgentFile, existing map[string]sdkagents.AgentDefinitionSummary) BlueprintsResult {
	item, found := existing[ag.Name]

	if !found {
		return b.createAgent(ctx, ag)
	}

	if b.upgrade {
		return b.updateAgent(ctx, ag, item.ID)
	}

	// Definition already exists and upgrade is off: still reconcile the runtime
	// agent so a retry after a definition-created/runtime-failed run recovers.
	// ensureRuntimeAgent is idempotent and ownership-gated, so this is safe for
	// foreign/manual agents too.
	if err := b.ensureRuntimeAgent(ctx, ag, item.ID); err != nil {
		return BlueprintsResult{
			ResourceType: "agent",
			Name:         ag.Name,
			SourceFile:   ag.SourceFile,
			Action:       BlueprintsActionError,
			Error:        fmt.Errorf("reconcile runtime agent: %w", err),
		}
	}

	return BlueprintsResult{
		ResourceType:   "agent",
		Name:           ag.Name,
		SourceFile:     ag.SourceFile,
		Action:         BlueprintsActionSkipped,
		RuntimeTrigger: ag.runtimeTriggerType(),
	}
}

func (b *Blueprinter) createAgent(ctx context.Context, ag AgentFile) BlueprintsResult {
	req := agentFileToCreateRequest(ag)
	resp, err := b.agents.Create(ctx, req)
	if err != nil {
		return BlueprintsResult{ResourceType: "agent", Name: ag.Name, SourceFile: ag.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("create agent: %w", err)}
	}
	if err := b.ensureRuntimeAgent(ctx, ag, resp.Data.ID); err != nil {
		return BlueprintsResult{ResourceType: "agent", Name: ag.Name, SourceFile: ag.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("create runtime agent: %w", err)}
	}
	return BlueprintsResult{ResourceType: "agent", Name: ag.Name, SourceFile: ag.SourceFile,
		Action: BlueprintsActionCreated, RuntimeTrigger: ag.runtimeTriggerType()}
}

func (b *Blueprinter) updateAgent(ctx context.Context, ag AgentFile, agentID string) BlueprintsResult {
	req := agentFileToUpdateRequest(ag)
	if _, err := b.agents.Update(ctx, agentID, req); err != nil {
		return BlueprintsResult{ResourceType: "agent", Name: ag.Name, SourceFile: ag.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("update agent: %w", err)}
	}
	if err := b.ensureRuntimeAgent(ctx, ag, agentID); err != nil {
		return BlueprintsResult{ResourceType: "agent", Name: ag.Name, SourceFile: ag.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("update runtime agent: %w", err)}
	}
	return BlueprintsResult{ResourceType: "agent", Name: ag.Name, SourceFile: ag.SourceFile,
		Action: BlueprintsActionUpdated, RuntimeTrigger: ag.runtimeTriggerType()}
}

// ──────────────────────────────────────────────
// Skill application
// ──────────────────────────────────────────────

func (b *Blueprinter) blueprintSkill(ctx context.Context, sk SkillFile, existing map[string]*sdkskills.Skill) BlueprintsResult {
	item, found := existing[sk.Name]

	if !found {
		return b.createSkill(ctx, sk)
	}

	if b.upgrade {
		return b.updateSkill(ctx, sk, item.ID)
	}

	return BlueprintsResult{
		ResourceType: "skill",
		Name:         sk.Name,
		SourceFile:   sk.SourceFile,
		Action:       BlueprintsActionSkipped,
	}
}

func (b *Blueprinter) createSkill(ctx context.Context, sk SkillFile) BlueprintsResult {
	req := &sdkskills.CreateSkillRequest{
		Name:        sk.Name,
		Description: sk.Description,
		Content:     sk.Content,
		Metadata:    skillProvenanceMetadata(sk),
	}
	// Global skill — empty projectID
	created, err := b.skills.Create(ctx, "", req)
	if err != nil {
		return BlueprintsResult{ResourceType: "skill", Name: sk.Name, SourceFile: sk.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("create skill: %w", err)}
	}
	if sk.Files != nil {
		if err := b.putSkillFiles(ctx, created.ID, sk); err != nil {
			return BlueprintsResult{ResourceType: "skill", Name: sk.Name, SourceFile: sk.SourceFile,
				Action: BlueprintsActionError, Error: fmt.Errorf("create skill: store supporting files: %w", err)}
		}
	}
	return BlueprintsResult{ResourceType: "skill", Name: sk.Name, SourceFile: sk.SourceFile, Action: BlueprintsActionCreated}
}

func (b *Blueprinter) updateSkill(ctx context.Context, sk SkillFile, skillID string) BlueprintsResult {
	desc := sk.Description
	content := sk.Content
	req := &sdkskills.UpdateSkillRequest{
		Description: &desc,
		Content:     &content,
		Metadata:    skillProvenanceMetadata(sk),
	}
	if _, err := b.skills.Update(ctx, skillID, req); err != nil {
		return BlueprintsResult{ResourceType: "skill", Name: sk.Name, SourceFile: sk.SourceFile,
			Action: BlueprintsActionError, Error: fmt.Errorf("update skill: %w", err)}
	}
	// The source directory is authoritative: replacing the bundle is what makes
	// a removed file disappear on upgrade. A nil Files slice means the source
	// did not describe a bundle, so the stored one is left alone.
	if sk.Files != nil {
		if err := b.putSkillFiles(ctx, skillID, sk); err != nil {
			return BlueprintsResult{ResourceType: "skill", Name: sk.Name, SourceFile: sk.SourceFile,
				Action: BlueprintsActionError, Error: fmt.Errorf("update skill: replace supporting files: %w", err)}
		}
	}
	return BlueprintsResult{ResourceType: "skill", Name: sk.Name, SourceFile: sk.SourceFile, Action: BlueprintsActionUpdated}
}

// putSkillFiles replaces a skill's whole stored bundle with the files carried by
// the blueprint's skill directory, so a body that references scripts/ or
// references/ finds them in the agent sandbox.
func (b *Blueprinter) putSkillFiles(ctx context.Context, skillID string, sk SkillFile) error {
	files := make([]sdkskills.PutSkillFile, len(sk.Files))
	for i, f := range sk.Files {
		files[i] = sdkskills.PutSkillFile{
			Path:          f.Path,
			ContentBase64: base64.StdEncoding.EncodeToString(f.Content),
			Mode:          f.Mode,
		}
	}
	_, err := b.skills.PutFiles(ctx, skillID, &sdkskills.PutSkillFilesRequest{Files: files})
	return err
}

// skillProvenanceMetadata merges a skill file's frontmatter metadata with
// blueprint provenance: source="blueprint" (always set), plus license/version
// from the SKILL.md frontmatter when present. Existing metadata keys are
// preserved; explicit top-level license/version override nested metadata values.
func skillProvenanceMetadata(sk SkillFile) map[string]any {
	meta := make(map[string]any, len(sk.Metadata)+3)
	for k, v := range sk.Metadata {
		meta[k] = v
	}
	meta["source"] = "blueprint"
	if sk.License != "" {
		meta["license"] = sk.License
	}
	if sk.Version != "" {
		meta["version"] = sk.Version
	}
	return meta
}

// ──────────────────────────────────────────────
// Dry-run helpers
// ──────────────────────────────────────────────

func (b *Blueprinter) dryRunProject(pf *ProjectFile) BlueprintsResult {
	if strings.TrimSpace(pf.ProjectInfo) == "" {
		fmt.Fprintf(b.out, "[dry-run] project info is empty — would skip\n")
		return BlueprintsResult{ResourceType: "project", Name: "project info", SourceFile: pf.SourceFile, Action: BlueprintsActionSkipped}
	}
	fmt.Fprintf(b.out, "[dry-run] would set project_info on project %q (%s)\n", b.projectID, pf.SourceFile)
	return BlueprintsResult{ResourceType: "project", Name: "project info", SourceFile: pf.SourceFile, Action: BlueprintsActionUpdated}
}

func (b *Blueprinter) dryRunPacks(packs []PackFile) []BlueprintsResult {
	results := make([]BlueprintsResult, 0, len(packs))
	for _, p := range packs {
		action := "create"
		if b.upgrade {
			action = "create or update"
		}
		fmt.Fprintf(b.out, "[dry-run] would %s pack %q (%s)\n", action, p.Name, p.SourceFile)
		results = append(results, BlueprintsResult{
			ResourceType: "pack",
			Name:         p.Name,
			SourceFile:   p.SourceFile,
			Action:       BlueprintsActionCreated, // treat as "would create" for count purposes
		})
	}
	return results
}

func (b *Blueprinter) dryRunAgents(agents []AgentFile) []BlueprintsResult {
	results := make([]BlueprintsResult, 0, len(agents))
	for _, ag := range agents {
		action := "create"
		if b.upgrade {
			action = "create or update"
		}
		runtimeTrigger := ag.runtimeTriggerType()
		source := ""
		if ag.SourceFile != "" {
			source = " (" + ag.SourceFile + ")"
		}
		if runtimeTrigger != "" {
			fmt.Fprintf(b.out, "[dry-run] would %s runtime agent %q%s (trigger: %s)\n", action, ag.Name, source, runtimeTrigger)
		} else {
			fmt.Fprintf(b.out, "[dry-run] would %s definition %q%s (definition only; trigger manually or add triggerType)\n", action, ag.Name, source)
		}
		results = append(results, BlueprintsResult{
			ResourceType:   "agent",
			Name:           ag.Name,
			SourceFile:     ag.SourceFile,
			Action:         BlueprintsActionCreated,
			RuntimeTrigger: runtimeTrigger,
		})
	}
	return results
}

func (b *Blueprinter) dryRunSkills(skills []SkillFile) []BlueprintsResult {
	results := make([]BlueprintsResult, 0, len(skills))
	for _, sk := range skills {
		action := "create"
		if b.upgrade {
			action = "create or update"
		}
		files := ""
		if len(sk.Files) > 0 {
			files = fmt.Sprintf(" with %d supporting file(s)", len(sk.Files))
		}
		_, _ = fmt.Fprintf(b.out, "[dry-run] would %s skill %q%s (%s)\n", action, sk.Name, files, sk.SourceFile)
		results = append(results, BlueprintsResult{
			ResourceType: "skill",
			Name:         sk.Name,
			SourceFile:   sk.SourceFile,
			Action:       BlueprintsActionCreated,
		})
	}
	return results
}

// ──────────────────────────────────────────────
// Output helpers
// ──────────────────────────────────────────────

// packDetail returns a parenthetical detail string like "(21 object types, 42 relationship types)"
// for a pack result. Returns "" if the pack is not found in the map.
func packDetail(name string, packsByName map[string]PackFile) string {
	p, ok := packsByName[name]
	if !ok {
		return ""
	}
	nObj := len(p.ObjectTypes)
	nRel := len(p.RelationshipTypes)
	if nObj == 0 && nRel == 0 {
		return ""
	}
	parts := make([]string, 0, 2)
	if nObj > 0 {
		parts = append(parts, fmt.Sprintf("%d object types", nObj))
	}
	if nRel > 0 {
		parts = append(parts, fmt.Sprintf("%d relationship types", nRel))
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func (b *Blueprinter) printResult(r BlueprintsResult) {
	label := b.resultLabel(r)
	switch r.Action {
	case BlueprintsActionCreated:
		fmt.Fprintf(b.out, "  created  %s\n", label)
	case BlueprintsActionUpdated:
		fmt.Fprintf(b.out, "  updated  %s\n", label)
	case BlueprintsActionSkipped:
		if r.ResourceType == "agent" {
			// The definition already exists, but a triggered agent's runtime row
			// is still reconciled below; say so rather than implying the runtime
			// agent was skipped too.
			note := "definition only — trigger manually or add triggerType"
			if r.RuntimeTrigger != "" {
				note = fmt.Sprintf("runtime agent ensured, trigger: %s", r.RuntimeTrigger)
			}
			fmt.Fprintf(b.out, "  skipped  definition %q (already exists; use --upgrade to update; %s)\n", r.Name, note)
			return
		}
		fmt.Fprintf(b.out, "  skipped  %s (already exists; use --upgrade to update)\n", label)
	case BlueprintsActionError:
		fmt.Fprintf(b.out, "  error    %s %q: %v\n", r.ResourceType, r.Name, r.Error)
	}

	// A cross-pack skip whose read paths resolve the newly installed pack also
	// moves the registry owner to it (#1589). A project-authored row or a
	// cross-scope fork keeps its owner, and only a merge takes it over (#338).
	// Say which happened on the pack's output line group rather than leaving the
	// operator to discover the disagreement with `memory schemas get`.
	for _, s := range r.ShadowedTypes {
		owner := s.RegistryOwnerPack
		if owner == "" {
			owner = "unknown"
		}
		if s.RegistryOwnerMoved {
			_, _ = fmt.Fprintf(b.out, "           shadowed type %q: registry owner moved from %q to %q\n",
				s.TypeName, owner, s.ShadowingPack)
			continue
		}
		_, _ = fmt.Fprintf(b.out, "           shadowed type %q: registry owner %q, effective definition from %q (pass --merge-types to merge)\n",
			s.TypeName, owner, s.ShadowingPack)
	}
}

// resultLabel renders the resource line shared by the created and updated
// actions. Agent results name the runtime-vs-definition distinction explicitly
// (#321): an agent with no trigger materializes only a definition and will not
// run on its own, which the old "created agent" line hid. Skipped results use a
// dedicated form in printResult because their definition exists already.
func (b *Blueprinter) resultLabel(r BlueprintsResult) string {
	if r.ResourceType == "agent" {
		if r.RuntimeTrigger != "" {
			return fmt.Sprintf("runtime agent %q (trigger: %s)", r.Name, r.RuntimeTrigger)
		}
		return fmt.Sprintf("definition %q (definition only; trigger manually or add triggerType)", r.Name)
	}
	detail := ""
	if r.ResourceType == "pack" {
		detail = packDetail(r.Name, b.packsByName)
	}
	return fmt.Sprintf("%s %q%s", r.ResourceType, r.Name, detail)
}

func (b *Blueprinter) printSummary(results []BlueprintsResult, dry bool) {
	var created, updated, skipped, errors int
	for _, r := range results {
		switch r.Action {
		case BlueprintsActionCreated:
			created++
		case BlueprintsActionUpdated:
			updated++
		case BlueprintsActionSkipped:
			skipped++
		case BlueprintsActionError:
			errors++
		}
	}

	prefix := "Blueprints"
	if dry {
		prefix = "Dry run"
	}
	fmt.Fprintf(b.out, "%s complete: %d created, %d updated, %d skipped, %d errors\n",
		prefix, created, updated, skipped, errors)
}

// PrintDiscoverySummary prints a human-readable summary of what was found in
// the loaded blueprint directory, before any apply operations.
func PrintDiscoverySummary(
	out io.Writer,
	project *ProjectFile,
	packs []PackFile,
	agents []AgentFile,
	skills []SkillFile,
	seedObjects []SeedObjectRecord,
	seedRels []SeedRelationshipRecord,
) {
	var parts []string
	if project != nil && strings.TrimSpace(project.ProjectInfo) != "" {
		parts = append(parts, "project info")
	}
	if len(packs) > 0 {
		totalObj, totalRel := 0, 0
		for _, p := range packs {
			totalObj += len(p.ObjectTypes)
			totalRel += len(p.RelationshipTypes)
		}
		s := fmt.Sprintf("%d schema pack(s)", len(packs))
		if totalObj > 0 || totalRel > 0 {
			detail := make([]string, 0, 2)
			if totalObj > 0 {
				detail = append(detail, fmt.Sprintf("%d object types", totalObj))
			}
			if totalRel > 0 {
				detail = append(detail, fmt.Sprintf("%d relationship types", totalRel))
			}
			s += " (" + strings.Join(detail, ", ") + ")"
		}
		parts = append(parts, s)
	}
	if len(agents) > 0 {
		parts = append(parts, fmt.Sprintf("%d agent(s)", len(agents)))
	}
	if len(skills) > 0 {
		parts = append(parts, fmt.Sprintf("%d skill(s)", len(skills)))
	}
	if len(seedObjects) > 0 {
		parts = append(parts, fmt.Sprintf("%d seed object(s)", len(seedObjects)))
	}
	if len(seedRels) > 0 {
		parts = append(parts, fmt.Sprintf("%d seed relationship(s)", len(seedRels)))
	}

	if len(parts) == 0 {
		return
	}
	fmt.Fprintf(out, "Discovered: %s\n", strings.Join(parts, ", "))
}

// PrintInspect prints a detailed listing of the contents of a loaded blueprint.
func PrintInspect(
	out io.Writer,
	project *ProjectFile,
	packs []PackFile,
	agents []AgentFile,
	skills []SkillFile,
	seedObjects []SeedObjectRecord,
	seedRels []SeedRelationshipRecord,
) {
	if project != nil && strings.TrimSpace(project.ProjectInfo) != "" {
		fmt.Fprintf(out, "Project Info:\n")
		// Print first line of project info as preview.
		info := strings.TrimSpace(project.ProjectInfo)
		lines := strings.SplitN(info, "\n", 2)
		fmt.Fprintf(out, "  %s\n", strings.TrimSpace(lines[0]))
		fmt.Fprintln(out)
	}

	for _, p := range packs {
		fmt.Fprintf(out, "Pack %q (v%s):\n", p.Name, p.Version)
		if p.Description != "" {
			desc := strings.TrimSpace(p.Description)
			// Show first 120 chars of description.
			if len(desc) > 120 {
				desc = desc[:120] + "..."
			}
			fmt.Fprintf(out, "  %s\n", desc)
		}

		if len(p.ObjectTypes) > 0 {
			fmt.Fprintf(out, "  Object types (%d):\n", len(p.ObjectTypes))
			for _, ot := range p.ObjectTypes {
				label := ot.Label
				if label == "" {
					label = ot.Name
				}
				nProps := len(ot.Properties)
				if nProps > 0 {
					fmt.Fprintf(out, "    - %s (%d properties)\n", label, nProps)
				} else {
					fmt.Fprintf(out, "    - %s\n", label)
				}
			}
		}

		if len(p.RelationshipTypes) > 0 {
			fmt.Fprintf(out, "  Relationship types (%d):\n", len(p.RelationshipTypes))
			for _, rt := range p.RelationshipTypes {
				label := rt.Label
				if label == "" {
					label = rt.Name
				}
				src := rt.SourceType
				if len(rt.SourceTypes) > 0 {
					src = strings.Join(rt.SourceTypes, "|")
				}
				dst := rt.TargetType
				if len(rt.TargetTypes) > 0 {
					dst = strings.Join(rt.TargetTypes, "|")
				}
				if src != "" && dst != "" {
					fmt.Fprintf(out, "    - %s (%s -> %s)\n", label, src, dst)
				} else {
					fmt.Fprintf(out, "    - %s\n", label)
				}
			}
		}
		fmt.Fprintln(out)
	}

	for _, ag := range agents {
		desc := ""
		if ag.Description != "" {
			desc = " — " + ag.Description
		}
		fmt.Fprintf(out, "Agent %q%s\n", ag.Name, desc)
	}
	if len(agents) > 0 {
		fmt.Fprintln(out)
	}

	for _, sk := range skills {
		desc := ""
		if sk.Description != "" {
			desc = " — " + sk.Description
		}
		files := ""
		if len(sk.Files) > 0 {
			files = fmt.Sprintf(" (%d supporting file(s))", len(sk.Files))
		}
		_, _ = fmt.Fprintf(out, "Skill %q%s%s\n", sk.Name, desc, files)
	}
	if len(skills) > 0 {
		fmt.Fprintln(out)
	}

	if len(seedObjects) > 0 || len(seedRels) > 0 {
		fmt.Fprintf(out, "Seed data:\n")
		if len(seedObjects) > 0 {
			// Count by type.
			typeCounts := make(map[string]int)
			for _, o := range seedObjects {
				typeCounts[o.Type]++
			}
			fmt.Fprintf(out, "  Objects (%d total):\n", len(seedObjects))
			for t, c := range typeCounts {
				fmt.Fprintf(out, "    - %s: %d\n", t, c)
			}
		}
		if len(seedRels) > 0 {
			typeCounts := make(map[string]int)
			for _, r := range seedRels {
				typeCounts[r.Type]++
			}
			fmt.Fprintf(out, "  Relationships (%d total):\n", len(seedRels))
			for t, c := range typeCounts {
				fmt.Fprintf(out, "    - %s: %d\n", t, c)
			}
		}
		fmt.Fprintln(out)
	}

	// Print totals.
	totalObj, totalRel := 0, 0
	for _, p := range packs {
		totalObj += len(p.ObjectTypes)
		totalRel += len(p.RelationshipTypes)
	}
	fmt.Fprintf(out, "Totals: %d pack(s), %d object types, %d relationship types, %d agent(s), %d skill(s), %d seed object(s), %d seed relationship(s)\n",
		len(packs), totalObj, totalRel, len(agents), len(skills), len(seedObjects), len(seedRels))
}

// ──────────────────────────────────────────────
// Fetch-existing helpers
// ──────────────────────────────────────────────

// fetchExistingPacks returns a name→item map of all packs visible to the current project.
func (b *Blueprinter) fetchExistingPacks(ctx context.Context) (map[string]sdkschemas.MemorySchemaListItem, error) {
	// GetAvailablePacks returns packs NOT yet installed; we need the installed ones too.
	// Merge both sets.
	available, err := b.packs.GetAvailablePacks(ctx)
	if err != nil {
		return nil, err
	}
	installed, err := b.packs.GetInstalledPacks(ctx)
	if err != nil {
		return nil, err
	}

	m := make(map[string]sdkschemas.MemorySchemaListItem, len(available)+len(installed))
	for _, p := range available {
		m[p.Name] = p
	}
	for _, p := range installed {
		m[p.Name] = sdkschemas.MemorySchemaListItem{
			ID:          p.SchemaID,
			Name:        p.Name,
			Version:     p.Version,
			Description: p.Description,
		}
	}
	return m, nil
}

// fetchExistingAgents returns a name→summary map of all agent definitions in the project.
func (b *Blueprinter) fetchExistingAgents(ctx context.Context) (map[string]sdkagents.AgentDefinitionSummary, error) {
	resp, err := b.agents.List(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]sdkagents.AgentDefinitionSummary, len(resp.Data))
	for _, ag := range resp.Data {
		m[ag.Name] = ag
	}
	return m, nil
}

// fetchExistingSkills returns a name→skill map of all global skills.
func (b *Blueprinter) fetchExistingSkills(ctx context.Context) (map[string]*sdkskills.Skill, error) {
	list, err := b.skills.List(ctx, "")
	if err != nil {
		return nil, err
	}
	m := make(map[string]*sdkskills.Skill, len(list))
	for _, sk := range list {
		m[sk.Name] = sk
	}
	return m, nil
}

// ──────────────────────────────────────────────
// Conversion helpers
// ──────────────────────────────────────────────

// maxExpandedRelationshipTypesPerPack bounds how many singular relationship
// definitions one pack may expand into via plural sourceTypes/targetTypes
// cross-products. The expansion allocates one entry per (source, target) pair,
// so an unbounded cross-product is a memory-exhaustion vector. This mirrors
// apps/server/domain/blueprints/apply.go and is enforced before allocation.
const maxExpandedRelationshipTypesPerPack = 10_000

// relTypeAPI is the JSON shape sent to the server for relationship type schemas.
// The server requires singular sourceType/targetType string fields.
type relTypeAPI struct {
	Name        string         `json:"name"`
	Label       string         `json:"label,omitempty"`
	Description string         `json:"description,omitempty"`
	SourceType  string         `json:"sourceType"`
	TargetType  string         `json:"targetType"`
	Properties  map[string]any `json:"properties,omitempty"`
	Required    []string       `json:"required,omitempty"`
}

// expandRelationshipTypes expands plural sourceTypes/targetTypes declarations
// into singular sourceType/targetType entries, mirroring the server's
// expandRelationshipTypes. A definition with plural endpoints yields the
// source×target cross-product; one with a missing side passes through
// unchanged so the server can report the missing field precisely. The total
// expansion is budget-checked before any allocation.
func expandRelationshipTypes(defs []RelationshipTypeDef) ([]relTypeAPI, error) {
	total := int64(0)
	for i, d := range defs {
		count := int64(expandedRelationshipTypeCount(d))
		total += count
		if total > maxExpandedRelationshipTypesPerPack {
			ident := d.Name
			if ident == "" {
				ident = fmt.Sprintf("#%d", i)
			}
			return nil, fmt.Errorf(
				"relationship types expand to %d definitions, exceeding the limit of %d per pack (definition %q expands to %d); reduce the sourceTypes/targetTypes cross-product",
				total, maxExpandedRelationshipTypesPerPack, ident, count)
		}
	}

	out := make([]relTypeAPI, 0, int(total))
	for _, d := range defs {
		srcs := d.GetSourceTypes()
		tgts := d.GetTargetTypes()
		if len(srcs) == 0 || len(tgts) == 0 {
			out = append(out, relTypeAPI{
				Name:        d.Name,
				Label:       d.Label,
				Description: d.Description,
				SourceType:  d.SourceType,
				TargetType:  d.TargetType,
				Properties:  d.Properties,
				Required:    d.Required,
			})
			continue
		}
		for _, src := range srcs {
			for _, tgt := range tgts {
				out = append(out, relTypeAPI{
					Name:        d.Name,
					Label:       d.Label,
					Description: d.Description,
					SourceType:  src,
					TargetType:  tgt,
					Properties:  d.Properties,
					Required:    d.Required,
				})
			}
		}
	}
	return out, nil
}

func expandedRelationshipTypeCount(d RelationshipTypeDef) int64 {
	srcs := d.GetSourceTypes()
	tgts := d.GetTargetTypes()
	if len(srcs) == 0 || len(tgts) == 0 {
		return 1
	}
	return int64(len(srcs)) * int64(len(tgts))
}

// marshalPackSchemas converts the typed ObjectTypes / RelationshipTypes slices
// to the raw JSON blobs expected by the API.
//
// uiCfgs is the type-keyed appearance map the registry stores per type. It must
// carry the pack-level uiConfigs blob AND every object type's inline `ui:`
// block, with the inline block winning (mirroring ObjectTypeDef.UI's contract),
// or a pack that only declares inline `ui:` installs with ui_config='{}' and
// its icons/colours never reach the registry (issue #291).
func marshalPackSchemas(p PackFile) (objSchemas, relSchemas, uiCfgs, exPrompts json.RawMessage, err error) {
	if len(p.ObjectTypes) > 0 {
		objSchemas, err = json.Marshal(p.ObjectTypes)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("marshal objectTypes: %w", err)
		}
	}
	if len(p.RelationshipTypes) > 0 {
		apiRels, expandErr := expandRelationshipTypes(p.RelationshipTypes)
		if expandErr != nil {
			return nil, nil, nil, nil, expandErr
		}
		relSchemas, err = json.Marshal(apiRels)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("marshal relationshipTypes: %w", err)
		}
	}
	uiCfgs, err = mergePackUIConfigs(p)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if raw := p.ExtractionPrompts.Raw(); len(raw) > 0 {
		exPrompts = raw
	}
	return objSchemas, relSchemas, uiCfgs, exPrompts, nil
}

// mergePackUIConfigs builds the type-keyed uiConfigs map sent to the API from
// the pack-level uiConfigs blob overlaid with each object type's inline `ui:`
// block (inline wins). Returns nil when the pack declares neither, so the
// request omits the field instead of sending an empty map.
//
// The pack-level blob is read through decodePackUIConfigs so a JSON `null`
// (which the validator already treats as absent) cannot nil the map out from
// under the inline overlay.
func mergePackUIConfigs(p PackFile) (json.RawMessage, error) {
	entries, err := decodePackUIConfigs(p)
	if err != nil {
		return nil, err
	}
	ui := make(map[string]any, len(entries)+len(p.ObjectTypes))
	for name, cfg := range entries {
		if name == "" {
			continue
		}
		ui[name] = cfg
	}
	for _, ot := range p.ObjectTypes {
		if ot.Name == "" || len(ot.UI) == 0 {
			continue
		}
		ui[ot.Name] = ot.UI
	}
	if len(ui) == 0 {
		return nil, nil
	}
	return json.Marshal(ui)
}

func agentFileToCreateRequest(ag AgentFile) *sdkagents.CreateAgentDefinitionRequest {
	req := &sdkagents.CreateAgentDefinitionRequest{
		Name:           ag.Name,
		Tools:          ag.Tools,
		Skills:         ag.Skills,
		Visibility:     ag.Visibility,
		IsDefault:      &ag.IsDefault,
		MaxSteps:       ag.MaxSteps,
		DefaultTimeout: ag.DefaultTimeout,
		Config:         ag.Config,
	}
	if len(ag.ToolPolicies) > 0 {
		req.ToolPolicies = make(map[string]sdkagents.ToolPolicy, len(ag.ToolPolicies))
		for k, v := range ag.ToolPolicies {
			req.ToolPolicies[k] = sdkagents.ToolPolicy{Confirm: v.Confirm, Message: v.Message}
		}
	}
	if ag.DispatchMode != "" {
		req.DispatchMode = ag.DispatchMode
	}
	if ag.Description != "" {
		req.Description = &ag.Description
	}
	if ag.SystemPrompt != "" {
		req.SystemPrompt = &ag.SystemPrompt
	}
	if ag.Model != nil {
		req.Model = &sdkagents.ModelConfig{
			Name:           ag.Model.Name,
			Temperature:    ag.Model.Temperature,
			MaxTokens:      ag.Model.MaxTokens,
			EnableThinking: ag.Model.EnableThinking,
		}
	}
	if ag.WorkConfig != nil {
		req.WorkConfig = mustMarshalRaw(ag.WorkConfig)
	}
	return req
}

func agentFileToUpdateRequest(ag AgentFile) *sdkagents.UpdateAgentDefinitionRequest {
	req := &sdkagents.UpdateAgentDefinitionRequest{
		Name:           &ag.Name,
		Tools:          ag.Tools,
		Skills:         ag.Skills,
		IsDefault:      &ag.IsDefault,
		MaxSteps:       ag.MaxSteps,
		DefaultTimeout: ag.DefaultTimeout,
		Config:         ag.Config,
	}
	if len(ag.ToolPolicies) > 0 {
		req.ToolPolicies = make(map[string]sdkagents.ToolPolicy, len(ag.ToolPolicies))
		for k, v := range ag.ToolPolicies {
			req.ToolPolicies[k] = sdkagents.ToolPolicy{Confirm: v.Confirm, Message: v.Message}
		}
	}
	if ag.DispatchMode != "" {
		req.DispatchMode = &ag.DispatchMode
	}
	if ag.Description != "" {
		req.Description = &ag.Description
	}
	if ag.SystemPrompt != "" {
		req.SystemPrompt = &ag.SystemPrompt
	}
	if ag.Visibility != "" {
		req.Visibility = &ag.Visibility
	}
	if ag.Model != nil {
		req.Model = &sdkagents.ModelConfig{
			Name:           ag.Model.Name,
			Temperature:    ag.Model.Temperature,
			MaxTokens:      ag.Model.MaxTokens,
			EnableThinking: ag.Model.EnableThinking,
		}
	}
	if ag.WorkConfig != nil {
		req.WorkConfig = mustMarshalRaw(ag.WorkConfig)
	}
	return req
}

// mustMarshalRaw marshals v to json.RawMessage. A map[string]any of scalars and
// nested maps can never fail to marshal; this helper keeps call sites clean.
func mustMarshalRaw(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		// Unreachable for the manifest-driven values we pass (maps of scalars).
		return nil
	}
	return raw
}

// cliReactionConfigToSDK converts the CLI's ReactionConfig into the runtime
// agent SDK's ReactionConfig (same JSON shape, different package). Every field
// is carried across: a partial conversion silently clears the legacy review
// fields an older runtime agent may still carry, and the server's
// no-object-rules reviewer fallback reads them (#1905).
func cliReactionConfigToSDK(rc *ReactionConfig) *sdkruntime.ReactionConfig {
	if rc == nil {
		return nil
	}
	return &sdkruntime.ReactionConfig{
		ObjectTypes:          rc.ObjectTypes,
		Events:               rc.Events,
		Match:                cliReactionMatchesToSDK(rc.Match),
		Reviewer:             rc.Reviewer,
		ReviewSubjectType:    rc.ReviewSubjectType,
		ReviewMatch:          cliReactionMatchesToSDK(rc.ReviewMatch),
		ConcurrencyStrategy:  rc.ConcurrencyStrategy,
		IgnoreAgentTriggered: rc.IgnoreAgentTriggered,
		IgnoreSelfTriggered:  rc.IgnoreSelfTriggered,
	}
}

// cliReactionMatchesToSDK converts the CLI's value predicates to the SDK's.
func cliReactionMatchesToSDK(in []ReactionPropertyMatch) []sdkruntime.ReactionPropertyMatch {
	if len(in) == 0 {
		return nil
	}
	out := make([]sdkruntime.ReactionPropertyMatch, len(in))
	for i, m := range in {
		out[i] = sdkruntime.ReactionPropertyMatch{Path: m.Path, Operator: m.Operator, Value: m.Value}
	}
	return out
}

// preserveDerivedReactionConfig carries the fields the server derives from a
// definition's object rules (the status match and the concurrency strategy)
// plus the legacy review fields, onto a manifest-authored block that omits
// them. The runtime update replaces the whole reaction_config object, so sending
// a bare block would clear both the derived match the definition save just wrote
// and any legacy reviewer registration the selection fallback still reads
// (#1905).
func preserveDerivedReactionConfig(next, current *sdkruntime.ReactionConfig) *sdkruntime.ReactionConfig {
	if next == nil || current == nil {
		return next
	}
	if len(next.Match) == 0 {
		next.Match = current.Match
	}
	if !next.Reviewer {
		next.Reviewer = current.Reviewer
	}
	if next.ReviewSubjectType == "" {
		next.ReviewSubjectType = current.ReviewSubjectType
	}
	if len(next.ReviewMatch) == 0 {
		next.ReviewMatch = current.ReviewMatch
	}
	if next.ConcurrencyStrategy == "" {
		next.ConcurrencyStrategy = current.ConcurrencyStrategy
	}
	if next.IgnoreAgentTriggered == nil {
		next.IgnoreAgentTriggered = current.IgnoreAgentTriggered
	}
	if next.IgnoreSelfTriggered == nil {
		next.IgnoreSelfTriggered = current.IgnoreSelfTriggered
	}
	return next
}

// ensureRuntimeAgent creates-or-updates the runtime kb.agents row bound to the
// just-materialized definition when the agent manifest configures trigger
// behaviour (TriggerType, ReactionConfig, or CronSchedule). This mirrors the
// server apply path: a runtime agent with StrategyType "agent-def:<id>" is what
// actually picks object-driven work up; the definition alone does not.
//
// "manual" is a valid TriggerType: it creates a runtime agent but the server's
// trigger service registers no automatic trigger for it, so the agent runs only
// when invoked on demand (`memory agents trigger`, POST /api/admin/agents/:id/trigger).
//
// The CLI has no blueprint row id, so ownership is stamped as
// {"source": "blueprints-cli"} rather than a sourceBlueprintId UUID.
func (b *Blueprinter) ensureRuntimeAgent(ctx context.Context, ag AgentFile, defID string) error {
	if !ag.hasRuntimeTrigger() {
		return nil
	}

	triggerType := ag.effectiveTriggerType()
	cron := ag.CronSchedule
	if cron == "" {
		cron = "0 0 * * *"
	}
	enabled := true

	// Look up an existing runtime agent by name (create-or-update idempotency).
	existing, err := b.findRuntimeAgentByName(ctx, ag.Name)
	if err != nil {
		return err
	}
	if existing != nil {
		// Ownership gate: only adopt the runtime agent if it is already ours —
		// stamped "blueprints-cli". A pre-existing user/foreign agent that
		// merely shares the name (or even the same definition) is never
		// repurposed (mirrors the server guard).
		if source, _ := existing.Config["source"].(string); source != "blueprints-cli" {
			return nil
		}

		// The definition's object rules are the authored source of the bound
		// runtime agent's reaction config; the server re-derived it when the
		// definition was saved. A manifest block that does not author the
		// derived review/match fields must not clear them (#1905).
		reactionConfig := cliReactionConfigToSDK(ag.ReactionConfig)
		if ag.manifestHasObjectRules() {
			reactionConfig = preserveDerivedReactionConfig(reactionConfig, existing.ReactionConfig)
		}

		_, err := b.runtimeAgents.Update(ctx, existing.ID, &sdkruntime.UpdateAgentRequest{
			TriggerType:       &triggerType,
			ReactionConfig:    reactionConfig,
			CronSchedule:      &cron,
			Enabled:           &enabled,
			AgentDefinitionID: &defID,
			// Config intentionally omitted: the server's PATCH replaces Config
			// wholesale, so sending it would wipe any existing keys.
		})
		return err
	}

	_, err = b.runtimeAgents.Create(ctx, &sdkruntime.CreateAgentRequest{
		ProjectID:         b.projectID,
		Name:              ag.Name,
		StrategyType:      "agent-def:" + defID,
		CronSchedule:      cron,
		Enabled:           &enabled,
		TriggerType:       triggerType,
		ReactionConfig:    cliReactionConfigToSDK(ag.ReactionConfig),
		AgentDefinitionID: &defID,
		Config:            map[string]any{"source": "blueprints-cli"},
	})
	return err
}

// findRuntimeAgentByName returns the runtime agent with the given name, or nil
// if none exists.
func (b *Blueprinter) findRuntimeAgentByName(ctx context.Context, name string) (*sdkruntime.Agent, error) {
	list, err := b.runtimeAgents.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list runtime agents: %w", err)
	}
	for i := range list.Data {
		if list.Data[i].Name == name {
			return &list.Data[i], nil
		}
	}
	return nil, nil
}

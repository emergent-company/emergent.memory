package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/client"
	"github.com/emergent-company/emergent.memory/apps/cli/internal/skillsfs"
	internalui "github.com/emergent-company/emergent.memory/apps/cli/internal/ui"
	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
	sdkskills "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// ─────────────────────────────────────────────
// Top-level command
// ─────────────────────────────────────────────

var skillsCmd = &cobra.Command{
	Use:     "skills",
	Short:   "Manage skills",
	Long:    "Commands for managing skills — reusable Markdown workflow instructions for agents",
	GroupID: "ai",
}

// ─────────────────────────────────────────────
// Flag variables
// ─────────────────────────────────────────────

var (
	skillProjectFlag     string
	skillOrgFlag         string
	skillGlobalFlag      bool
	skillJSONFlag        bool
	skillListLimit       int
	skillListPage        int
	skillNameFlag        string
	skillDescFlag        string
	skillContentFlag     string
	skillContentFileFlag string
	skillBundleDirFlag   string
	skillConfirmFlag     bool
	// import flags
	skillImportFromDirFlag      string
	skillImportDiscoverFlag     bool
	skillImportAllFlag          bool
	skillImportExperimentalFlag bool
	// import source flags (the positional slot also accepts a source string)
	skillImportSelectFlag string
	skillImportRefFlag    string
	skillImportTokenFlag  string
	skillImportNameFlag   string
	skillImportYesFlag    bool
	skillImportDryRunFlag bool
)

// slug regex must match server-side validation
var skillSlugRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ─────────────────────────────────────────────
// Helper: resolve skill scope
// ─────────────────────────────────────────────

// resolveSkillScope determines where a skill should be created/listed.
// Resolution priority:
//  1. --global → (projectID="", orgID="")   — global scope, requires superadmin
//  2. --org <id> → (projectID="", orgID=id) — org-scoped
//  3. --project <id> / config project → (projectID=id, orgID="") — project-scoped (default)
//
// If none of the above yield a scope, returns an error asking the user to specify.
func resolveSkillScope(cmd *cobra.Command) (projectID, orgID string, err error) {
	if skillGlobalFlag {
		return "", "", nil
	}
	if skillOrgFlag != "" {
		return "", skillOrgFlag, nil
	}
	if skillProjectFlag != "" {
		return skillProjectFlag, "", nil
	}
	// Try config/env for project context
	pid, pidErr := resolveProjectContext(cmd, "")
	if pidErr == nil && pid != "" {
		return pid, "", nil
	}
	return "", "", fmt.Errorf("scope required: use --project <id>, --org <id>, or --global")
}

// ─────────────────────────────────────────────
// skills list
// ─────────────────────────────────────────────

var skillListCmd = &cobra.Command{
	Use:   "list",
	Short: "List skills installed on the server",
	Long: `List skills stored on the server and available to agents.

Output is a table with columns: NAME, DESCRIPTION (truncated to 55 characters),
SCOPE (global/org/project), and ID. Use --project to include project-scoped
skills, or --global for global-only skills. Use --json to receive the full
skill list as JSON.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		projectID, orgID, err := resolveSkillScope(cmd)
		if err != nil {
			return err
		}

		var skills []*sdkskills.Skill
		if orgID != "" {
			skills, err = c.SDK.Skills.ListOrgSkills(context.Background(), orgID)
		} else {
			skills, err = c.SDK.Skills.List(context.Background(), projectID)
		}
		if err != nil {
			return fmt.Errorf("failed to list skills: %w", err)
		}

		out := cmd.OutOrStdout()

		total := len(skills)
		skills = paginate(skills, skillListLimit, skillListPage)

		if skillJSONFlag || output == "json" {
			return json.NewEncoder(out).Encode(skills)
		}

		if total == 0 {
			fmt.Fprintln(out, "No skills found.")
			return nil
		}
		if len(skills) == 0 {
			fmt.Fprintln(out, "No skills on this page.")
			return nil
		}

		if h := paginationHeader(total, skillListLimit, skillListPage); h != "" {
			fmt.Fprintln(out, h)
		}
		table := internalui.NewTable(internalui.TableConfig{Compact: true})
		table.SetHeaders([]string{"NAME", "DESCRIPTION", "SCOPE", "ID"})
		for _, s := range skills {
			scope := "global"
			if s.ProjectID != nil && *s.ProjectID != "" {
				scope = "project"
			} else if s.OrgID != nil && *s.OrgID != "" {
				scope = "org"
			}
			desc := s.Description
			if len(desc) > 55 {
				desc = desc[:54] + "…"
			}
			table.AddRow([]string{s.Name, desc, scope, s.ID})
		}
		fmt.Fprint(out, table.Render())
		return nil
	},
}

// resolveSkillArgOrPick resolves a skill ID from args[0], or, when args is
// empty and stdin is a terminal, lists skills in the current scope and shows
// an interactive picker. Returns the resolved skill ID.
func resolveSkillArgOrPick(cmd *cobra.Command, c *client.Client, args []string) (string, error) {
	if len(args) > 0 && args[0] != "" {
		return args[0], nil
	}

	if isNonInteractive() {
		return "", fmt.Errorf("skill ID is required — pass an ID or run interactively to pick from a list")
	}

	// Resolve scope so we know which skills to list.
	// --global passes projectID="" to List which returns global skills.
	projectID, orgID, _ := resolveSkillScope(cmd)

	var skills []*sdkskills.Skill
	var err error
	if orgID != "" {
		skills, err = c.SDK.Skills.ListOrgSkills(context.Background(), orgID)
	} else {
		// Covers both --global (projectID="") and project-scoped.
		skills, err = c.SDK.Skills.List(context.Background(), projectID)
	}
	if err != nil {
		return "", fmt.Errorf("failed to list skills: %w", err)
	}
	if len(skills) == 0 {
		return "", fmt.Errorf("no skills found in the current scope")
	}

	items := make([]PickerItem, len(skills))
	for i, s := range skills {
		desc := s.Description
		if len(desc) > 60 {
			desc = desc[:57] + "…"
		}
		items[i] = PickerItem{ID: s.ID, Name: s.Name + "  " + desc}
	}

	id, _, err := promptResourcePicker("Select a skill", items)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", fmt.Errorf("skill ID is required")
	}
	return id, nil
}

// ─────────────────────────────────────────────
// skills get <id>
// ─────────────────────────────────────────────

var skillGetCmd = &cobra.Command{
	Use:   "get [id]",
	Short: "Get a skill by ID",
	Long: `Get full details for a skill by its ID.

Prints ID, Name, Description, Scope (global / org / project), Created and
Updated timestamps, and the full skill Content. Use --json to receive the raw
JSON response instead.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		skillID, err := resolveSkillArgOrPick(cmd, c, args)
		if err != nil {
			return err
		}

		skill, err := c.SDK.Skills.Get(context.Background(), skillID)
		if err != nil {
			return fmt.Errorf("failed to get skill: %w", err)
		}

		out := cmd.OutOrStdout()

		if skillJSONFlag || output == "json" {
			return json.NewEncoder(out).Encode(skill)
		}

		scope := "global"
		if skill.ProjectID != nil && *skill.ProjectID != "" {
			scope = "project (" + *skill.ProjectID + ")"
		} else if skill.OrgID != nil && *skill.OrgID != "" {
			scope = "org (" + *skill.OrgID + ")"
		}

		_, _ = fmt.Fprintf(out, "ID:          %s\n", skill.ID)
		_, _ = fmt.Fprintf(out, "Name:        %s\n", skill.Name)
		_, _ = fmt.Fprintf(out, "Description: %s\n", skill.Description)
		_, _ = fmt.Fprintf(out, "Scope:       %s\n", scope)
		_, _ = fmt.Fprintf(out, "Created:     %s\n", fmtTime(skill.CreatedAt))
		_, _ = fmt.Fprintf(out, "Updated:     %s\n", fmtTime(skill.UpdatedAt))
		_, _ = fmt.Fprintf(out, "\n--- Content ---\n%s\n", skill.Content)
		return nil
	},
}

// ─────────────────────────────────────────────
// skills create
// ─────────────────────────────────────────────

var skillCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a skill",
	Long: `Create a new skill. Use --project to create a project-scoped skill, or omit for global.

Pass --file <dir> to author a bundle in one call: the directory's SKILL.md
supplies the body when --content/--content-file is omitted, and its supporting
files (scripts/, references/, assets/) are written with the skill atomically.
The directory must be a valid skill bundle (SKILL.md present, name matching the
directory, contained relative paths).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if skillNameFlag == "" {
			return fmt.Errorf("--name is required")
		}
		if !skillSlugRe.MatchString(skillNameFlag) || len(skillNameFlag) > 64 {
			return fmt.Errorf("--name must be a lowercase slug (e.g. 'my-skill'), max 64 chars")
		}
		if skillDescFlag == "" {
			return fmt.Errorf("--description is required")
		}

		content, err := resolveSkillContent()
		if err != nil {
			return err
		}
		// --file is a bundle directory: SKILL.md supplies the body when no
		// --content/--content-file was given, and every sibling file is sent
		// with the create so the bundle is stored atomically.
		var bundleFiles []sdkskills.PutSkillFile
		if skillBundleDirFlag != "" {
			body, files, berr := skillFilesFromBundleDir(skillBundleDirFlag)
			if berr != nil {
				return berr
			}
			if content == "" {
				content = body
			}
			bundleFiles = files
		}
		if content == "" {
			return fmt.Errorf("provide skill content via --content, --content-file, or a --file bundle directory")
		}

		projectID, orgID, err := resolveSkillScope(cmd)
		if err != nil {
			return err
		}

		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		req := &sdkskills.CreateSkillRequest{
			Name:        skillNameFlag,
			Description: skillDescFlag,
			Content:     content,
			Files:       bundleFiles,
		}

		var skill *sdkskills.Skill
		if orgID != "" {
			skill, err = c.SDK.Skills.CreateOrgSkill(context.Background(), orgID, req)
		} else {
			skill, err = c.SDK.Skills.Create(context.Background(), projectID, req)
		}
		if err != nil {
			return fmt.Errorf("failed to create skill: %w", err)
		}

		out := cmd.OutOrStdout()

		if skillJSONFlag || output == "json" {
			return json.NewEncoder(out).Encode(skill)
		}

		_, _ = fmt.Fprintf(out, "Skill created!\n")
		_, _ = fmt.Fprintf(out, "  ID:   %s\n", skill.ID)
		_, _ = fmt.Fprintf(out, "  Name: %s\n", skill.Name)
		return nil
	},
}

// ─────────────────────────────────────────────
// skills update <id>
// ─────────────────────────────────────────────

var skillUpdateCmd = &cobra.Command{
	Use:   "update [id]",
	Short: "Update a skill",
	Long: `Update the description or content of an existing skill.

Prints "Skill updated." followed by the skill's ID and Name on success. At
least one of --description, --content, --content-file, or --file must be
provided. --file <dir> replaces the whole bundle with the directory's
supporting files (SKILL.md is the validity anchor, not the new body); the body
update and the file replacement happen in one request.
Use --json to receive the full updated skill as JSON instead.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		req := &sdkskills.UpdateSkillRequest{}
		hasUpdate := false

		if skillDescFlag != "" {
			req.Description = &skillDescFlag
			hasUpdate = true
		}

		if skillContentFlag != "" || skillContentFileFlag != "" {
			content, err := resolveSkillContent()
			if err != nil {
				return err
			}
			if content != "" {
				req.Content = &content
				hasUpdate = true
			}
		}

		if skillBundleDirFlag != "" {
			// A bundle directory replaces the whole stored file set. The
			// directory's SKILL.md is only a validity anchor here: the body
			// stays controlled by --content/--content-file.
			_, files, berr := skillFilesFromBundleDir(skillBundleDirFlag)
			if berr != nil {
				return berr
			}
			req.Files = &files
			hasUpdate = true
		}

		if !hasUpdate {
			return fmt.Errorf("provide at least one of --description, --content, --content-file, or --file")
		}

		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		skillID, err := resolveSkillArgOrPick(cmd, c, args)
		if err != nil {
			return err
		}

		skill, err := c.SDK.Skills.Update(context.Background(), skillID, req)
		if err != nil {
			return fmt.Errorf("failed to update skill: %w", err)
		}

		out := cmd.OutOrStdout()

		if skillJSONFlag || output == "json" {
			return json.NewEncoder(out).Encode(skill)
		}

		_, _ = fmt.Fprintf(out, "Skill updated.\n")
		_, _ = fmt.Fprintf(out, "  ID:   %s\n", skill.ID)
		_, _ = fmt.Fprintf(out, "  Name: %s\n", skill.Name)
		return nil
	},
}

// ─────────────────────────────────────────────
// skills delete <id>
// ─────────────────────────────────────────────

var skillDeleteCmd = &cobra.Command{
	Use:   "delete [id]",
	Short: "Delete a skill by ID",
	Long: `Permanently delete a skill by its ID.

Prints "Skill <id> deleted." on success. You will be prompted for confirmation
unless the --confirm flag is provided.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		skillID, err := resolveSkillArgOrPick(cmd, c, args)
		if err != nil {
			return err
		}

		if !skillConfirmFlag {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Delete skill %s? [y/N]: ", skillID)
			scanner := bufio.NewScanner(os.Stdin)
			scanner.Scan()
			answer := strings.TrimSpace(scanner.Text())
			if strings.ToLower(answer) != "y" {
				fmt.Fprintln(cmd.OutOrStdout(), "Aborted.")
				return nil
			}
		}

		if err := c.SDK.Skills.Delete(context.Background(), skillID); err != nil {
			return fmt.Errorf("failed to delete skill: %w", err)
		}

		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Skill %s deleted.\n", skillID)
		return nil
	},
}

// ─────────────────────────────────────────────
// skills import
// ─────────────────────────────────────────────

// skillFrontmatter is the YAML frontmatter parsed from a single SKILL.md file.
// AllowedTools is the shared type so `allowed-tools:` accepts both the sequence
// form and the space-separated string form agentskills.io clients emit.
type skillFrontmatter struct {
	Name          string                 `yaml:"name"`
	Description   string                 `yaml:"description"`
	Version       string                 `yaml:"version"`
	License       string                 `yaml:"license"`
	Compatibility string                 `yaml:"compatibility"`
	AllowedTools  skillbundle.StringList `yaml:"allowed-tools,omitempty"`
	Metadata      map[string]any         `yaml:"metadata,omitempty"`
}

// EffectiveVersion returns the version from the top-level version field,
// falling back to a nested metadata.version value.
func (f *skillFrontmatter) EffectiveVersion() string {
	if f.Version != "" {
		return f.Version
	}
	if v, ok := f.Metadata["version"].(string); ok {
		return v
	}
	return ""
}

var skillImportCmd = &cobra.Command{
	Use:   "import [path|source]",
	Short: "Import skills from a SKILL.md file, a directory or a source",
	Long: `Import one or more skills and register them on the server so agents can use them.

Import a single SKILL.md file (body only — sibling files are not read, and the
command warns when the directory holds any):
  memory skills import path/to/SKILL.md

Import a whole skill directory (SKILL.md plus its scripts/, references/ and assets/):
  memory skills import path/to/deploy-checklist

Import all skills found in a directory (scans one level deep for SKILL.md files):
  memory skills import --from-dir .agents/skills/

Auto-discover skills from well-known locations (.agents/skills/, ~/.claude/skills/, etc.):
  memory skills import --discover

Import all discovered skills without prompting:
  memory skills import --discover --all

Import built-in Memory skills from the embedded catalog:
  memory skills import --builtin

Import built-in skills including experimental ones:
  memory skills import --builtin --experimental

Install a skill from where it lives (the server fetches it, this client does not):
  memory skills import github:anthropics/skills@v1.2.0#skills/pdf
  memory skills import https://github.com/anthropics/skills/tree/main/skills/pdf --yes
  memory skills import github:anthropics/skills --select pdf,docx
  memory skills import github:private/skills#skills/pdf --token "$GITHUB_TOKEN"
  memory skills import https://skills.example.com/pdf.tar.gz --org <org-id>

A source is one of: github:owner/repo[@ref][#path], a github.com tree URL, an
https archive URL (.zip or .tar.gz) on a host the server allows, or a well-known
index URL with #id. A local path is still read and uploaded by this client and
never fetched by the server.

A source import prints the plan — the resolved commit, the license, each
candidate's action, the files with their modes, the sandbox note and any
conflict — and asks before installing. --dry-run prints the plan and writes
nothing. With no scope flag it installs into the organisation of your project and
says which; a local path keeps today's project scope.

With --json, stdout is exactly one document and nothing else: the plan for
--dry-run, the install response, or {"error":{"code","message"}} for every
refusal once the plan has been requested — source_no_skill (nothing to install),
conflict (the install is all-or-nothing), confirmation_required (non-interactive
without --yes), or cancelled (the prompt was declined). The prompt and every
diagnostic go to stderr. A malformed invocation that never reaches the plan (an
invalid --ref, a missing scope) exits non-zero with its message on stderr and
writes nothing to stdout.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID, orgID, err := resolveSkillScope(cmd)
		if err != nil {
			return err
		}

		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		// --- built-in embedded catalog ---
		builtinFlag, _ := cmd.Flags().GetBool("builtin")
		if builtinFlag {
			if err := rejectSourceOnlyFlags(); err != nil {
				return err
			}
			return importFromEmbeddedCatalog(cmd, c, projectID, orgID)
		}

		// --- directory scan ---
		if skillImportFromDirFlag != "" {
			if err := rejectSourceOnlyFlags(); err != nil {
				return err
			}
			skills, err := discoverSkillsInDir(skillImportFromDirFlag)
			if err != nil {
				return fmt.Errorf("scanning directory: %w", err)
			}
			if len(skills) == 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No SKILL.md files found in %s\n", skillImportFromDirFlag)
				return nil
			}
			return importFoundSkills(cmd, c, projectID, orgID, skills, skillImportAllFlag || skillImportYesFlag)
		}

		// --- auto-discover from known locations ---
		if skillImportDiscoverFlag {
			if err := rejectSourceOnlyFlags(); err != nil {
				return err
			}
			var all []FoundSkill
			for _, dir := range knownSkillDirs() {
				found, err := discoverSkillsInDir(dir)
				if err != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: skipping %s: %v\n", dir, err)
					continue
				}
				all = append(all, found...)
			}
			if len(all) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No skills found in well-known locations.")
				fmt.Fprintln(cmd.OutOrStdout(), "Searched:", strings.Join(knownSkillDirs(), ", "))
				return nil
			}
			return importFoundSkills(cmd, c, projectID, orgID, all, skillImportAllFlag || skillImportYesFlag)
		}

		// --- positional: a local path keeps today's client-side import; anything
		// else spelled as a source goes to the server-fetching branch ---
		if len(args) == 0 {
			if err := rejectSourceOnlyFlags(); err != nil {
				return err
			}
			return fmt.Errorf("provide a SKILL.md path, a skill source, --from-dir, --discover, or --builtin")
		}
		return importSkillArg(cmd, c, projectID, orgID, args[0])
	},
}

// importSkillArg dispatches the positional argument. os.Stat is the
// discriminator: a path that exists is imported exactly as it always was — the
// client reads it and uploads it, and the server fetches nothing — while
// anything else spelled as one of the four source forms takes the plan/confirm
// branch. A path that does not exist is never silently sent as a source: the
// refusal names both interpretations and which one failed.
func importSkillArg(cmd *cobra.Command, c *client.Client, projectID, orgID, arg string) error {
	_, statErr := os.Stat(arg)
	if statErr == nil {
		if err := rejectSourceOnlyFlags(); err != nil {
			return err
		}
		return importSkillPath(cmd, c, projectID, orgID, arg)
	}
	if !os.IsNotExist(statErr) {
		// The path exists in name but cannot be read (a permission, a symlink
		// loop): report that, because it is neither a missing path nor a source.
		return fmt.Errorf("failed to read %s: %w", arg, statErr)
	}
	if isSkillSource(arg) {
		return importSkillSource(cmd, c, projectID, arg)
	}
	return fmt.Errorf(
		"%q is neither a local path (%v) nor a skill source; sources are %s",
		arg, statErr, skillSourceForms)
}

// rejectSourceOnlyFlags refuses the flags that only mean something for a source
// import rather than ignoring them on a local one. A silently ignored --select
// or --dry-run would report success for something the user did not ask for.
func rejectSourceOnlyFlags() error {
	var set []string
	if skillImportSelectFlag != "" {
		set = append(set, "--select")
	}
	if skillImportRefFlag != "" {
		set = append(set, "--ref")
	}
	if skillImportTokenFlag != "" {
		set = append(set, "--token")
	}
	if skillImportNameFlag != "" {
		set = append(set, "--name")
	}
	if skillImportDryRunFlag {
		set = append(set, "--dry-run")
	}
	if len(set) == 0 {
		return nil
	}
	return fmt.Errorf("%s only apply to a skill source import; a local import has no plan (sources are %s)",
		strings.Join(set, ", "), skillSourceForms)
}

// importSkillPath is the positional form of `skills import`. A directory is a
// whole-bundle import — the same walker `--from-dir` uses — so the skill keeps
// its scripts/, references/ and assets/. A file is stored as its own body only;
// when the directory holding it also holds entries that would be dropped, the
// import names them rather than losing them silently.
func importSkillPath(cmd *cobra.Command, c *client.Client, projectID, orgID, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", path, err)
	}
	if info.IsDir() {
		skills, err := discoverSkillsInDir(path)
		if err != nil {
			return fmt.Errorf("scanning directory: %w", err)
		}
		if len(skills) == 0 {
			return fmt.Errorf("no SKILL.md file found in %s", path)
		}
		// --yes means "no prompt" everywhere, so it also skips the per-skill
		// prompt a local bundle import would otherwise show.
		return importFoundSkills(cmd, c, projectID, orgID, skills, skillImportAllFlag || skillImportYesFlag)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read file %s: %w", path, err)
	}

	warnUnimportedSiblings(cmd, path)

	fm, content, err := parseSkillFile(data)
	if err != nil {
		return fmt.Errorf("failed to parse skill file: %w", err)
	}

	// The same frontmatter rules the server and `memory skills validate`
	// apply, from the shared bundle package — not a second copy of them.
	if err := skillbundle.ValidateFrontmatter(skillbundle.Frontmatter{
		Name:        fm.Name,
		Description: fm.Description,
	}); err != nil {
		return fmt.Errorf("invalid SKILL.md: %w", err)
	}
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("skill content (after frontmatter) is empty")
	}

	req := &sdkskills.CreateSkillRequest{
		Name:        fm.Name,
		Description: fm.Description,
		Content:     content,
		Metadata: buildSkillImportMetadata(fm.EffectiveVersion(), fm.License,
			fm.Compatibility, []string(fm.AllowedTools), fm.Metadata),
	}

	var skill *sdkskills.Skill
	if orgID != "" {
		skill, err = c.SDK.Skills.CreateOrgSkill(context.Background(), orgID, req)
	} else {
		skill, err = c.SDK.Skills.Create(context.Background(), projectID, req)
	}
	if err != nil {
		// A 409 conflict means a skill with this name already exists in the
		// target scope — treat the re-run as idempotent (no duplicate).
		if sdkerrors.IsConflict(err) {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Skill %q already exists on the server — nothing to import.\n", fm.Name)
			return nil
		}
		return fmt.Errorf("failed to import skill: %w", err)
	}

	out := cmd.OutOrStdout()

	if skillJSONFlag || output == "json" {
		return json.NewEncoder(out).Encode(skill)
	}

	_, _ = fmt.Fprintf(out, "Skill imported!\n")
	_, _ = fmt.Fprintf(out, "  ID:   %s\n", skill.ID)
	_, _ = fmt.Fprintf(out, "  Name: %s\n", skill.Name)
	return nil
}

// warnUnimportedSiblings tells the user what a single-file import leaves behind.
// A SKILL.md beside scripts/, references/ or assets/ is exactly the shape whose
// supporting files are dropped by a body-only import, so the entries are named
// and the whole-bundle command is offered — silence here is the loss the bundle
// support was added to prevent.
func warnUnimportedSiblings(cmd *cobra.Command, skillPath string) {
	dir := filepath.Dir(skillPath)
	base := filepath.Base(skillPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		// The read below reports the same problem with more context.
		return
	}
	siblings := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Name() == base {
			continue
		}
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		siblings = append(siblings, name)
	}
	if len(siblings) == 0 {
		return
	}
	sort.Strings(siblings)
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
		"Warning: %s has sibling entries that are NOT imported: %s\n",
		skillPath, strings.Join(siblings, ", "))
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "  A single-file import stores that file's body only.\n")
	if base == "SKILL.md" {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"  To import the whole skill directory, run: memory skills import --from-dir %s\n", dir)
	}
}

// importFoundSkills imports a list of FoundSkills to the server.
// If all is true, imports without prompting. Otherwise prompts for each.
func importFoundSkills(cmd *cobra.Command, c *client.Client, projectID, orgID string, skills []FoundSkill, all bool) error {
	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "Found %d skill(s):\n", len(skills))
	for _, s := range skills {
		ver := ""
		if s.Version != "" {
			ver = " (v" + s.Version + ")"
		}
		label := s.Name
		if s.Experimental {
			label = s.Name + " [experimental]"
		}
		_, _ = fmt.Fprintf(out, "  • %s%s — %s\n", label, ver, truncate(s.Description, 60))
	}
	fmt.Fprintln(out)

	// Pre-fetch existing skill names so re-runs match by name and never create
	// duplicates (idempotent import). A failed list is non-fatal — the 409
	// conflict path below still guards against duplicates.
	existing := map[string]bool{}
	if listErr := listExistingSkillNames(c, projectID, orgID, existing); listErr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not list existing skills (%v); relying on server-side conflict detection\n", listErr)
	}

	imported := 0
	skipped := 0
	errors := 0

	for _, s := range skills {
		if existing[s.Name] {
			_, _ = fmt.Fprintf(out, "Skipped '%s' (already exists)\n", s.Name)
			skipped++
			continue
		}
		if !all && isInteractiveTerminal() {
			promptName := s.Name
			if s.Experimental {
				promptName = s.Name + " [experimental]"
			}
			ok, err := promptYesNo(fmt.Sprintf("Import '%s'? [y/N]: ", promptName))
			if err != nil {
				return fmt.Errorf("reading input: %w", err)
			}
			if !ok {
				_, _ = fmt.Fprintf(out, "Skipped '%s'\n", s.Name)
				skipped++
				continue
			}
		}

		// The bundle walker decides what this skill is: its body and every
		// sibling file, with the shared rules and the shared caps. A skill from
		// a single SKILL.md has no Dir and therefore no files.
		body, files, warnings, err := skillBundleFor(s)
		if err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error importing '%s': %v\n", s.Name, err)
			errors++
			continue
		}
		for _, w := range bundleWarnings(s.Name, warnings) {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", w)
		}

		req := &sdkskills.CreateSkillRequest{
			Name:        s.Name,
			Description: s.Description,
			Content:     body,
			Metadata: buildSkillImportMetadata(s.Version, s.License,
				s.Compatibility, []string(s.AllowedTools), s.Metadata),
			Files: putSkillFiles(files),
		}

		if orgID != "" {
			_, err = c.SDK.Skills.CreateOrgSkill(context.Background(), orgID, req)
		} else {
			_, err = c.SDK.Skills.Create(context.Background(), projectID, req)
		}
		if err != nil {
			// Name already exists (matched by name) — idempotent re-run.
			if sdkerrors.IsConflict(err) {
				_, _ = fmt.Fprintf(out, "Skipped '%s' (already exists)\n", s.Name)
				skipped++
				continue
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error importing '%s': %v\n", s.Name, err)
			errors++
			continue
		}

		if len(files) > 0 {
			_, _ = fmt.Fprintf(out, "Imported '%s' (%d file(s))\n", s.Name, len(files))
		} else {
			_, _ = fmt.Fprintf(out, "Imported '%s'\n", s.Name)
		}
		imported++
	}

	_, _ = fmt.Fprintf(out, "\nDone: %d imported, %d skipped", imported, skipped)
	if errors > 0 {
		_, _ = fmt.Fprintf(out, ", %d error(s)", errors)
	}
	fmt.Fprintln(out)

	if errors > 0 {
		return fmt.Errorf("%d skill(s) failed to import", errors)
	}
	return nil
}

// importFromEmbeddedCatalog imports skills from the built-in embedded catalog.
func importFromEmbeddedCatalog(cmd *cobra.Command, c *client.Client, projectID, orgID string) error {
	out := cmd.OutOrStdout()
	catalog := skillsfs.Catalog()

	experimentalFlag, _ := cmd.Flags().GetBool("experimental")

	entries, err := fs.ReadDir(catalog, ".")
	if err != nil {
		return fmt.Errorf("reading embedded catalog: %w", err)
	}

	var skills []FoundSkill
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		skillMDPath := e.Name() + "/SKILL.md"
		data, err := fs.ReadFile(catalog, skillMDPath)
		if err != nil {
			continue
		}
		fm, err := parseSkillFrontmatterFromBytes(data, e.Name())
		if err != nil {
			continue
		}
		// Skip experimental skills unless --experimental flag is set.
		if fm.Experimental && !experimentalFlag {
			continue
		}
		content := skillContentFromBytes(data)
		skills = append(skills, FoundSkill{
			Path:          skillMDPath,
			Name:          fm.Name,
			Description:   fm.Description,
			Version:       fm.EffectiveVersion(),
			License:       fm.License,
			Compatibility: fm.Compatibility,
			AllowedTools:  fm.AllowedTools,
			Content:       content,
			Experimental:  fm.Experimental,
			Metadata:      fm.metadataMap(),
			Dir:           e.Name(),
			FS:            catalog,
		})
	}

	if len(skills) == 0 {
		if experimentalFlag {
			fmt.Fprintln(out, "No skills found in the embedded catalog.")
		} else {
			fmt.Fprintln(out, "No skills found in the embedded catalog. Use --experimental to include experimental skills.")
		}
		return nil
	}

	return importFoundSkills(cmd, c, projectID, orgID, skills, skillImportAllFlag || skillImportYesFlag)
}

// ─────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────

// resolveSkillContent returns the skill content from --content or --content-file flags.
func resolveSkillContent() (string, error) {
	if skillContentFileFlag != "" {
		data, err := os.ReadFile(skillContentFileFlag)
		if err != nil {
			return "", fmt.Errorf("failed to read content file %s: %w", skillContentFileFlag, err)
		}
		return string(data), nil
	}
	return skillContentFlag, nil
}

// buildSkillImportMetadata merges a skill's frontmatter metadata with CLI import
// provenance. The provenance fields are: source="cli" (always set), plus
// license/version from the SKILL.md frontmatter when present. Existing
// frontmatter metadata keys are preserved; explicit top-level license/version
// override any nested metadata values.
func buildSkillImportMetadata(version, license, compatibility string, allowedTools []string, frontmatterMeta map[string]any) map[string]any {
	meta := make(map[string]any, len(frontmatterMeta)+6)
	for k, v := range frontmatterMeta {
		meta[k] = v
	}
	meta["source"] = "cli"
	if license != "" {
		meta["license"] = license
	}
	if version != "" {
		meta["version"] = version
	}
	// The agentskills.io optional fields are stored so an export can rebuild the
	// frontmatter exactly; without them a compatibility note or tool allowlist
	// would be lost on the first export.
	if compatibility != "" {
		meta["compatibility"] = compatibility
	}
	if len(allowedTools) > 0 {
		meta["allowed_tools"] = allowedTools
	}
	return meta
}

// listExistingSkillNames fills names with the names of skills already present in
// the target scope (project-scoped, org-scoped, or global). For a project scope
// this is the merged visible set (project + org + global), matching what the
// server would consider a name collision.
func listExistingSkillNames(c *client.Client, projectID, orgID string, names map[string]bool) error {
	ctx := context.Background()
	var skills []*sdkskills.Skill
	var err error
	if orgID != "" {
		skills, err = c.SDK.Skills.ListOrgSkills(ctx, orgID)
	} else {
		skills, err = c.SDK.Skills.List(ctx, projectID)
	}
	if err != nil {
		return err
	}
	for _, s := range skills {
		names[s.Name] = true
	}
	return nil
}

// parseSkillFile splits a SKILL.md file into YAML frontmatter and body content.
// The file must start with "---\n", contain YAML, and close with "---\n" or "---".
func parseSkillFile(data []byte) (*skillFrontmatter, string, error) {
	const delim = "---"

	// Trim leading whitespace/BOM
	trimmed := bytes.TrimSpace(data)

	// Must start with ---
	if !bytes.HasPrefix(trimmed, []byte(delim)) {
		return nil, "", fmt.Errorf("file does not begin with YAML frontmatter (expected '---')")
	}

	// Find end of first line (the opening ---)
	rest := trimmed[len(delim):]
	if len(rest) > 0 && rest[0] == '\r' {
		rest = rest[1:]
	}
	if len(rest) > 0 && rest[0] == '\n' {
		rest = rest[1:]
	}

	// Find closing ---
	closeIdx := bytes.Index(rest, []byte("\n"+delim))
	if closeIdx < 0 {
		return nil, "", fmt.Errorf("frontmatter closing '---' not found")
	}

	yamlPart := rest[:closeIdx]
	after := rest[closeIdx+1+len(delim):]

	// Strip optional \r\n after closing ---
	after = bytes.TrimPrefix(after, []byte("\r"))
	after = bytes.TrimPrefix(after, []byte("\n"))

	var fm skillFrontmatter
	if err := yaml.Unmarshal(yamlPart, &fm); err != nil {
		return nil, "", fmt.Errorf("failed to parse YAML frontmatter: %w", err)
	}

	return &fm, string(after), nil
}

// truncate shortens s to max chars, appending "…" if truncated.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}

// ─────────────────────────────────────────────
// skills insights
// ─────────────────────────────────────────────

var (
	skillInsightsDaysFlag  int
	skillInsightsSinceFlag string
	skillInsightsUntilFlag string
	skillInsightsSkillFlag string
)

var skillInsightsCmd = &cobra.Command{
	Use:   "insights",
	Short: "Show which skills agents actually load",
	Long: `Show how often each skill was actually served in a window — by skill, by agent,
and by counting site — plus the skills visible to the project that have never
been loaded.

Counts come from load events recorded at the moment a skill body is served (the
native skill tool in an agent run, and MCP get_skill for external clients), not
from scanning agent traces, so a skill offered but never loaded shows 0.

Insights are project-scoped: pass --project, or have a project configured.
The default window is the last 30 days (--days), and it may not exceed 366.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		projectID, orgID, err := resolveSkillScope(cmd)
		if err != nil {
			return err
		}
		if projectID == "" {
			return fmt.Errorf("skills insights are project-scoped: pass --project <id> (org and global scopes have no run attribution)")
		}
		if orgID != "" {
			return fmt.Errorf("skills insights are project-scoped: --org has no run attribution")
		}

		var since, until time.Time
		if skillInsightsSinceFlag != "" {
			t, parseErr := time.Parse(time.RFC3339, skillInsightsSinceFlag)
			if parseErr != nil {
				return fmt.Errorf("--since must be an RFC3339 timestamp: %w", parseErr)
			}
			since = t
		}
		if skillInsightsUntilFlag != "" {
			t, parseErr := time.Parse(time.RFC3339, skillInsightsUntilFlag)
			if parseErr != nil {
				return fmt.Errorf("--until must be an RFC3339 timestamp: %w", parseErr)
			}
			until = t
		}
		// --days is the shorthand; an explicit --since wins.
		if until.IsZero() {
			until = time.Now().UTC()
		}
		if since.IsZero() {
			if skillInsightsDaysFlag <= 0 {
				return fmt.Errorf("--days must be a positive number of days")
			}
			// Calendar days including today, matching the server's default.
			since = until.AddDate(0, 0, -(skillInsightsDaysFlag - 1))
		}

		c, err := getClient(cmd)
		if err != nil {
			return err
		}
		var report *sdkskills.SkillInsights
		if skillInsightsSkillFlag != "" {
			report, err = c.SDK.Skills.InsightsForSkill(context.Background(), projectID, skillInsightsSkillFlag, since, until)
		} else {
			report, err = c.SDK.Skills.Insights(context.Background(), projectID, since, until)
		}
		if err != nil {
			return fmt.Errorf("failed to load skill insights: %w", err)
		}

		out := cmd.OutOrStdout()
		if skillJSONFlag || output == "json" {
			return json.NewEncoder(out).Encode(report)
		}

		_, _ = fmt.Fprintf(out, "Skill loads — %s to %s\n", report.Since.Format("2006-01-02"), report.Until.Format("2006-01-02"))
		_, _ = fmt.Fprintf(out, "  %d loads · %d skills loaded · %d agents\n\n",
			report.Totals.Loads, report.Totals.SkillsLoaded, report.Totals.Agents)

		if len(report.BySkill) > 0 {
			_, _ = fmt.Fprintln(out, "BY SKILL")
			table := internalui.NewTable(internalui.TableConfig{Compact: true})
			table.SetHeaders([]string{"NAME", "LOADS", "AGENTS", "LAST LOADED"})
			for _, row := range report.BySkill {
				last := "—"
				if row.LastLoadedAt != nil {
					// Days are UTC in the rollup; render the same axis the
					// series and the window labels use.
					last = row.LastLoadedAt.UTC().Format("2006-01-02")
				}
				table.AddRow([]string{row.Name, strconv.FormatInt(row.Loads, 10), strconv.Itoa(row.Agents), last})
			}
			_, _ = fmt.Fprint(out, table.Render())
			_, _ = fmt.Fprintln(out)
		}

		if len(report.ByAgent) > 0 {
			_, _ = fmt.Fprintln(out, "BY AGENT")
			table := internalui.NewTable(internalui.TableConfig{Compact: true})
			table.SetHeaders([]string{"AGENT", "LOADS", "SKILLS"})
			for _, row := range report.ByAgent {
				name := row.AgentName
				if row.AgentDefinitionID == "" {
					// Loads no agent run produced: external MCP clients (and any
					// system caller). They are counted, but not under an agent.
					name = "(no agent definition)"
				} else if name == "" {
					name = row.AgentDefinitionID
				}
				table.AddRow([]string{name, strconv.FormatInt(row.Loads, 10), strconv.Itoa(row.Skills)})
			}
			_, _ = fmt.Fprint(out, table.Render())
			_, _ = fmt.Fprintln(out)
		}

		if len(report.NeverLoaded) > 0 {
			_, _ = fmt.Fprintf(out, "NEVER LOADED (%d)\n", len(report.NeverLoaded))
			for _, row := range report.NeverLoaded {
				_, _ = fmt.Fprintf(out, "  %s\n", row.Name)
			}
		}
		return nil
	},
}

// ─────────────────────────────────────────────
// init — wire up the command tree
// ─────────────────────────────────────────────

func init() {
	// Persistent flags on the parent command
	skillsCmd.PersistentFlags().StringVar(&skillProjectFlag, "project", "", "Project ID (creates/lists project-scoped skill)")
	skillsCmd.PersistentFlags().StringVar(&skillOrgFlag, "org", "", "Organization ID (creates/lists org-scoped skill)")
	skillsCmd.PersistentFlags().BoolVar(&skillGlobalFlag, "global", false, "Use global scope (built-in skills only, superadmin)")
	skillsCmd.PersistentFlags().BoolVar(&skillJSONFlag, "json", false, "Output as JSON")

	// Per-subcommand flags
	skillCreateCmd.Flags().StringVar(&skillNameFlag, "name", "", "Skill name (slug, e.g. 'my-skill') (required)")
	skillCreateCmd.Flags().StringVar(&skillDescFlag, "description", "", "Skill description (required)")
	skillCreateCmd.Flags().StringVar(&skillContentFlag, "content", "", "Skill content (Markdown)")
	skillCreateCmd.Flags().StringVar(&skillContentFileFlag, "content-file", "", "Path to a file containing the skill content")
	skillCreateCmd.Flags().StringVar(&skillBundleDirFlag, "file", "", "Bundle directory whose supporting files are created with the skill (SKILL.md supplies the body when --content is omitted)")

	skillUpdateCmd.Flags().StringVar(&skillDescFlag, "description", "", "New description")
	skillUpdateCmd.Flags().StringVar(&skillContentFlag, "content", "", "New content (Markdown)")
	skillUpdateCmd.Flags().StringVar(&skillContentFileFlag, "content-file", "", "Path to file with new content")
	skillUpdateCmd.Flags().StringVar(&skillBundleDirFlag, "file", "", "Bundle directory that replaces the stored file set")

	skillDeleteCmd.Flags().BoolVar(&skillConfirmFlag, "confirm", false, "Skip confirmation prompt")

	// import flags
	skillImportCmd.Flags().StringVar(&skillImportFromDirFlag, "from-dir", "", "Scan a directory for SKILL.md files and import all found skills")
	skillImportCmd.Flags().BoolVar(&skillImportDiscoverFlag, "discover", false, "Auto-discover skills from well-known locations (.agents/skills/, ~/.claude/skills/, etc.)")
	skillImportCmd.Flags().BoolVar(&skillImportAllFlag, "all", false, "Import all found skills without prompting")
	skillImportCmd.Flags().Bool("builtin", false, "Import from the built-in embedded Memory skill catalog")
	skillImportCmd.Flags().BoolVar(&skillImportExperimentalFlag, "experimental", false, "Include experimental skills when importing from the built-in catalog (--builtin)")

	// import source flags
	skillImportCmd.Flags().StringVar(&skillImportSelectFlag, "select", "", "Install only these candidates from a source (comma-separated names or paths)")
	skillImportCmd.Flags().StringVar(&skillImportRefFlag, "ref", "", "Ref (branch, tag or commit) for a GitHub shorthand source")
	skillImportCmd.Flags().StringVar(&skillImportTokenFlag, "token", "", "GitHub token for a private source; sent only to GitHub, never stored or echoed")
	skillImportCmd.Flags().StringVar(&skillImportNameFlag, "name", "", "Rename the installed skill (only when exactly one candidate is selected)")
	skillImportCmd.Flags().BoolVar(&skillImportYesFlag, "yes", false, "Install without the confirmation prompt (also implies --all for a local import)")
	skillImportCmd.Flags().BoolVar(&skillImportDryRunFlag, "dry-run", false, "Print the plan for a source import and stop without installing")

	// export / validate flags
	skillExportCmd.Flags().StringVar(&skillExportDirFlag, "dir", ".", "Parent directory to write <dir>/<name>/ into")
	skillExportCmd.Flags().BoolVar(&skillExportForceFlag, "force", false, "Replace an existing non-empty <dir>/<name> (a full replacement: stale files are removed)")

	// Assemble
	skillListCmd.Flags().IntVar(&skillListLimit, "limit", 0, "Maximum number of skills to show (0 = all)")
	skillListCmd.Flags().IntVar(&skillListPage, "page", 1, "Page number (1-based, used with --limit)")

	skillInsightsCmd.Flags().IntVar(&skillInsightsDaysFlag, "days", 30, "Window size in days (ignored when --since is given)")
	skillInsightsCmd.Flags().StringVar(&skillInsightsSinceFlag, "since", "", "Start of the window (RFC3339)")
	skillInsightsCmd.Flags().StringVar(&skillInsightsUntilFlag, "until", "", "End of the window (RFC3339, default now)")
	skillInsightsCmd.Flags().StringVar(&skillInsightsSkillFlag, "skill", "", "Scope the report to one skill (id)")

	skillsCmd.AddCommand(skillListCmd)
	skillsCmd.AddCommand(skillGetCmd)
	skillsCmd.AddCommand(skillCreateCmd)
	skillsCmd.AddCommand(skillUpdateCmd)
	skillsCmd.AddCommand(skillDeleteCmd)
	skillsCmd.AddCommand(skillImportCmd)
	skillsCmd.AddCommand(skillExportCmd)
	skillsCmd.AddCommand(skillValidateCmd)
	skillsCmd.AddCommand(skillInsightsCmd)

	rootCmd.AddCommand(skillsCmd)
}

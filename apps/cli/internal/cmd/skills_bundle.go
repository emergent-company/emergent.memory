package cmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/client"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/skills"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/spf13/cobra"
)

// ─────────────────────────────────────────────
// Bundle plumbing shared by import, export and validate
// ─────────────────────────────────────────────

// skillFileScope is where a skill lives, in the shape the SDK's bundle file
// routes need. The scope is read from the skill the server returned, never from
// the flags: a project listing includes org and global skills, and their files
// live on their own routes.
type skillFileScope struct {
	projectID string
	orgID     string
}

// skillScopeOf resolves the file-route scope of a skill returned by the API.
func skillScopeOf(s *skills.Skill) skillFileScope {
	var sc skillFileScope
	if s.ProjectID != nil {
		sc.projectID = *s.ProjectID
	}
	if s.OrgID != nil {
		sc.orgID = *s.OrgID
	}
	return sc
}

// listSkillFiles returns a skill's stored file metadata.
func listSkillFiles(ctx context.Context, c *client.Client, s *skills.Skill) ([]skills.SkillFileMeta, error) {
	sc := skillScopeOf(s)
	switch {
	case sc.projectID != "":
		return c.SDK.Skills.ListProjectSkillFiles(ctx, sc.projectID, s.ID)
	case sc.orgID != "":
		return c.SDK.Skills.ListOrgSkillFiles(ctx, sc.orgID, s.ID)
	default:
		return c.SDK.Skills.ListFiles(ctx, s.ID)
	}
}

// downloadSkillFile returns one stored file's bytes.
func downloadSkillFile(ctx context.Context, c *client.Client, s *skills.Skill, path string) ([]byte, error) {
	sc := skillScopeOf(s)
	switch {
	case sc.projectID != "":
		return c.SDK.Skills.DownloadProjectSkillFile(ctx, sc.projectID, s.ID, path)
	case sc.orgID != "":
		return c.SDK.Skills.DownloadOrgSkillFile(ctx, sc.orgID, s.ID, path)
	default:
		return c.SDK.Skills.DownloadFile(ctx, s.ID, path)
	}
}

// replaceSkillFiles uploads a complete file set for a skill.
func replaceSkillFiles(ctx context.Context, c *client.Client, s *skills.Skill, files []skills.PutSkillFile) (*skills.Skill, error) {
	req := &skills.PutSkillFilesRequest{Files: files}
	sc := skillScopeOf(s)
	switch {
	case sc.projectID != "":
		return c.SDK.Skills.PutProjectSkillFiles(ctx, sc.projectID, s.ID, req)
	case sc.orgID != "":
		return c.SDK.Skills.PutOrgSkillFiles(ctx, sc.orgID, s.ID, req)
	default:
		return c.SDK.Skills.PutFiles(ctx, s.ID, req)
	}
}

// downloadWholeBundle fetches every stored file of a skill, verifying each
// against the SHA-256 the server recorded, before anything is written to disk.
// A download that no longer matches its recorded hash is an error: an export
// that silently wrote other bytes would be the one thing this command must not
// do.
func downloadWholeBundle(ctx context.Context, c *client.Client, s *skills.Skill) ([]bundleFile, error) {
	metas, err := listSkillFiles(ctx, c, s)
	if err != nil {
		return nil, fmt.Errorf("listing files: %w", err)
	}
	out := make([]bundleFile, 0, len(metas))
	for _, m := range metas {
		if err := skillbundle.ValidateFilePath(m.Path); err != nil {
			return nil, fmt.Errorf("server returned an unusable path: %w", err)
		}
		content, err := downloadSkillFile(ctx, c, s, m.Path)
		if err != nil {
			return nil, fmt.Errorf("downloading %s: %w", m.Path, err)
		}
		if m.SHA256 != "" && skillbundle.FileSHA256(content) != m.SHA256 {
			return nil, fmt.Errorf("downloaded %s does not match its recorded checksum", m.Path)
		}
		if len(content) != m.Size {
			return nil, fmt.Errorf("downloaded %s is %d bytes; the server reported %d", m.Path, len(content), m.Size)
		}
		out = append(out, bundleFile{Path: m.Path, Mode: m.Mode, Content: content})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// bundleFile is one file as it is written to disk.
type bundleFile struct {
	Path    string
	Mode    int
	Content []byte
}

// exportFrontmatterOf maps a stored skill's metadata onto the frontmatter an
// export writes. The optional agentskills.io fields are read from the metadata
// keys the server stores them under: `license`, `compatibility`, `version`,
// `allowed_tools` and the opaque `frontmatter_metadata` extension map.
func exportFrontmatterOf(s *skills.Skill) skillbundle.Frontmatter {
	fm := skillbundle.Frontmatter{
		Name:        s.Name,
		Description: s.Description,
	}
	if s.Metadata == nil {
		return fm
	}
	fm.License = metadataString(s.Metadata, "license")
	fm.Compatibility = metadataString(s.Metadata, "compatibility")
	fm.Version = metadataString(s.Metadata, "version")
	fm.AllowedTools = metadataStringList(s.Metadata, "allowed_tools")
	fm.Metadata = metadataObject(s.Metadata, "frontmatter_metadata")
	return fm
}

// metadataObject returns the nested map stored under key. The server keeps the
// agentskills.io `metadata:` extension map under its own metadata key, as jsonb,
// so an export that did not read it back would drop the map the import stored.
// The value is passed through unchanged: it is opaque third-party content, and
// the import anchor compares it through canonical JSON, which is exactly the
// form jsonb-decoded values already have.
func metadataObject(meta map[string]any, key string) map[string]any {
	if v, ok := meta[key].(map[string]any); ok {
		return v
	}
	return nil
}

func metadataString(meta map[string]any, key string) string {
	if v, ok := meta[key].(string); ok {
		return v
	}
	return ""
}

func metadataStringList(meta map[string]any, key string) []string {
	raw, ok := meta[key]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// ─────────────────────────────────────────────
// skills export
// ─────────────────────────────────────────────

var (
	skillExportDirFlag   string
	skillExportForceFlag bool
)

var skillExportCmd = &cobra.Command{
	Use:   "export <name>",
	Short: "Export a skill to a directory as SKILL.md plus its files",
	Long: `Write a skill to disk as an agentskills.io skill directory: SKILL.md carrying
the skill's name, description and stored optional fields, plus every stored file
at its relative path with its stored mode (0644 or 0755).

The directory is <dir>/<name>, so the frontmatter name and the directory name
match — which is what a later ` + "`memory skills import --from-dir`" + ` requires.

  memory skills export deploy-checklist --dir ./skills
  memory skills export deploy-checklist --project <project-id> --dir .
  memory skills export deploy-checklist --dir ./skills --force

The skill is looked up by name in the scope flags select (--project, --org or
--global), and its files are read from whichever scope it actually lives in: a
project listing also returns org and global skills.

An existing <dir>/<name> is only replaced with --force, and a forced export is a
full replacement — files removed since the last export do not linger.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		projectID, orgID, err := resolveSkillScope(cmd)
		if err != nil {
			return err
		}
		c, err := getClient(cmd)
		if err != nil {
			return err
		}

		ctx := context.Background()
		skill, err := findSkillByName(ctx, c, projectID, orgID, name)
		if err != nil {
			return err
		}

		dir := skillExportDirFlag
		if dir == "" {
			dir = "."
		}
		target, count, err := writeSkillDir(ctx, c, skill, dir, skillExportForceFlag)
		if err != nil {
			return err
		}

		out := cmd.OutOrStdout()
		if skillJSONFlag || output == "json" {
			return json.NewEncoder(out).Encode(map[string]any{
				"name":      skill.Name,
				"id":        skill.ID,
				"directory": target,
				"files":     count,
			})
		}
		_, _ = fmt.Fprintf(out, "Exported %s to %s (%d file(s))\n", skill.Name, target, count)
		return nil
	},
}

// writeSkillDir downloads a skill's whole bundle first, then writes
// <parent>/<name>/SKILL.md plus each file at its path with its stored mode. The
// download completes before the first write, so a network failure cannot leave
// a half-populated directory behind.
//
// An existing non-empty target is only replaced when force is set, and the
// replacement is total: the export is the whole bundle, so a file that is no
// longer stored must not survive in the directory.
func writeSkillDir(ctx context.Context, c *client.Client, skill *skills.Skill, parent string, force bool) (string, int, error) {
	files, err := downloadWholeBundle(ctx, c, skill)
	if err != nil {
		return "", 0, err
	}

	target := filepath.Join(parent, skill.Name)
	if info, statErr := os.Stat(target); statErr == nil {
		if !info.IsDir() {
			return "", 0, fmt.Errorf("%s exists and is not a directory", target)
		}
		entries, readErr := os.ReadDir(target)
		if readErr != nil {
			return "", 0, fmt.Errorf("reading %s: %w", target, readErr)
		}
		if len(entries) > 0 {
			if !force {
				return "", 0, fmt.Errorf("%s is not empty; pass --force to replace it", target)
			}
			if err := os.RemoveAll(target); err != nil {
				return "", 0, fmt.Errorf("removing %s: %w", target, err)
			}
		}
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return "", 0, fmt.Errorf("creating %s: %w", target, err)
	}

	md, err := skillbundle.RenderSkillMarkdown(exportFrontmatterOf(skill), skill.Content)
	if err != nil {
		return "", 0, err
	}
	if err := os.WriteFile(filepath.Join(target, skillbundle.SkillDirFile), md, 0o644); err != nil {
		return "", 0, fmt.Errorf("writing SKILL.md: %w", err)
	}

	for _, f := range files {
		dst := filepath.Join(target, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", 0, fmt.Errorf("creating %s: %w", filepath.Dir(dst), err)
		}
		mode := os.FileMode(0o644)
		if f.Mode == skillbundle.FileModeExec {
			mode = 0o755
		}
		if err := os.WriteFile(dst, f.Content, mode); err != nil {
			return "", 0, fmt.Errorf("writing %s: %w", f.Path, err)
		}
		// WriteFile applies the umask; chmod makes the stored mode exact, which
		// is what a re-import records.
		if err := os.Chmod(dst, mode); err != nil {
			return "", 0, fmt.Errorf("setting mode on %s: %w", f.Path, err)
		}
	}
	return target, len(files), nil
}

// findSkillByName resolves a skill by name in the selected scope. A project
// scope is the merged visible set, so an org or global skill is found there too
// and exported from its own route.
func findSkillByName(ctx context.Context, c *client.Client, projectID, orgID, name string) (*skills.Skill, error) {
	var (
		list []*skills.Skill
		err  error
	)
	if orgID != "" {
		list, err = c.SDK.Skills.ListOrgSkills(ctx, orgID)
	} else {
		list, err = c.SDK.Skills.List(ctx, projectID)
	}
	if err != nil {
		return nil, fmt.Errorf("listing skills: %w", err)
	}
	for _, s := range list {
		if s.Name == name {
			return s, nil
		}
	}
	where := "global"
	switch {
	case projectID != "":
		where = "project " + projectID
	case orgID != "":
		where = "org " + orgID
	}
	return nil, fmt.Errorf("no skill named %q in %s", name, where)
}

// ─────────────────────────────────────────────
// skills validate
// ─────────────────────────────────────────────

// validateIssue is one line of `memory skills validate` output.
type validateIssue struct {
	Skill    string `json:"skill"`
	Path     string `json:"path,omitempty"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

var skillValidateCmd = &cobra.Command{
	Use:   "validate <dir> [dir...]",
	Short: "Check skill directories locally against the bundle rules",
	Long: `Check a skill directory (or a directory of skill directories) against the same
rules the server applies at ingestion, without contacting the server.

The rules are the ones in the shared bundle walker: SKILL.md frontmatter
(name, description, the agentskills.io limits), name equal to the directory name,
contained relative file paths, no symbolic links, the two stored modes, and the
default caps (1 MiB per file, 5 MiB per bundle, 200 files). Every problem is
printed — the first one does not hide the rest.

  memory skills validate .agents/skills/deploy-checklist
  memory skills validate .agents/skills
  memory skills validate ./skills --json

A directory that contains SKILL.md is validated as one skill; otherwise each of
its immediate subdirectories containing SKILL.md is validated. Exit status is 1
when any error was found; warnings alone do not fail.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		var issues []validateIssue
		skillDirs := 0

		for _, arg := range args {
			dirs, err := resolveValidateDirs(arg)
			if err != nil {
				return err
			}
			for _, dir := range dirs {
				skillDirs++
				// The walker needs the skill directory by name (the
				// name == directory rule), which an OS path only exposes
				// through its parent.
				fsys, name, err := skillDirFS(dir)
				if err != nil {
					return err
				}
				for _, issue := range skillbundle.CheckDir(fsys, name) {
					issues = append(issues, validateIssue{
						Skill:    dir,
						Path:     issue.Path,
						Severity: string(issue.Severity),
						Message:  issue.Message,
					})
				}
			}
		}

		out := cmd.OutOrStdout()
		if skillJSONFlag || output == "json" {
			if err := json.NewEncoder(out).Encode(issues); err != nil {
				return err
			}
		} else {
			printValidateIssues(out, issues)
		}

		errors, warnings := countValidateIssues(issues)
		if errors > 0 {
			return fmt.Errorf("%d error(s) across %d skill director%s", errors, skillDirs, plural(skillDirs))
		}
		if !skillJSONFlag && output != "json" && warnings == 0 {
			_, _ = fmt.Fprintf(out, "%d skill director%s OK\n", skillDirs, plural(skillDirs))
		}
		return nil
	},
}

// resolveValidateDirs turns a validate argument into skill directories. A
// directory that holds SKILL.md is one skill; otherwise its immediate
// subdirectories that hold SKILL.md are the skills.
func resolveValidateDirs(arg string) ([]string, error) {
	info, err := os.Stat(arg)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s does not exist", arg)
		}
		return nil, fmt.Errorf("reading %s: %w", arg, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", arg)
	}
	if _, err := os.Stat(filepath.Join(arg, skillbundle.SkillDirFile)); err == nil {
		return []string{arg}, nil
	}
	entries, err := os.ReadDir(arg)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", arg, err)
	}
	var dirs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sub := filepath.Join(arg, e.Name())
		if _, err := os.Stat(filepath.Join(sub, skillbundle.SkillDirFile)); err == nil {
			dirs = append(dirs, sub)
		}
	}
	return dirs, nil
}

func printValidateIssues(out io.Writer, issues []validateIssue) {
	if len(issues) == 0 {
		return
	}
	lastSkill := ""
	for _, issue := range issues {
		if issue.Skill != lastSkill {
			_, _ = fmt.Fprintf(out, "%s\n", issue.Skill)
			lastSkill = issue.Skill
		}
		if issue.Path != "" {
			_, _ = fmt.Fprintf(out, "  %s: %s: %s\n", issue.Severity, issue.Path, issue.Message)
		} else {
			_, _ = fmt.Fprintf(out, "  %s: %s\n", issue.Severity, issue.Message)
		}
	}
	_, _ = fmt.Fprintf(out, "\n")
}

func countValidateIssues(issues []validateIssue) (errors, warnings int) {
	for _, issue := range issues {
		switch issue.Severity {
		case string(skillbundle.SeverityError):
			errors++
		case string(skillbundle.SeverityWarning):
			warnings++
		}
	}
	return errors, warnings
}

func plural(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

// skillBundleFor reads a discovered skill's bundle with the shared walker: the
// body plus every sibling file. A skill imported from a single SKILL.md carries
// no Dir and therefore no files — that is the documented body-only path.
func skillBundleFor(s FoundSkill) (body string, files []skillbundle.File, warnings []string, err error) {
	if s.Dir == "" {
		return s.Content, nil, nil, nil
	}
	fsys, dir := s.FS, s.Dir
	if fsys == nil {
		fsys, dir, err = skillDirFS(dir)
		if err != nil {
			return "", nil, nil, err
		}
	}
	bundle, warnings, err := skillbundle.WalkDir(fsys, dir)
	if err != nil {
		return "", nil, nil, err
	}
	return bundle.Body, bundle.Files, warnings, nil
}

// skillDirFS exposes an OS directory as an fs.FS rooted at its parent, returning
// the name the walker must see. The path is made absolute first so that
// `validate .` works and so a trailing slash cannot turn the directory into its
// own child.
func skillDirFS(dir string) (fs.FS, string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, "", fmt.Errorf("resolving %s: %w", dir, err)
	}
	return os.DirFS(filepath.Dir(abs)), filepath.Base(abs), nil
}

// uploadSkillBundle writes a created skill's file set. The create API takes the
// body only and the files are their own resource; when the upload fails the
// skill is deleted again, so a failed import leaves nothing stored — a partial
// bundle is never what the caller asked for.
func uploadSkillBundle(ctx context.Context, c *client.Client, skill *skills.Skill, files []skillbundle.File) error {
	if len(files) == 0 {
		return nil
	}
	put := make([]skills.PutSkillFile, 0, len(files))
	for _, f := range files {
		put = append(put, skills.PutSkillFile{
			Path:          f.Path,
			ContentBase64: base64Encode(f.Content),
			Mode:          f.Mode,
		})
	}
	if _, err := replaceSkillFiles(ctx, c, skill, put); err != nil {
		if delErr := deleteSkillByScope(ctx, c, skill); delErr != nil {
			return fmt.Errorf("uploading %d file(s): %w (and cleaning up the created skill failed: %v)", len(files), err, delErr)
		}
		return fmt.Errorf("uploading %d file(s): %w", len(files), err)
	}
	return nil
}

// deleteSkillByScope removes a skill from its own scope.
func deleteSkillByScope(ctx context.Context, c *client.Client, s *skills.Skill) error {
	sc := skillScopeOf(s)
	switch {
	case sc.projectID != "":
		return c.SDK.Skills.Delete(ctx, s.ID)
	case sc.orgID != "":
		return c.SDK.Skills.DeleteOrgSkill(ctx, sc.orgID, s.ID)
	default:
		return c.SDK.Skills.Delete(ctx, s.ID)
	}
}

// base64Encode is the transfer encoding a bundle replacement uses: a bundle can
// hold bytes that are not valid UTF-8.
func base64Encode(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// bundleWarnings renders walker warnings for the importer's output.
func bundleWarnings(name string, warnings []string) []string {
	out := make([]string, 0, len(warnings))
	for _, w := range warnings {
		out = append(out, fmt.Sprintf("%s: %s", name, w))
	}
	return out
}

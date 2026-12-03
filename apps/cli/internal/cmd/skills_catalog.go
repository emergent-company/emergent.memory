package cmd

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
	"github.com/spf13/cobra"
)

// ─────────────────────────────────────────────
// skills catalog — browse and install catalog entries
// ─────────────────────────────────────────────

var (
	skillCatalogSourceFlag string
	skillCatalogAllFlag    bool
)

var skillCatalogCmd = &cobra.Command{
	Use:   "catalog",
	Short: "Browse the built-in and curated skill catalog",
	Long: `Browse the skills that can be installed, without importing anything.

The catalog has two sources:

  builtin  the memory-* skills embedded in this binary (the same copy the server
           reads), installable offline
  curated  a small set of third-party skills pinned to a reviewed commit and a
           permissive licence

A catalog entry is not a separate ingest path: "install" reads the entry's
SKILL.md and bundle and runs the normal skill import.`,
}

var skillCatalogListCmd = &cobra.Command{
	Use:   "list [query]",
	Short: "List installable catalog skills",
	Long: `List installable skills from the catalog, optionally filtered by a
case-insensitive substring of the name or description.

Examples:
  memory skills catalog list
  memory skills catalog list --source curated
  memory skills catalog list review`,
	Args: cobra.MaximumNArgs(1),
	RunE: runSkillCatalogList,
}

var skillCatalogShowCmd = &cobra.Command{
	Use:   "show <name>",
	Short: "Show one catalog skill",
	Args:  cobra.ExactArgs(1),
	RunE:  runSkillCatalogShow,
}

var skillCatalogInstallCmd = &cobra.Command{
	Use:   "install <name>...",
	Short: "Install catalog skills into the current scope",
	Long: `Install one or more catalog skills into the current project (or --org /
--global) scope. The entry's SKILL.md and bundle files are imported with the
normal skill import, so a re-run is idempotent by name.

Examples:
  memory skills catalog install memory-query
  memory skills catalog install --source curated --all
  memory skills catalog install brainstorming test-driven-development`,
	Args: func(cmd *cobra.Command, args []string) error {
		all, _ := cmd.Flags().GetBool("all")
		if !all && len(args) == 0 {
			return fmt.Errorf("name at least one skill, or pass --all")
		}
		return nil
	},
	RunE: runSkillCatalogInstall,
}

func init() {
	skillCatalogListCmd.Flags().StringVar(&skillCatalogSourceFlag, "source", "", "Filter by source: builtin or curated")
	skillCatalogInstallCmd.Flags().StringVar(&skillCatalogSourceFlag, "source", "", "Install every skill from this source (builtin or curated)")
	skillCatalogInstallCmd.Flags().BoolVar(&skillCatalogAllFlag, "all", false, "Install every skill in the catalog (or in --source)")

	skillCatalogCmd.AddCommand(skillCatalogListCmd)
	skillCatalogCmd.AddCommand(skillCatalogShowCmd)
	skillCatalogCmd.AddCommand(skillCatalogInstallCmd)
	skillsCmd.AddCommand(skillCatalogCmd)
}

// catalogView is the listing shape: enough to choose an entry, without the
// snapshots (a built-in body alone is tens of kilobytes).
type catalogView struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version,omitempty"`
	License     string `json:"license,omitempty"`
	Source      string `json:"source"`
	Ref         string `json:"ref,omitempty"`
	Files       int    `json:"files"`
}

func viewOf(e catalog.Entry) catalogView {
	return catalogView{
		Name:        e.Name,
		Description: e.Description,
		Version:     e.Version,
		License:     e.License,
		Source:      e.Source,
		Ref:         e.Ref,
		Files:       len(e.Files),
	}
}

func validateCatalogSource(source string) error {
	if source == "" {
		return nil
	}
	for _, s := range catalog.Sources() {
		if source == s {
			return nil
		}
	}
	return fmt.Errorf("unknown source %q (want builtin or curated)", source)
}

func runSkillCatalogList(cmd *cobra.Command, args []string) error {
	if err := validateCatalogSource(skillCatalogSourceFlag); err != nil {
		return err
	}
	query := ""
	if len(args) > 0 {
		query = args[0]
	}
	entries, err := catalog.Search(query, skillCatalogSourceFlag)
	if err != nil {
		return fmt.Errorf("reading skill catalog: %w", err)
	}
	out := cmd.OutOrStdout()

	if skillJSONFlag || output == "json" {
		views := make([]catalogView, len(entries))
		for i, e := range entries {
			views[i] = viewOf(e)
		}
		return json.NewEncoder(out).Encode(views)
	}

	if len(entries) == 0 {
		_, _ = fmt.Fprintln(out, "No catalog skills match.")
		return nil
	}

	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tSOURCE\tLICENSE\tDESCRIPTION")
	for _, e := range entries {
		licence := e.License
		if licence == "" {
			licence = "-"
		}
		name := e.Name
		if e.Version != "" {
			name += " (v" + e.Version + ")"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", name, e.Source, licence, truncate(e.Description, 72))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "\n%d skill(s). Install with: memory skills catalog install <name>\n", len(entries))
	return nil
}

func runSkillCatalogShow(cmd *cobra.Command, args []string) error {
	name := args[0]
	entry, ok, err := catalog.Get(name)
	if err != nil {
		return fmt.Errorf("reading skill catalog: %w", err)
	}
	if !ok {
		return fmt.Errorf("skill %q is not in the catalog; run `memory skills catalog list`", name)
	}
	out := cmd.OutOrStdout()

	if skillJSONFlag || output == "json" {
		return json.NewEncoder(out).Encode(entry)
	}

	_, _ = fmt.Fprintf(out, "Name:        %s\n", entry.Name)
	_, _ = fmt.Fprintf(out, "Source:      %s\n", entry.Source)
	if entry.Version != "" {
		_, _ = fmt.Fprintf(out, "Version:     %s\n", entry.Version)
	}
	if entry.License != "" {
		_, _ = fmt.Fprintf(out, "License:     %s\n", entry.License)
	}
	if entry.Ref != "" {
		_, _ = fmt.Fprintf(out, "Pinned ref:  %s\n", entry.Ref)
	}
	_, _ = fmt.Fprintf(out, "Description: %s\n", entry.Description)
	if len(entry.Files) > 0 {
		paths := make([]string, len(entry.Files))
		for i, f := range entry.Files {
			paths[i] = f.Path
		}
		_, _ = fmt.Fprintf(out, "Files:       SKILL.md, %s\n", strings.Join(paths, ", "))
	} else {
		_, _ = fmt.Fprintln(out, "Files:       SKILL.md")
	}
	_, _ = fmt.Fprintf(out, "\nInstall with: memory skills catalog install %s\n", entry.Name)
	return nil
}

func runSkillCatalogInstall(cmd *cobra.Command, args []string) error {
	if err := validateCatalogSource(skillCatalogSourceFlag); err != nil {
		return err
	}
	projectID, orgID, err := resolveSkillScope(cmd)
	if err != nil {
		return err
	}
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	var names []string
	if skillCatalogAllFlag {
		entries, err := catalog.List(skillCatalogSourceFlag)
		if err != nil {
			return fmt.Errorf("reading skill catalog: %w", err)
		}
		if len(entries) == 0 {
			return fmt.Errorf("the catalog is empty")
		}
		for _, e := range entries {
			names = append(names, e.Name)
		}
	} else {
		names = args
	}

	found := make([]FoundSkill, 0, len(names))
	cleanups := make([]func(), 0, len(names))
	defer func() {
		for _, cleanup := range cleanups {
			cleanup()
		}
	}()
	for _, name := range names {
		entry, ok, err := catalog.Get(name)
		if err != nil {
			return fmt.Errorf("reading skill catalog: %w", err)
		}
		if !ok {
			return fmt.Errorf("skill %q is not in the catalog; run `memory skills catalog list`", name)
		}
		skill, cleanup, err := catalogFoundSkill(entry)
		if err != nil {
			return fmt.Errorf("skill %q: %w", name, err)
		}
		cleanups = append(cleanups, cleanup)
		found = append(found, skill)
	}

	if len(found) == 0 {
		return fmt.Errorf("nothing to install")
	}
	return importFoundSkills(cmd, c, projectID, orgID, found, true)
}

// catalogFoundSkill materializes an entry's snapshot on disk and returns it as
// a FoundSkill, so the install runs through the same walker and uploader as a
// directory import rather than a catalog-specific writer.
func catalogFoundSkill(entry catalog.Entry) (FoundSkill, func(), error) {
	fm, err := parseSkillFrontmatterFromBytes([]byte(entry.SkillMD), entry.Name)
	if err != nil {
		return FoundSkill{}, nil, err
	}
	fsys, dir, cleanup, err := materializeCatalogEntry(entry)
	if err != nil {
		return FoundSkill{}, nil, err
	}
	return FoundSkill{
		Path:          path.Join(dir, skillbundle.SkillDirFile),
		Name:          fm.Name,
		Description:   fm.Description,
		Version:       fm.EffectiveVersion(),
		License:       fm.License,
		Compatibility: fm.Compatibility,
		AllowedTools:  fm.AllowedTools,
		Content:       skillContentFromBytes([]byte(entry.SkillMD)),
		Metadata:      fm.metadataMap(),
		Dir:           dir,
		FS:            fsys,
	}, cleanup, nil
}

// materializeCatalogEntry writes the snapshot to a temporary directory and
// exposes it as an fs.FS rooted at its parent. The caller removes the directory
// once the import has finished.
func materializeCatalogEntry(entry catalog.Entry) (fs.FS, string, func(), error) {
	parent, err := os.MkdirTemp("", "memory-skill-catalog-")
	if err != nil {
		return nil, "", nil, fmt.Errorf("creating temporary directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(parent) }

	dir := filepath.Join(parent, entry.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		cleanup()
		return nil, "", nil, fmt.Errorf("creating skill directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, skillbundle.SkillDirFile), []byte(entry.SkillMD), 0o644); err != nil {
		cleanup()
		return nil, "", nil, fmt.Errorf("writing SKILL.md: %w", err)
	}
	for _, f := range entry.Files {
		mode := f.Mode
		if mode == 0 {
			mode = 0o644
		}
		target := filepath.Join(dir, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			cleanup()
			return nil, "", nil, fmt.Errorf("creating %s: %w", f.Path, err)
		}
		if err := os.WriteFile(target, []byte(f.Content), os.FileMode(mode)); err != nil {
			cleanup()
			return nil, "", nil, fmt.Errorf("writing %s: %w", f.Path, err)
		}
	}
	return os.DirFS(parent), entry.Name, cleanup, nil
}

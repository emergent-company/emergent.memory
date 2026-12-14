package cmd

// Object-type convergence surfaces: the shipped catalogue as it applies to a
// project, the ranked merge candidates for a source type, and the merge itself.
// They wrap the schema-registry SDK reads and the existing merge primitive, so an
// operator can go from "what should this type have been?" to the conversion
// without leaving the CLI.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	internalui "github.com/emergent-company/emergent.memory/apps/cli/internal/ui"
	sdkschemaregistry "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaregistry"
	"github.com/spf13/cobra"
)

var (
	schemaCatalogQueryFlag     string
	schemaCatalogCategoryFlag  string
	schemaCatalogInstalledFlag bool
	schemaCatalogLimitFlag     int
	schemaCandidatesLimitFlag  int

	schemaMergeTargetFlag        string
	schemaMergeForceFlag         bool
	schemaMergeMappingsFlag      []string
	schemaMergeDropsFlag         []string
	schemaMergeKeyConflictFlag   string
	schemaMergeValueConflictFlag string
)

// getSchemaRegistryClient resolves the project context and returns the
// schema-registry client (the domain behind types, merge and the catalogue
// discovery reads).
func getSchemaRegistryClient(cmd *cobra.Command) (*sdkschemaregistry.Client, error) {
	c, err := getClient(cmd)
	if err != nil {
		return nil, err
	}

	projectID, err := resolveProjectContext(cmd, schemaProjectFlag)
	if err != nil {
		return nil, err
	}

	// Same org resolution as the schema client: never guess an org, let the
	// shared client derive it from the project (issue #324).
	c.ResolveProjectContext(context.Background(), projectID)
	return c.SDK.SchemaRegistry, nil
}

// ─────────────────────────────────────────────
// schemas catalog
// ─────────────────────────────────────────────

var schemasCatalogCmd = &cobra.Command{
	Use:   "catalog",
	Short: "Browse the shipped object-type catalogue as it applies to the project",
	Long: `Browse the shipped object-type catalogue: the vocabulary a project should
converge onto. Each row names whether the project already holds the type
("installed") or holds it only as a projected ancestor ("projected").

Filter with --query (case-insensitive substring), --category, or --installed.
Use --output json to receive the raw response.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := getSchemaRegistryClient(cmd)
		if err != nil {
			return err
		}

		result, err := client.CatalogueTypes(context.Background(), client.ProjectID(), sdkschemaregistry.CatalogueTypesQuery{
			Query:         schemaCatalogQueryFlag,
			Category:      schemaCatalogCategoryFlag,
			InstalledOnly: schemaCatalogInstalledFlag,
			Limit:         schemaCatalogLimitFlag,
		})
		if err != nil {
			return fmt.Errorf("failed to list the catalogue: %w", err)
		}

		out := cmd.OutOrStdout()
		if schemaOutputFlag == "json" {
			return json.NewEncoder(out).Encode(result)
		}
		printCatalogueTypes(out, result)
		return nil
	},
}

// printCatalogueTypes renders the catalogue browse as a compact table.
func printCatalogueTypes(out io.Writer, result *sdkschemaregistry.CatalogueTypesResult) {
	if result == nil {
		_, _ = fmt.Fprintln(out, "No catalogue types.")
		return
	}
	version := result.Version
	if version == "" {
		version = "unknown"
	}
	_, _ = fmt.Fprintf(out, "Catalogue (version %s, %d types):\n", version, result.Total)
	if len(result.Types) == 0 {
		_, _ = fmt.Fprintln(out, "  (none)")
		return
	}
	table := internalui.NewTable(internalui.TableConfig{Compact: true})
	table.SetHeaders([]string{"Name", "Installed", "Projected", "Category", "Parent", "Properties"})
	for _, t := range result.Types {
		installed := ""
		if t.Installed {
			installed = "yes"
		}
		projected := ""
		if t.Projected {
			projected = "yes"
		}
		table.AddRow([]string{
			t.Name, installed, projected, t.Category, t.Parent,
			strings.Join(t.Properties, ", "),
		})
	}
	_, _ = fmt.Fprint(out, table.Render())
	_, _ = fmt.Fprintln(out, "\nUse 'memory schemas merge-candidates <type>' to see what a project type could converge onto.")
}

// ─────────────────────────────────────────────
// schemas merge-candidates
// ─────────────────────────────────────────────

var schemasMergeCandidatesCmd = &cobra.Command{
	Use:   "merge-candidates <type-name>",
	Short: "List plausible merge targets for an object type",
	Long: `List the shipped catalogue types and project-authored types a source type
could be merged into, ranked by property overlap. Each candidate reports the
properties it shares with the source (which keep their names) and the source
properties a mapping would still have to cover ("mapping required").

A merge target must be live in the project: an uninstalled catalogue candidate is
listed for discovery and has to be installed before a merge can name it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := getSchemaRegistryClient(cmd)
		if err != nil {
			return err
		}

		result, err := client.MergeCandidates(context.Background(), client.ProjectID(), args[0], schemaCandidatesLimitFlag)
		if err != nil {
			return fmt.Errorf("failed to list merge candidates: %w", err)
		}

		out := cmd.OutOrStdout()
		if schemaOutputFlag == "json" {
			return json.NewEncoder(out).Encode(result)
		}
		printMergeCandidates(out, result)
		return nil
	},
}

// printMergeCandidates renders the ranked shortlist as a compact table.
func printMergeCandidates(out io.Writer, result *sdkschemaregistry.MergeCandidatesResult) {
	if result == nil {
		_, _ = fmt.Fprintln(out, "No candidates.")
		return
	}
	_, _ = fmt.Fprintf(out, "Merge candidates for %s (%d source properties):\n", result.Source, len(result.SourceProperties))
	if len(result.Candidates) == 0 {
		_, _ = fmt.Fprintln(out, "  (none)")
		return
	}
	table := internalui.NewTable(internalui.TableConfig{Compact: true})
	table.SetHeaders([]string{"Target", "Origin", "Installed", "Overlap", "Mapping required"})
	for _, candidate := range result.Candidates {
		installed := ""
		if candidate.Installed {
			installed = "yes"
		}
		table.AddRow([]string{
			candidate.Name,
			candidate.Origin,
			installed,
			fmt.Sprintf("%.0f%%", candidate.PropertyOverlap*100),
			strings.Join(candidate.UnmappedSourceProperties, ", "),
		})
	}
	_, _ = fmt.Fprint(out, table.Render())
}

// ─────────────────────────────────────────────
// schemas merge
// ─────────────────────────────────────────────

var schemasMergeCmd = &cobra.Command{
	Use:   "merge <source-type>",
	Short: "Merge an object type into another through an explicit property mapping",
	Long: `Fold a source object type into a target type the project declares: every
object of the source is retyped, its properties are rewritten through the
mapping, and the source row is retired (archived, with its definition history
kept).

Use --map from=to to move a property and --drop name to discard one. Every source
property the target does not already offer must be mapped or dropped, or the
merge refuses; --force acknowledges an incomplete conversion instead. Run with
--dry-run first: the response lists the properties the mapping still has to cover
and any key or value conflicts.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(schemaMergeTargetFlag) == "" {
			return fmt.Errorf("--target is required")
		}
		mapping, err := parseMergeMappings(schemaMergeMappingsFlag, schemaMergeDropsFlag)
		if err != nil {
			return err
		}

		client, err := getSchemaRegistryClient(cmd)
		if err != nil {
			return err
		}

		result, err := client.MergeType(context.Background(), client.ProjectID(), args[0], &sdkschemaregistry.MergeTypeRequest{
			Target:          schemaMergeTargetFlag,
			Properties:      mapping,
			Force:           schemaMergeForceFlag,
			OnKeyConflict:   schemaMergeKeyConflictFlag,
			OnValueConflict: schemaMergeValueConflictFlag,
			DryRun:          schemaDryRunFlag,
		})
		if err != nil {
			return fmt.Errorf("failed to merge type: %w", err)
		}

		out := cmd.OutOrStdout()
		if schemaOutputFlag == "json" {
			return json.NewEncoder(out).Encode(result)
		}
		printMergeResult(out, result)
		return nil
	},
}

// parseMergeMappings turns the repeatable --map from=to and --drop name flags into
// the request's mapping, sorted by source so the request is deterministic.
func parseMergeMappings(mappings, drops []string) ([]sdkschemaregistry.MergePropertyMapping, error) {
	out := make([]sdkschemaregistry.MergePropertyMapping, 0, len(mappings)+len(drops))
	seen := make(map[string]struct{}, len(mappings)+len(drops))
	for _, raw := range mappings {
		from, to, ok := strings.Cut(raw, "=")
		from = strings.TrimSpace(from)
		to = strings.TrimSpace(to)
		if !ok || from == "" || to == "" {
			return nil, fmt.Errorf("invalid --map %q: use from=to", raw)
		}
		if _, dup := seen[from]; dup {
			return nil, fmt.Errorf("property %q is mapped more than once", from)
		}
		seen[from] = struct{}{}
		out = append(out, sdkschemaregistry.MergePropertyMapping{From: from, To: to})
	}
	for _, raw := range drops {
		from := strings.TrimSpace(raw)
		if from == "" {
			return nil, fmt.Errorf("invalid --drop %q: a property name is required", raw)
		}
		if _, dup := seen[from]; dup {
			return nil, fmt.Errorf("property %q is mapped more than once", from)
		}
		seen[from] = struct{}{}
		out = append(out, sdkschemaregistry.MergePropertyMapping{From: from, Drop: true})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].From < out[j].From })
	return out, nil
}

// printMergeResult renders a merge report, applied or planned.
func printMergeResult(out io.Writer, result *sdkschemaregistry.MergeTypeResult) {
	if result == nil {
		_, _ = fmt.Fprintln(out, "No merge result.")
		return
	}
	mode := ""
	if result.DryRun {
		mode = " [dry run]"
	}
	_, _ = fmt.Fprintf(out, "Merge %s -> %s%s\n", result.Source, result.Target, mode)
	_, _ = fmt.Fprintf(out, "  objects:        %d\n", result.ObjectCount)
	_, _ = fmt.Fprintf(out, "  history rows:   %d\n", result.HistoryRowCount)
	if result.Reembedded > 0 {
		_, _ = fmt.Fprintf(out, "  re-embedded:    %d\n", result.Reembedded)
	}
	if len(result.Mapping) > 0 {
		parts := make([]string, 0, len(result.Mapping))
		for _, m := range result.Mapping {
			if m.Drop {
				parts = append(parts, m.From+" drop")
				continue
			}
			parts = append(parts, m.From+" -> "+m.To)
		}
		_, _ = fmt.Fprintf(out, "  mapping:        %s\n", strings.Join(parts, ", "))
	}
	if len(result.UnmappedSourceProperties) > 0 {
		_, _ = fmt.Fprintf(out, "  unmapped:       %s\n", strings.Join(result.UnmappedSourceProperties, ", "))
	}
	if len(result.UndeclaredOnTarget) > 0 {
		_, _ = fmt.Fprintf(out, "  undeclared:     %s\n", strings.Join(result.UndeclaredOnTarget, ", "))
	}
	if result.ValueConflictCount > 0 {
		_, _ = fmt.Fprintf(out, "  value conflicts: %d\n", result.ValueConflictCount)
	}
	if len(result.KeyConflicts) > 0 {
		keys := make([]string, 0, len(result.KeyConflicts))
		for _, conflict := range result.KeyConflicts {
			keys = append(keys, conflict.Key)
		}
		_, _ = fmt.Fprintf(out, "  key conflicts:  %s\n", strings.Join(keys, ", "))
	}
	if result.ArchivedTypeName != "" {
		_, _ = fmt.Fprintf(out, "  archived as:    %s\n", result.ArchivedTypeName)
	}
	if result.MergeID != "" {
		_, _ = fmt.Fprintf(out, "  merge id:       %s\n", result.MergeID)
	}
	if result.DryRun {
		_, _ = fmt.Fprintln(out, "\nDry run: nothing was written. Re-run without --dry-run to apply.")
	}
}

package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/client"
	"github.com/emergent-company/emergent.memory/apps/cli/internal/completion"
	"github.com/emergent-company/emergent.memory/apps/cli/internal/config"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/apitokens"
	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/modelconfig"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/projects"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/provider"
	"github.com/juju/ansiterm"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var projectsCmd = &cobra.Command{
	Use:     "projects",
	Short:   "Manage projects",
	Long:    "Commands for managing projects in the Memory platform",
	GroupID: "account",
}

var listProjectsCmd = &cobra.Command{
	Use:   "list",
	Short: "List all projects",
	Long: `List all projects you have access to.

Output prints a numbered list with each project's Name and ID. If the project
has a project info document set, it is shown beneath the name. Use the --stats
flag to also display per-project counts for Documents, Graph Objects,
Relationships, Extraction jobs (total/running/queued), and installed Schemas
(with their object and relationship type names).

With --json the output shape is stable: every documented field of a project is
always present, with null for values that were never set, so scripts can rely on
the keys. The stats object is only included when --stats is passed.`,
	RunE: runListProjects,
}

var getProjectCmd = &cobra.Command{
	Use:   "get [name-or-id]",
	Short: "Get project details",
	Long: `Get details for a specific project by name or ID.

Prints the project's Name, ID, and Org ID. If a project info document is set
it is shown as well. Use the --stats flag to additionally display counts for
Documents, Graph Objects, Relationships, Extraction jobs, and installed Schemas
with their object and relationship type names.

With --json the output shape is stable: every documented field of a project is
always present, with null for values that were never set, so scripts can rely on
the keys. The stats object is only included when --stats is passed.`,
	Args:              cobra.MaximumNArgs(1),
	ValidArgsFunction: completion.ProjectNamesCompletionFunc(),
	RunE:              runGetProject,
}

var createProjectCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new project",
	Long: `Create a new project in the Memory platform.

Prints the new project's Name and ID on success. If the new project has no LLM
provider credentials configured, a warning is shown explaining that AI features
(embeddings, search, extraction) will not work until a provider is added via
'memory provider configure-project'.`,
	RunE: runCreateProject,
}

var deleteProjectCmd = &cobra.Command{
	Use:               "delete [project-id]",
	Short:             "Delete a project",
	Long:              "Permanently delete a project and all its data",
	Args:              cobra.MaximumNArgs(1),
	ValidArgsFunction: completion.ProjectNamesCompletionFunc(),
	RunE:              runDeleteProject,
}

var setProjectCmd = &cobra.Command{
	Use:   "set [name-or-id]",
	Short: "Set active project",
	Long: `Set the active project context.

Updates project_id in ~/.memory/config.yaml and writes MEMORY_PROJECT_ID,
MEMORY_PROJECT_NAME, and MEMORY_PROJECT_API_KEY into .env.local in the current
directory (file mode 0600) so that subsequent CLI commands and application code
automatically use the selected project. If no existing token is found for the
project, a new one is created automatically. Run without arguments to select
interactively from a numbered list of available projects.

Use --clear to remove the active project from the global config.`,
	Args:              cobra.MaximumNArgs(1),
	ValidArgsFunction: completion.ProjectNamesCompletionFunc(),
	RunE:              runSetProject,
}

var projectsCreateTokenCmd = &cobra.Command{
	Use:   "create-token [project-name-or-id]",
	Short: "Create a new API token for a project",
	Long: `Create a new project-scoped API token (emt_...) and print it.

The token is printed to stdout only. Pass --write-env to also merge it into
.env.local in the current directory as MEMORY_PROJECT_API_KEY (file mode 0600),
which is what makes subsequent CLI commands in that directory pick it up
automatically. Writing a live credential to a file is opt-in: the current
working directory is often a checkout, where a stray .env.local is a leak risk.

Scopes default to the read and write presets (documents:*, graph:*, schema:*,
agents:*, projects:*, search, journal:read).

Example:
  memory projects create-token my-project --name onboard-token
  memory projects create-token my-project --write-env`,
	Args:              cobra.MaximumNArgs(1),
	ValidArgsFunction: completion.ProjectNamesCompletionFunc(),
	RunE:              runProjectsCreateToken,
}

var (
	createTokenName     string
	createTokenScopes   []string
	createTokenNoEnv    bool
	createTokenWriteEnv bool
)

// shouldWriteTokenEnv decides whether create-token merges the token into
// .env.local. Writing is opt-in (#2068): a token-creation command must not drop
// a plaintext credential into an arbitrary working directory. --no-env is kept
// as a deprecated spelling of the new default so existing scripts that pass it
// do not fail, but the two flags contradict each other and are rejected
// together rather than silently preferring one.
func shouldWriteTokenEnv(writeEnv, noEnv bool) (bool, error) {
	if writeEnv && noEnv {
		return false, fmt.Errorf("--write-env and --no-env are mutually exclusive")
	}
	return writeEnv, nil
}

// writeTokenToEnvLocal merges MEMORY_PROJECT_API_KEY into .env.local in dir,
// preserving every other key, and returns the absolute path of the file. The
// mode and refusal rules live in writeEnvLocal, shared with `memory init` and
// `memory projects set`.
func writeTokenToEnvLocal(dir, token string) (string, error) {
	return writeEnvLocal(dir, map[string]string{"MEMORY_PROJECT_API_KEY": token})
}

func runProjectsCreateToken(cmd *cobra.Command, args []string) error {
	// Validate the flags before creating a token: a contradictory combination
	// must not leave a minted credential behind.
	writeEnv, err := shouldWriteTokenEnv(createTokenWriteEnv, createTokenNoEnv)
	if err != nil {
		return err
	}

	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	projectID, err := resolveProjectArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	scopes := createTokenScopes
	if len(scopes) == 0 {
		scopes = presetScopes("read", "write")
	}

	name := createTokenName
	if name == "" {
		name = "cli-token"
	}

	resp, err := c.SDK.APITokens.Create(context.Background(), projectID, &apitokens.CreateTokenRequest{
		Name:   name,
		Scopes: scopes,
	})
	if err != nil {
		return fmt.Errorf("failed to create token: %w", err)
	}

	fmt.Printf("Token created: %s\n", resp.Token)

	if writeEnv {
		path, err := writeTokenToEnvLocal(".", resp.Token)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not write .env.local: %v\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "Warning: wrote the plaintext token to %s (mode 0600). It is a live credential — keep it out of version control.\n", path)
		}
	}

	return nil
}

var setProjectProviderCmd = &cobra.Command{
	Use:   "set-provider [project-name-or-id] <provider>",
	Short: "Configure the LLM provider for a project",
	Long: `Configure the LLM provider credentials for a specific project.

Supported providers: google, google-vertex, openai, deepseek. Prints the
provider name, the configured generative model, and the embedding model on
success. Use flags such as --api-key, --embedding-model, and
--generative-model to specify credentials and model overrides.`,
	Args:      cobra.RangeArgs(1, 2),
	ValidArgs: []string{"google", "google-vertex", "openai", "deepseek"},
	RunE:      runSetProjectProvider,
}

var setProjectInfoCmd = &cobra.Command{
	Use:   "set-info [project-name-or-id]",
	Short: "Set the project info document",
	Long: `Set the project info document — a Markdown description of this project's
purpose, goals, audience, and context. Agents and MCP clients read this via the
get_project_info tool to orient themselves before working with the project's data.

Provide content via --file (read a .md file) or --text (inline string).
If no project is specified, the active project from config/env is used.

Examples:
  memory projects set-info --file README.md
  memory projects set-info my-project --file docs/project-info.md
  memory projects set-info --text "This project tracks internal HR documents."`,
	Args:              cobra.MaximumNArgs(1),
	ValidArgsFunction: completion.ProjectNamesCompletionFunc(),
	RunE:              runSetProjectInfo,
}

var setBudgetCmd = &cobra.Command{
	Use:   "set-budget [project-name-or-id]",
	Short: "Set the weekly and monthly spend budgets for a project",
	Long: `Set or clear a project's spend budgets.

Two windows are enforced independently: the monthly cap (budget_usd) over the
UTC calendar month, and the weekly cap (budget_weekly_usd) over the ISO week
(Monday 00:00 UTC). Either window reaching its cap blocks agent runs until it
resets. When spend exceeds a window's cap times its alert threshold (default
0.8), the project's admins get an in-app notification and an email — at most
once per window.

Set a cap to 0 to clear it. With no flags but --weekly, only the weekly window
is touched.

Examples:
  memory projects set-budget my-project --budget 50
  memory projects set-budget my-project --budget 100 --threshold 0.9
  memory projects set-budget my-project --weekly 15 --weekly-threshold 0.75
  memory projects set-budget --budget 25`,
	Args:              cobra.MaximumNArgs(1),
	ValidArgsFunction: completion.ProjectNamesCompletionFunc(),
	RunE:              runSetBudget,
}

var (
	setBudgetAmount          float64
	setBudgetThreshold       float64
	setBudgetWeeklyAmount    float64
	setBudgetWeeklyThreshold float64
)

func runSetBudget(cmd *cobra.Command, args []string) error {
	monthlySet := cmd.Flags().Changed("budget") || cmd.Flags().Changed("threshold")
	weeklySet := cmd.Flags().Changed("weekly") || cmd.Flags().Changed("weekly-threshold")
	if !monthlySet && !weeklySet {
		return fmt.Errorf("--budget or --weekly is required")
	}

	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	projectID, err := resolveProjectArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	req := &projects.UpdateProjectRequest{}
	// Only the windows this invocation names are written: UpdateProjectRequest
	// uses pointers, so an omitted field leaves the stored cap untouched —
	// setting the weekly cap must never silently clear the monthly one.
	if monthlySet {
		req.BudgetUSD = &setBudgetAmount
		if cmd.Flags().Changed("threshold") {
			req.BudgetAlertThreshold = &setBudgetThreshold
		}
	}
	if weeklySet {
		req.BudgetWeeklyUSD = &setBudgetWeeklyAmount
		if cmd.Flags().Changed("weekly-threshold") {
			req.BudgetWeeklyAlertThreshold = &setBudgetWeeklyThreshold
		}
	}

	project, err := c.SDK.Projects.Update(context.Background(), projectID, req)
	if err != nil {
		return fmt.Errorf("failed to update project budget: %w", err)
	}

	monthly := budgetCapLabel(cmd.Flags().Changed("budget"), setBudgetAmount, project.BudgetUSD)
	weekly := budgetCapLabel(cmd.Flags().Changed("weekly"), setBudgetWeeklyAmount, project.BudgetWeeklyUSD)
	if monthly == "not set" && weekly == "not set" {
		fmt.Printf("Budgets cleared for project %q (%s).\n", project.Name, project.ID)
		return nil
	}
	fmt.Printf("Budgets set for project %q (%s):\n", project.Name, project.ID)
	fmt.Printf("  Monthly budget:    %s\n", monthly)
	fmt.Printf("  Weekly budget:     %s\n", weekly)
	return nil
}

// budgetCapLabel renders one window's cap after an update: the value just sent
// when the flag was given (0 = now uncapped), otherwise whatever the server
// echoes back. "not set" covers both a nil column and a zero/non-positive cap,
// which the server treats as uncapped.
func budgetCapLabel(changed bool, flagValue float64, stored *float64) string {
	switch {
	case changed && flagValue > 0:
		return fmt.Sprintf("$%.2f", flagValue)
	case !changed && stored != nil && *stored > 0:
		return fmt.Sprintf("$%.2f", *stored)
	default:
		return "not set"
	}
}

var (
	setInfoFile string
	setInfoText string
)

var (
	setProviderAPIKey     string
	setProviderSAFile     string
	setProviderGCPProject string
	setProviderLocation   string
	setProviderBaseURL    string
	setProviderEmbedding  string
	setProviderGenerative string
	setProviderName       string
	setProjectClearFlag   bool
)

var (
	projectName        string
	projectDescription string
	projectOrgID       string
	projectStatsFlag   bool
	projectMembersFlag bool
	// Query flags
	filterFlag string
	sortFlag   string
	limitFlag  int
	offsetFlag int
	searchFlag string
)

// configFilePath returns the CLI config file path for cmd. `agents create` and
// `agents update` define a local --config carrying an agent config JSON object
// (issue #1952), which shadows the global persistent --config. Those flags are
// annotated, so this helper always reads the global value from the root
// command for them.
//
// For every other command the local/inherited flag is authoritative. If it was
// not set, the root persistent flag is consulted as well: with
// rootCmd.TraverseChildren, a global `--config` placed before the subcommand
// is parsed by the root and never reaches a leaf flag that shadows the name
// (the `config` group defines just such a local --config path flag), so the
// leaf's copy stays empty.
func configFilePath(cmd *cobra.Command) string {
	local := cmd.Flags().Lookup("config")

	if local != nil && len(local.Annotations["memory_agent_config"]) > 0 {
		if root := cmd.Root(); root != nil {
			if global := root.PersistentFlags().Lookup("config"); global != nil && global != local {
				path, _ := root.PersistentFlags().GetString("config")
				return path
			}
		}
		return ""
	}

	if local != nil && local.Changed {
		return local.Value.String()
	}

	if root := cmd.Root(); root != nil && root != cmd {
		if global := root.PersistentFlags().Lookup("config"); global != nil && global != local && global.Changed {
			path, _ := root.PersistentFlags().GetString("config")
			return path
		}
	}

	if local != nil {
		return local.Value.String()
	}
	return ""
}

func getClient(cmd *cobra.Command) (*client.Client, error) {
	configPath := configFilePath(cmd)
	if configPath == "" {
		configPath = config.DiscoverPath("")
	}

	cfg, err := config.LoadWithEnv(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	// Apply persistent flag values from global viper. LoadWithEnv uses a
	// separate viper instance (env vars + config file only), so CLI flags
	// bound in root.go init() are not visible to it. Read them here and
	// let them override whatever was loaded from the config file.
	if v := viper.GetString("server"); v != "" {
		cfg.ServerURL = v
	}
	if v := viper.GetString("project_token"); v != "" {
		cfg.ProjectToken = v
	}

	// An explicit --project overrides a configured project token that is bound
	// to a different project (issue #324). A token scoped to project A cannot
	// address project B, so fall back to account credentials rather than
	// silently operating on A or failing with a bare 403. Only the flag counts:
	// config-file and environment values are defaults, not overrides.
	if target := explicitProjectFlag(cmd); target != "" {
		if !cmd.Flags().Changed("project-token") && projectTokenBoundElsewhere(cfg, target) {
			cfg.ProjectToken = ""
		}
		// X-Project-ID must carry an ID, so only a UUID can be applied before
		// the project name is resolved. A name clears the stale config project
		// so commands resolve it themselves instead of addressing the old one.
		if isUUID(target) {
			cfg.ProjectID = target
		} else {
			cfg.ProjectID = ""
		}
	}

	if cfg.ServerURL == "" {
		return nil, fmt.Errorf("no server URL configured. Set MEMORY_SERVER_URL or run: memory config set-server <url>")
	}

	return client.New(cfg)
}

// projectJSON is the shape `--json` emits for a project. The SDK type carries
// `omitempty` on its optional fields, so unset values vanish and the object's
// key set depends on project state — a consumer cannot treat `--json` as a
// schema. Projecting onto a type without `omitempty` keeps every documented
// field present, with null for values that were never set. `stats` stays
// conditional because it is only fetched with --stats.
type projectJSON struct {
	ID                         string                 `json:"id"`
	Name                       string                 `json:"name"`
	OrgID                      string                 `json:"orgId"`
	ProjectInfo                *string                `json:"project_info"`
	ChatPromptTemplate         *string                `json:"chat_prompt_template"`
	AutoExtractObjects         *bool                  `json:"auto_extract_objects"`
	AutoExtractConfig          map[string]interface{} `json:"auto_extract_config"`
	BudgetUSD                  *float64               `json:"budget_usd"`
	BudgetAlertThreshold       *float64               `json:"budget_alert_threshold"`
	BudgetWeeklyUSD            *float64               `json:"budget_weekly_usd"`
	BudgetWeeklyAlertThreshold *float64               `json:"budget_weekly_alert_threshold"`
	Stats                      *projects.ProjectStats `json:"stats,omitempty"`
}

func newProjectJSON(p projects.Project) projectJSON {
	return projectJSON{
		ID:                         p.ID,
		Name:                       p.Name,
		OrgID:                      p.OrgID,
		ProjectInfo:                p.ProjectInfo,
		ChatPromptTemplate:         p.ChatPromptTemplate,
		AutoExtractObjects:         p.AutoExtractObjects,
		AutoExtractConfig:          p.AutoExtractConfig,
		BudgetUSD:                  p.BudgetUSD,
		BudgetAlertThreshold:       p.BudgetAlertThreshold,
		BudgetWeeklyUSD:            p.BudgetWeeklyUSD,
		BudgetWeeklyAlertThreshold: p.BudgetWeeklyAlertThreshold,
		Stats:                      p.Stats,
	}
}

func newProjectJSONList(in []projects.Project) []projectJSON {
	out := make([]projectJSON, 0, len(in))
	for _, p := range in {
		out = append(out, newProjectJSON(p))
	}
	return out
}

func printProjectStats(stats *projects.ProjectStats) {
	if stats == nil {
		return
	}
	fmt.Println("  Stats:")
	fmt.Printf("    • Documents: %d\n", stats.DocumentCount)
	fmt.Printf("    • Objects: %d\n", stats.ObjectCount)
	fmt.Printf("    • Relationships: %d\n", stats.RelationshipCount)

	jobsStr := fmt.Sprintf("%d total", stats.TotalJobs)
	if stats.RunningJobs > 0 {
		jobsStr += fmt.Sprintf(", %d running", stats.RunningJobs)
	}
	if stats.QueuedJobs > 0 {
		jobsStr += fmt.Sprintf(", %d queued", stats.QueuedJobs)
	}
	fmt.Printf("    • Extraction jobs: %s\n", jobsStr)

	if len(stats.Schemas) == 0 {
		fmt.Println("    • Schemas: none")
	} else {
		fmt.Println("    • Schemas:")
		for _, pack := range stats.Schemas {
			fmt.Printf("      - %s@%s\n", pack.Name, pack.Version)

			if len(pack.ObjectTypes) > 0 {
				fmt.Printf("        Objects: %s\n", strings.Join(pack.ObjectTypes, ", "))
			} else {
				fmt.Println("        Objects: none")
			}

			if len(pack.RelationshipTypes) > 0 {
				fmt.Printf("        Relationships: %s\n", strings.Join(pack.RelationshipTypes, ", "))
			} else {
				fmt.Println("        Relationships: none")
			}
		}
	}
}

func runListProjects(cmd *cobra.Command, args []string) error {
	c, err := getAccountClient(cmd)
	if err != nil {
		return err
	}

	opts := &projects.ListOptions{}
	if projectStatsFlag {
		opts.IncludeStats = true
	}

	projectList, err := c.SDK.Projects.List(context.Background(), opts)
	if err != nil {
		return fmt.Errorf("failed to list projects: %w", err)
	}

	if len(projectList) == 0 {
		if output == "json" {
			fmt.Println("[]")
			return nil
		}
		fmt.Println("No projects found.")
		return nil
	}

	total := len(projectList)
	if limitFlag > 0 || offsetFlag > 0 {
		start := offsetFlag
		if start > total {
			start = total
		}
		end := total
		if limitFlag > 0 {
			end = start + limitFlag
		}
		if end > total {
			end = total
		}
		projectList = projectList[start:end]
	}

	if output == "json" {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(newProjectJSONList(projectList))
	}

	if compact {
		for _, p := range projectList {
			fmt.Printf("%-40s  %s  %s\n", p.Name, p.ID, p.OrgID)
		}
		return nil
	}

	// Build org name lookup map
	orgNames := map[string]string{}
	if orgList, err := c.SDK.Orgs.List(context.Background()); err == nil {
		for _, o := range orgList {
			orgNames[o.ID] = o.Name
		}
	}

	header := fmt.Sprintf("Found %d project(s)", total)
	if limitFlag > 0 || offsetFlag > 0 {
		header = fmt.Sprintf("Showing %d–%d of %d project(s)", offsetFlag+1, offsetFlag+len(projectList), total)
	}
	fmt.Printf("%s:\n", cHeader(header))

	// Group projects by org, preserving first-seen order
	type orgGroup struct {
		name     string
		id       string
		projects []struct {
			idx int
			p   projects.Project
		}
	}
	var orgOrder []string
	orgMap := map[string]*orgGroup{}
	for i, p := range projectList {
		if _, seen := orgMap[p.OrgID]; !seen {
			orgOrder = append(orgOrder, p.OrgID)
			name := orgNames[p.OrgID]
			orgMap[p.OrgID] = &orgGroup{name: name, id: p.OrgID}
		}
		orgMap[p.OrgID].projects = append(orgMap[p.OrgID].projects, struct {
			idx int
			p   projects.Project
		}{i + 1, p})
	}

	for _, orgID := range orgOrder {
		g := orgMap[orgID]
		fmt.Println()
		if g.name != "" {
			fmt.Printf("  %s  %s\n", cBold(g.name), cDim(g.id))
		} else {
			fmt.Printf("  %s\n", cDim(g.id))
		}
		for _, entry := range g.projects {
			fmt.Println()
			prefix := fmt.Sprintf("%d.", entry.idx)
			fmt.Printf("    %-4s %s  %s\n", prefix, cBold(entry.p.Name), cDim(entry.p.ID))
			if projectMembersFlag {
				members, merr := c.SDK.Projects.ListMembers(context.Background(), entry.p.ID)
				if merr == nil && len(members) > 0 {
					tw := ansiterm.NewTabWriter(os.Stdout, 0, 0, 2, ' ', 0)
					for _, m := range members {
						var displayName string
						if m.DisplayName != nil && *m.DisplayName != "" {
							displayName = *m.DisplayName
						} else if m.FirstName != nil && *m.FirstName != "" {
							if m.LastName != nil && *m.LastName != "" {
								displayName = *m.FirstName + " " + *m.LastName
							} else {
								displayName = *m.FirstName
							}
						}
						email := m.Email
						if email == "" {
							email = cDim("(unknown)")
						}
						fmt.Fprintf(tw, "         %s\t%s\t%s\n",
							email,
							cDim(displayName),
							colorRole(m.Role),
						)
					}
					tw.Flush()
				}
			}
			if projectStatsFlag && entry.p.Stats != nil {
				printProjectStats(entry.p.Stats)
			}
		}
	}
	fmt.Println()

	return nil
}

func runGetProject(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	projectID, err := resolveProjectArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	opts := &projects.GetOptions{}
	if projectStatsFlag {
		opts.IncludeStats = true
	}

	project, err := c.SDK.Projects.Get(context.Background(), projectID, opts)
	if err != nil {
		return fmt.Errorf("failed to get project: %w", err)
	}

	if output == "json" {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(newProjectJSON(*project))
	}

	orgName := project.OrgID
	if orgList, err2 := c.SDK.Orgs.List(context.Background()); err2 == nil {
		for _, o := range orgList {
			if o.ID == project.OrgID {
				orgName = o.Name
				break
			}
		}
	}
	fmt.Println()
	fmt.Printf("  Name:        %s  %s\n", cBold(project.Name), cDim(project.ID))
	fmt.Printf("  Org:         %s  %s\n", cBold(orgName), cDim(project.OrgID))
	// Print stats if requested
	if projectStatsFlag && project.Stats != nil {
		fmt.Println()
		printProjectStats(project.Stats)
	}

	return nil
}

// isUUID checks if a string looks like a UUID
func isUUID(s string) bool {
	// Simple check: UUIDs are 36 chars with hyphens in specific positions
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// resolveProjectArgOrPick resolves a project name/ID from args[0], or, when
// args is empty and stdin is a terminal, launches the interactive project
// picker. Returns the resolved project ID.
func resolveProjectArgOrPick(cmd *cobra.Command, c *client.Client, args []string) (string, error) {
	if len(args) > 0 && args[0] != "" {
		return resolveProjectNameOrID(c, args[0])
	}

	// No arg — try the interactive picker.
	cfg, _ := config.LoadWithEnv(config.DiscoverPath(""))
	if cfg == nil {
		cfg = &config.Config{}
	}
	pickedID, pickErr := promptProjectPicker(cmd, cfg)
	if pickErr != nil {
		return "", pickErr
	}
	if pickedID != "" {
		return pickedID, nil
	}
	return "", fmt.Errorf("project is required — pass a project name or ID, or select one interactively")
}

// resolveProjectNameOrID resolves a project name or ID to a project ID.
// If the input looks like a UUID, it's returned as-is.
// Otherwise, it fetches all projects and finds a match by name (case-insensitive).
func resolveProjectNameOrID(c *client.Client, nameOrID string) (string, error) {
	if isUUID(nameOrID) {
		return nameOrID, nil
	}

	// Treat as a name — look up all projects and match
	projectList, err := c.SDK.Projects.List(context.Background(), nil)
	if err != nil {
		return "", fmt.Errorf("failed to list projects for name resolution: %w", err)
	}

	var matches []projects.Project
	for _, p := range projectList {
		if strings.EqualFold(p.Name, nameOrID) {
			matches = append(matches, p)
		}
	}

	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no project found with name %q", nameOrID)
	case 1:
		return matches[0].ID, nil
	default:
		fmt.Printf("Multiple projects match %q:\n", nameOrID)
		for _, p := range matches {
			fmt.Printf("  - %s (%s)\n", p.Name, p.ID)
		}
		return "", fmt.Errorf("ambiguous project name %q — use the project ID instead", nameOrID)
	}
}

func runCreateProject(cmd *cobra.Command, args []string) error {
	if projectName == "" {
		return fmt.Errorf("project name is required. Use --name flag")
	}

	c, err := getAccountClient(cmd)
	if err != nil {
		return err
	}

	orgID := projectOrgID
	if orgID == "" {
		orgs, err := c.SDK.Orgs.List(context.Background())
		if err != nil {
			return fmt.Errorf("failed to fetch organizations: %w", err)
		}
		if len(orgs) == 0 {
			// Org list may be empty for OAuth users due to membership resolution.
			// Fall back to deriving the org ID from an existing project.
			existingProjects, listErr := c.SDK.Projects.List(context.Background(), nil)
			if listErr == nil && len(existingProjects) > 0 && existingProjects[0].OrgID != "" {
				orgID = existingProjects[0].OrgID
			}
		} else {
			orgID = orgs[0].ID
		}
	}
	if orgID == "" {
		return fmt.Errorf("could not determine organization ID.\nSpecify it with: memory projects create --name %q --org-id <org-id>", projectName)
	}

	req := &projects.CreateProjectRequest{
		Name:  projectName,
		OrgID: orgID,
	}

	project, err := c.SDK.Projects.Create(context.Background(), req)
	if err != nil {
		return fmt.Errorf("failed to create project: %w", err)
	}

	fmt.Println("Project created successfully!")
	fmt.Printf("  Name: %s (%s)\n", project.Name, project.ID)

	// Warn if no LLM provider is configured for the new project. Provider
	// credentials are project-scoped (org-level config is deprecated), so the
	// check has to be against this project, not the organization.
	configs, credErr := c.SDK.Provider.ListProjectConfigs(context.Background(), project.ID)
	if credErr == nil && len(configs) == 0 {
		fmt.Println()
		fmt.Println("Warning: No LLM provider credentials are configured for this project.")
		fmt.Println("AI features (embeddings, search, extraction) will not work until you add one.")
		fmt.Printf("  Run: memory provider configure-project google --api-key <api-key> --project %s\n", project.ID)
	}

	return nil
}

func runDeleteProject(cmd *cobra.Command, args []string) error {
	c, err := getAccountClient(cmd)
	if err != nil {
		return err
	}

	projectID, err := resolveProjectArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := c.SDK.Projects.Delete(ctx, projectID); err != nil {
		return fmt.Errorf("failed to delete project: %w", err)
	}

	fmt.Printf("Project %s deletion initiated. It will be removed in the background.\n", projectID)
	return nil
}

// setProjectEnvLocal records the active project in dir/.env.local with mode
// 0600 and prints the absolute path once. It is the `projects set` entry point
// into the writer shared with `memory init` and `create-token --write-env`.
func setProjectEnvLocal(w io.Writer, dir, projectID, projectName, token string) (string, error) {
	return writeProjectEnvLocal(w, dir, projectID, projectName, token, nil)
}

func runSetProject(cmd *cobra.Command, args []string) error {
	// Handle --clear: remove project_id from global config and .env.local
	if setProjectClearFlag {
		configPath, _ := cmd.Flags().GetString("config")
		if configPath == "" {
			configPath = config.DiscoverPath("")
		}
		cfg, err := config.Load(configPath)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to load config: %w", err)
		}
		if cfg == nil {
			cfg = &config.Config{}
		}
		cfg.ProjectID = ""
		if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
			return fmt.Errorf("failed to create config directory: %w", err)
		}
		if err := config.Save(cfg, configPath); err != nil {
			return fmt.Errorf("failed to save config: %w", err)
		}
		fmt.Println("Active project cleared from config.")
		return nil
	}

	c, err := getAccountClient(cmd)
	if err != nil {
		return err
	}

	var selectedProjectID string
	var selectedProjectName string

	if len(args) == 0 {
		// Interactive mode
		fmt.Println("Fetching projects...")
		projectList, err := c.SDK.Projects.List(context.Background(), &projects.ListOptions{})
		if err != nil {
			return fmt.Errorf("failed to list projects: %w", err)
		}
		if len(projectList) == 0 {
			return fmt.Errorf("no projects found. Create one first.")
		}

		fmt.Println("\nAvailable Projects:")
		for i, p := range projectList {
			fmt.Printf("%d. %s (%s)\n", i+1, p.Name, p.ID)
		}

		reader := bufio.NewReader(os.Stdin)
		for {
			fmt.Print("\nSelect a project (enter number): ")
			input, _ := reader.ReadString('\n')
			input = strings.TrimSpace(input)
			if input == "" {
				return fmt.Errorf("selection cancelled")
			}

			num, err := strconv.Atoi(input)
			if err == nil && num > 0 && num <= len(projectList) {
				selectedProjectID = projectList[num-1].ID
				selectedProjectName = projectList[num-1].Name
				break
			}
			fmt.Println("Invalid selection. Please enter a valid number.")
		}
	} else {
		// Resolve name or ID
		id, err := resolveProjectNameOrID(c, args[0])
		if err != nil {
			return err
		}
		selectedProjectID = id

		// Fetch the project to get its name
		projectList, err := c.SDK.Projects.List(context.Background(), &projects.ListOptions{})
		if err != nil {
			return err
		}
		for _, p := range projectList {
			if p.ID == selectedProjectID {
				selectedProjectName = p.Name
				break
			}
		}
		if selectedProjectName == "" {
			selectedProjectName = "Unknown Project"
		}
	}

	fmt.Printf("\nSelected project: %s\n", selectedProjectName)
	fmt.Println("Fetching/generating project token...")

	// Find or create a token
	tokensResp, err := c.SDK.APITokens.List(context.Background(), selectedProjectID)
	if err != nil {
		return fmt.Errorf("failed to list tokens: %w", err)
	}

	var tokenValue string

	if len(tokensResp.Tokens) > 0 {
		// Try to fetch full token for the first one
		firstToken := tokensResp.Tokens[0]
		fullTokenResp, err := c.SDK.APITokens.Get(context.Background(), selectedProjectID, firstToken.ID)
		if err == nil && fullTokenResp.Token != "" {
			tokenValue = fullTokenResp.Token
		}
	}

	if tokenValue == "" {
		// Generate a new one
		fmt.Println("No existing viewable token found. Generating a new one...")
		tokenName := cliTokenName()
		defaultScopes := presetScopes("read", "write")
		req := &apitokens.CreateTokenRequest{
			Name:   tokenName,
			Scopes: defaultScopes,
		}
		createResp, err := c.SDK.APITokens.Create(context.Background(), selectedProjectID, req)
		if err != nil && sdkerrors.IsConflict(err) {
			// Token name already exists (e.g. re-running setup on same machine).
			// Retry with a timestamp suffix so we never collide.
			tokenName = fmt.Sprintf("%s-%d", tokenName, time.Now().Unix())
			req.Name = tokenName
			createResp, err = c.SDK.APITokens.Create(context.Background(), selectedProjectID, req)
		}
		if err != nil {
			return fmt.Errorf("failed to create token: %w", err)
		}
		tokenValue = createResp.Token
	}

	// Write to .env.local, preserving existing keys and forcing mode 0600.
	if _, err := setProjectEnvLocal(os.Stdout, ".", selectedProjectID, selectedProjectName, tokenValue); err != nil {
		return fmt.Errorf("failed to write to .env.local: %w", err)
	}

	// Also update project_id in the global config (~/.memory/config.yaml)
	configPath, _ := cmd.Flags().GetString("config")
	if configPath == "" {
		configPath = config.DiscoverPath("")
	}
	globalCfg, loadErr := config.Load(configPath)
	if loadErr != nil && !os.IsNotExist(loadErr) {
		fmt.Fprintf(os.Stderr, "Warning: could not load global config: %v\n", loadErr)
	} else {
		if globalCfg == nil {
			globalCfg = &config.Config{}
		}
		globalCfg.ProjectID = selectedProjectID
		if mkErr := os.MkdirAll(filepath.Dir(configPath), 0755); mkErr == nil {
			if saveErr := config.Save(globalCfg, configPath); saveErr != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not update global config: %v\n", saveErr)
			}
		}
	}

	fmt.Printf("\nActive project set to: %s (%s)\n", selectedProjectName, selectedProjectID)
	return nil
}

func runSetProjectProvider(cmd *cobra.Command, args []string) error {
	var nameOrID, providerName string
	if len(args) == 1 {
		// Only provider given — pick a project interactively.
		providerName = args[0]
	} else {
		// Both project and provider given.
		nameOrID = args[0]
		providerName = args[1]
	}

	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	var pickArgs []string
	if nameOrID != "" {
		pickArgs = []string{nameOrID}
	}
	projectID, err := resolveProjectArgOrPick(cmd, c, pickArgs)
	if err != nil {
		return err
	}

	req := &provider.UpsertProviderConfigRequest{
		Slug:            setProviderName,
		APIKey:          setProviderAPIKey,
		GCPProject:      setProviderGCPProject,
		Location:        setProviderLocation,
		EmbeddingModel:  setProviderEmbedding,
		GenerativeModel: setProviderGenerative,
	}

	switch providerName {
	case provider.ProviderGoogleAI:
		if setProviderAPIKey == "" {
			return fmt.Errorf("--api-key is required for google")
		}
		req.APIKey = setProviderAPIKey

	case provider.ProviderVertexAI:
		if setProviderSAFile == "" && (setProviderGCPProject == "" || setProviderLocation == "") {
			return fmt.Errorf("--sa-file or both --gcp-project and --location are required for google-vertex")
		}
		req.GCPProject = setProviderGCPProject
		req.Location = setProviderLocation

	case provider.ProviderOpenAI:
		if setProviderAPIKey == "" {
			return fmt.Errorf("--api-key is required for openai")
		}
		req.APIKey = setProviderAPIKey
		req.BaseURL = setProviderBaseURL // optional

	case provider.ProviderDeepSeek:
		if setProviderAPIKey == "" {
			return fmt.Errorf("--api-key is required for deepseek")
		}
		req.APIKey = setProviderAPIKey
		req.BaseURL = setProviderBaseURL // optional

	default:
		return fmt.Errorf("unsupported provider %q; must be google, google-vertex, openai, or deepseek", providerName)
	}

	if setProviderSAFile != "" {
		data, err := os.ReadFile(setProviderSAFile)
		if err != nil {
			return fmt.Errorf("failed to read service account file: %w", err)
		}
		req.ServiceAccountJSON = string(data)
	}

	cfg, err := c.SDK.Provider.UpsertProjectConfig(context.Background(), projectID, providerName, req)
	if err != nil {
		return fmt.Errorf("failed to set project provider config: %w", err)
	}

	fmt.Printf("Provider config for project %q set (provider: %s).\n", projectID, providerName)
	if cfg.GenerativeModel != "" {
		fmt.Printf("  Generative model: %s\n", cfg.GenerativeModel)
	}
	if cfg.EmbeddingModel != "" {
		fmt.Printf("  Embedding model:  %s\n", cfg.EmbeddingModel)
	}
	return nil
}

func runSetProjectInfo(cmd *cobra.Command, args []string) error {
	if setInfoFile == "" && setInfoText == "" {
		return fmt.Errorf("provide content via --file <path> or --text <string>")
	}
	if setInfoFile != "" && setInfoText != "" {
		return fmt.Errorf("use either --file or --text, not both")
	}

	var content string
	if setInfoFile != "" {
		data, err := os.ReadFile(setInfoFile)
		if err != nil {
			return fmt.Errorf("failed to read file %q: %w", setInfoFile, err)
		}
		content = string(data)
	} else {
		content = setInfoText
	}

	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("project info content is empty")
	}

	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	var projectID string
	if len(args) > 0 {
		projectID, err = resolveProjectNameOrID(c, args[0])
		if err != nil {
			return err
		}
	} else {
		projectID, err = resolveProjectContext(cmd, "")
		if err != nil {
			return err
		}
	}

	_, err = c.SDK.Projects.Update(context.Background(), projectID, &projects.UpdateProjectRequest{
		ProjectInfo: &content,
	})
	if err != nil {
		return fmt.Errorf("failed to update project info: %w", err)
	}

	if setInfoFile != "" {
		fmt.Printf("Project info updated from %q.\n", setInfoFile)
	} else {
		fmt.Println("Project info updated.")
	}
	return nil
}

// ── set-models ─────────────────────────────────────────────────────────────────

var (
	setModelsGenerative      string
	setModelsEmbedding       string
	setModelsProject         string
	setModelsClearGenerative bool
	setModelsClearEmbedding  bool
)

var setModelsCmd = &cobra.Command{
	Use:   "set-models",
	Short: "Set the default generative and/or embedding model for a project",
	Long: `Set the default generative and/or embedding model for a project.
Model names must include a provider prefix: provider/model-name

Only the models you pass are changed; an omitted flag keeps that model's
current value. Use --clear-generative or --clear-embedding to remove one
model, or DELETE the model-config endpoint to clear both.

Examples:
  memory projects set-models --generative google/gemini-2.5-flash
  memory projects set-models --embedding google/gemini-embedding-001 --project <projectId>
  memory projects set-models --clear-embedding`,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := getClient(cmd)
		if err != nil {
			return err
		}
		if strings.TrimSpace(setModelsGenerative) == "" && strings.TrimSpace(setModelsEmbedding) == "" &&
			!setModelsClearGenerative && !setModelsClearEmbedding {
			return fmt.Errorf("pass --generative and/or --embedding, or --clear-generative/--clear-embedding")
		}
		projectID := setModelsProject
		if projectID == "" {
			projectID = os.Getenv("MEMORY_PROJECT_ID")
		}
		if projectID == "" {
			return fmt.Errorf("--project is required (or set MEMORY_PROJECT_ID)")
		}
		req := &modelconfig.UpsertRequest{
			GenerativeModel: setModelsGenerative,
			EmbeddingModel:  setModelsEmbedding,
			ClearGenerative: setModelsClearGenerative,
			ClearEmbedding:  setModelsClearEmbedding,
		}
		cfg, err := c.SDK.ModelConfig.Upsert(context.Background(), projectID, req)
		if err != nil {
			return fmt.Errorf("failed to set models: %w", err)
		}
		fmt.Printf("Model config updated for project %s\n", projectID)
		if cfg.GenerativeModel != "" {
			fmt.Printf("  Generative: %s\n", cfg.GenerativeModel)
		}
		if cfg.EmbeddingModel != "" {
			fmt.Printf("  Embedding:  %s\n", cfg.EmbeddingModel)
		}
		return nil
	},
}

// ── show-models ────────────────────────────────────────────────────────────────

// showModelsModel is one resolved model in the machine-readable contract.
type showModelsModel struct {
	Model  string `json:"model" yaml:"model"`
	Source string `json:"source" yaml:"source"`
}

// showModelsJSON is the shape `--output json|yaml` emits for show-models. It is
// projected explicitly instead of marshalling modelconfig.EffectiveModelConfig
// so the key set cannot drift with the SDK's json tags: every field is always
// present, and a model the server could not resolve is "" (empty string) rather
// than a missing key — scripts can rely on the shape (see #2065).
type showModelsJSON struct {
	ProjectID  string          `json:"projectId" yaml:"projectId"`
	Generative showModelsModel `json:"generative" yaml:"generative"`
	Embedding  showModelsModel `json:"embedding" yaml:"embedding"`
}

func newShowModelsJSON(projectID string, cfg *modelconfig.EffectiveModelConfig) showModelsJSON {
	out := showModelsJSON{ProjectID: projectID}
	if cfg != nil {
		out.Generative = showModelsModel{Model: cfg.GenerativeModel, Source: cfg.GenerativeModelSource}
		out.Embedding = showModelsModel{Model: cfg.EmbeddingModel, Source: cfg.EmbeddingModelSource}
	}
	return out
}

// showModelsOutputFormats are the values of the global --output flag that
// show-models can render. table (also the empty default) is the human block.
var showModelsOutputFormats = []string{"table", "json", "yaml"}

// validateShowModelsOutput rejects formats show-models cannot render instead of
// silently printing the human block, which made a mis-set --output look like a
// successful machine-readable run (#2067).
func validateShowModelsOutput(format string) error {
	switch format {
	case "", "table", "json", "yaml":
		return nil
	case "csv":
		return fmt.Errorf("--output csv is not supported by 'projects show-models'; supported formats: %s",
			strings.Join(showModelsOutputFormats, ", "))
	default:
		return fmt.Errorf("unsupported output format %q for 'projects show-models'; supported formats: %s",
			format, strings.Join(showModelsOutputFormats, ", "))
	}
}

// renderShowModels writes the resolved model config in the requested format.
// Structured formats use the same encoder as the rest of the CLI; table keeps
// the historical human block byte-for-byte.
func renderShowModels(cmd *cobra.Command, format, projectID string, cfg *modelconfig.EffectiveModelConfig) error {
	if err := validateShowModelsOutput(format); err != nil {
		return err
	}
	if cfg == nil {
		cfg = &modelconfig.EffectiveModelConfig{}
	}

	w := cmd.OutOrStdout()
	handled, err := emitStructuredTo(w, format, newShowModelsJSON(projectID, cfg))
	if err != nil || handled {
		return err
	}

	_, _ = fmt.Fprintf(w, "Effective model config for project %s\n", projectID)
	genModel := cfg.GenerativeModel
	if genModel == "" {
		genModel = "(not set)"
	}
	embModel := cfg.EmbeddingModel
	if embModel == "" {
		embModel = "(not set)"
	}
	_, _ = fmt.Fprintf(w, "  Generative: %-40s [%s]\n", genModel, cfg.GenerativeModelSource)
	_, _ = fmt.Fprintf(w, "  Embedding:  %-40s [%s]\n", embModel, cfg.EmbeddingModelSource)
	return nil
}

var showModelsProject string

var showModelsCmd = &cobra.Command{
	Use:   "show-models",
	Short: "Show the effective model config for a project",
	Long: `Show the resolved generative and embedding models for a project,
including where each model was resolved from (project config, provider config,
or none).

With --output json or --output yaml the output shape is stable:
{"projectId": "...", "generative": {"model": "...", "source": "..."},
 "embedding": {"model": "...", "source": "..."}}. Every key is always present;
a model the server could not resolve is an empty string. Formats other than
table, json, and yaml are rejected rather than silently rendered as text.

Examples:
  memory projects show-models
  memory projects show-models --project <projectId>
  memory projects show-models --project <projectId> --output json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// Validate before touching the network: a bad --output must fail fast.
		if err := validateShowModelsOutput(output); err != nil {
			return err
		}
		c, err := getClient(cmd)
		if err != nil {
			return err
		}
		projectID := showModelsProject
		if projectID == "" {
			projectID = os.Getenv("MEMORY_PROJECT_ID")
		}
		if projectID == "" {
			return fmt.Errorf("--project is required (or set MEMORY_PROJECT_ID)")
		}
		cfg, err := c.SDK.ModelConfig.GetEffective(context.Background(), projectID)
		if err != nil {
			return fmt.Errorf("failed to get model config: %w", err)
		}
		return renderShowModels(cmd, output, projectID, cfg)
	},
}

func init() {
	createProjectCmd.Flags().StringVar(&projectName, "name", "", "Project name (required)")
	createProjectCmd.Flags().StringVar(&projectDescription, "description", "", "Project description")
	createProjectCmd.Flags().StringVar(&projectOrgID, "org-id", "", "Organization ID (auto-detected if not specified)")
	_ = createProjectCmd.MarkFlagRequired("name")

	listProjectsCmd.Flags().BoolVar(&projectStatsFlag, "stats", false, "Include project statistics (documents, objects, jobs, schemas)")
	listProjectsCmd.Flags().BoolVar(&projectMembersFlag, "members", false, "Include project members with roles")
	listProjectsCmd.Flags().StringVar(&filterFlag, "filter", "", "Filter results (e.g., 'name=MyProject,status=active')")
	listProjectsCmd.Flags().StringVar(&sortFlag, "sort", "", "Sort results (e.g., 'name:asc' or 'updated_at:desc')")
	listProjectsCmd.Flags().IntVar(&limitFlag, "limit", 0, "Maximum number of results (default from config)")
	listProjectsCmd.Flags().IntVar(&offsetFlag, "offset", 0, "Number of results to skip")
	listProjectsCmd.Flags().StringVar(&searchFlag, "search", "", "Search projects by name or description")

	getProjectCmd.Flags().BoolVar(&projectStatsFlag, "stats", false, "Include project statistics (documents, objects, jobs, schemas)")

	setProjectCmd.Flags().BoolVar(&setProjectClearFlag, "clear", false, "Clear the active project from config")

	setProjectProviderCmd.Flags().StringVar(&setProviderAPIKey, "api-key", "", "API key for the provider")
	setProjectProviderCmd.Flags().StringVar(&setProviderSAFile, "sa-file", "", "Path to Vertex AI service account JSON (for google-vertex)")
	setProjectProviderCmd.Flags().StringVar(&setProviderGCPProject, "gcp-project", "", "GCP project ID (for google-vertex)")
	setProjectProviderCmd.Flags().StringVar(&setProviderLocation, "location", "", "GCP region (for google-vertex)")
	setProjectProviderCmd.Flags().StringVar(&setProviderBaseURL, "base-url", "", "OpenAI-compatible base URL (for openai)")
	setProjectProviderCmd.Flags().StringVar(&setProviderEmbedding, "embedding-model", "", "Override embedding model for this project")
	setProjectProviderCmd.Flags().StringVar(&setProviderGenerative, "generative-model", "", "Override generative model for this project")
	setProjectProviderCmd.Flags().StringVar(&setProviderName, "name", "", "Provider instance name (slug); defaults to the provider name. Use a distinct name to add a second instance of the same provider type")

	projectsCreateTokenCmd.Flags().StringVar(&createTokenName, "name", "cli-token", "Token name")
	projectsCreateTokenCmd.Flags().StringSliceVar(&createTokenScopes, "scopes", nil, "Token scopes or presets (read, write; e.g. --scopes read,write). Default: read,write")
	projectsCreateTokenCmd.Flags().BoolVar(&createTokenWriteEnv, "write-env", false, "Also write the token to .env.local in the current directory (mode 0600); off by default")
	projectsCreateTokenCmd.Flags().BoolVar(&createTokenNoEnv, "no-env", false, "Deprecated: writing to .env.local is off by default")
	_ = projectsCreateTokenCmd.Flags().MarkDeprecated("no-env", "writing to .env.local is now opt-in via --write-env")

	setProjectInfoCmd.Flags().StringVar(&setInfoFile, "file", "", "Path to a Markdown file to use as project info")
	setProjectInfoCmd.Flags().StringVar(&setInfoText, "text", "", "Inline project info text")

	setBudgetCmd.Flags().Float64Var(&setBudgetAmount, "budget", 0, "Monthly budget in USD (set to 0 to clear)")
	setBudgetCmd.Flags().Float64Var(&setBudgetThreshold, "threshold", 0.8, "Monthly alert threshold as a fraction of budget (e.g. 0.8 = 80%)")
	setBudgetCmd.Flags().Float64Var(&setBudgetWeeklyAmount, "weekly", 0, "Weekly budget in USD (set to 0 to clear)")
	setBudgetCmd.Flags().Float64Var(&setBudgetWeeklyThreshold, "weekly-threshold", 0.8, "Weekly alert threshold as a fraction of budget (e.g. 0.8 = 80%)")

	// set-models flags
	setModelsCmd.Flags().StringVar(&setModelsGenerative, "generative", "", "Generative model with provider prefix, e.g. google/gemini-2.5-flash")
	setModelsCmd.Flags().StringVar(&setModelsEmbedding, "embedding", "", "Embedding model with provider prefix, e.g. google/gemini-embedding-001")
	setModelsCmd.Flags().BoolVar(&setModelsClearGenerative, "clear-generative", false, "Remove the stored default generative model")
	setModelsCmd.Flags().BoolVar(&setModelsClearEmbedding, "clear-embedding", false, "Remove the stored default embedding model")
	setModelsCmd.Flags().StringVar(&setModelsProject, "project", "", "Project ID (auto-detected from MEMORY_PROJECT_ID)")

	// show-models flags
	showModelsCmd.Flags().StringVar(&showModelsProject, "project", "", "Project ID (auto-detected from MEMORY_PROJECT_ID)")

	projectsCmd.AddCommand(setModelsCmd)
	projectsCmd.AddCommand(showModelsCmd)

	projectsCmd.AddCommand(listProjectsCmd)
	projectsCmd.AddCommand(getProjectCmd)
	projectsCmd.AddCommand(createProjectCmd)
	projectsCmd.AddCommand(deleteProjectCmd)
	projectsCmd.AddCommand(setProjectCmd)
	projectsCmd.AddCommand(setProjectInfoCmd)
	projectsCmd.AddCommand(setProjectProviderCmd)
	projectsCmd.AddCommand(projectsCreateTokenCmd)
	projectsCmd.AddCommand(setBudgetCmd)

	// Team management subcommands
	initTeamCmd()
	projectsCmd.AddCommand(teamCmd)

	rootCmd.AddCommand(projectsCmd)
}

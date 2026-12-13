package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/client"
	internalui "github.com/emergent-company/emergent.memory/apps/cli/internal/ui"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/agents"
	"github.com/spf13/cobra"
)

var agentsCmd = &cobra.Command{
	Use:     "agents",
	Short:   "Manage runtime agents",
	Long:    "Commands for managing runtime agents (scheduling, triggers, execution state)",
	GroupID: "ai",
}

var listAgentsCmd = &cobra.Command{
	Use:   "list",
	Short: "List all agents",
	Long: `List all agents configured for the current project.

Prints a numbered list with each agent's Name, ID, Enabled status, Trigger
Type, Cron schedule (if any), Description (if set), Last Run timestamp, and
Last Run Status. Use --project to specify a project other than the active one.`,
	RunE: runListAgents,
}

var getAgentCmd = &cobra.Command{
	Use:   "get [id]",
	Short: "Get agent details",
	Long: `Get full details for a specific agent by its ID.

Prints Name, ID, Project ID, Strategy Type, Enabled status, Trigger Type,
Execution Mode, Cron Schedule (if set), Description (if set), Prompt (if set),
Reaction Config (Object Types and Events), Last Run At, Last Run Status,
Created At, Updated At, and any extra Config JSON.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runGetAgent,
}

var createAgentCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new agent",
	Long: `Create a new runtime agent for the current project.

Examples:
  memory agents create --name "my-agent" --project <id>
  memory agents create --name "cron-agent" --trigger-type schedule --cron "0 2 * * *"
  memory agents create --name "reaction-agent" --trigger-type reaction --reaction-events created,updated --reaction-object-types document
  memory agents create --name "queue-drainer" --config '{"triggerCondition":{"mode":"all","checks":[{"type":"pending_work_min","params":{"source":"consolidation_pairs","min":1}}]},"concurrency":{"maxConcurrentRuns":1,"onOverlap":"skip"}}'

--config (or --config-file) carries the agent config object validated by the
server: triggerCondition, concurrency, and other runtime settings. On update
--config REPLACES the stored config object rather than merging into it. Note
that the global --config flag selects the CLI config file and must appear
before the subcommand; the local --config on this command carries agent JSON.`,
	RunE: runCreateAgent,
}

var updateAgentCmd = &cobra.Command{
	Use:   "update [id]",
	Short: "Update an agent",
	Long: `Update an existing agent.

Other fields are a partial update: only the flags you pass are sent. --config
and --config-file are the exception — the server stores config as one JSON
object, so a config update REPLACES the whole stored config rather than
merging into it. Resubmit every section (e.g. triggerCondition and
concurrency) you want to keep.

When the server rejects a config write (HTTP 400 names the offending check),
the command prints the agent's current stored config so you can rebuild a
valid replacement.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runUpdateAgent,
}

var deleteAgentCmd = &cobra.Command{
	Use:   "delete [id]",
	Short: "Delete an agent",
	Long: `Delete an agent by ID.

Prints "Agent <id> deleted successfully." on success.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runDeleteAgent,
}

var triggerAgentCmd = &cobra.Command{
	Use:   "trigger [id]",
	Short: "Trigger an agent run",
	Long: `Trigger an immediate run of an agent.

Prints "Agent triggered successfully!" with an optional message on success, or
"Agent trigger failed." with an error message on failure.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runTriggerAgent,
}

var runsAgentCmd = &cobra.Command{
	Use:   "runs [id]",
	Short: "List agent runs",
	Long: `List recent runs for an agent. Each run entry shows:
  - Run ID and status (running, completed, failed)
  - Start time and duration
  - Token usage: input tokens / output tokens
  - Estimated cost in USD (e.g. "Cost: $0.001234")

Use --limit to control how many runs are returned (default 10).
Use "memory agents get-run [run-id]" to get the full breakdown for a specific run.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runGetAgentRuns,
}

var getRunCmd = &cobra.Command{
	Use:   "get-run [run-id]",
	Short: "Get details for a specific run",
	Long: `Get full details for a specific agent run by its run ID. Output includes:
  - Run ID, agent ID, status, start/end times
  - Token usage: total input tokens, total output tokens
  - Estimated cost in USD
  - Root run ID (for sub-runs triggered by a parent run)
  - Any output or error message from the run

No --project flag is required — run IDs are globally unique.

This is the primary command to check the cost of a specific agent run.`,
	Args: cobra.ExactArgs(1),
	RunE: runGetRunByID,
}

// Flags for agents
var (
	agentProjectID        string
	agentName             string
	agentStrategyType     string
	agentPrompt           string
	agentCronSchedule     string
	agentEnabled          string
	agentTriggerType      string
	agentExecutionMode    string
	agentDescription      string
	agentReactionEvents   string
	agentReactionObjTypes string
	agentRunsLimit        int
	getRunJSONOutput      bool
	agentListLimit        int
	agentListPage         int
	listAgentsJSONOutput  bool
	getAgentJSONOutput    bool
	runsAgentJSONOutput   bool
	triggerInputFlag      string
	triggerModelFlag      string
	triggerEnvVarsFlag    []string
	agentConfig           string
	agentConfigFile       string
)

// resolveAgentArgOrPick resolves an agent ID from args[0], or, when args is
// empty and stdin is a terminal, lists agents in the current project and shows
// an interactive picker. Returns the resolved agent ID.
func resolveAgentArgOrPick(cmd *cobra.Command, c *client.Client, args []string) (string, error) {
	if len(args) > 0 && args[0] != "" {
		return args[0], nil
	}

	if isNonInteractive() {
		return "", fmt.Errorf("agent ID is required — pass an ID or run interactively to pick from a list")
	}

	result, err := c.SDK.Agents.List(context.Background())
	if err != nil {
		return "", fmt.Errorf("failed to list agents: %w", err)
	}
	agentList := result.Data
	if len(agentList) == 0 {
		return "", fmt.Errorf("no agents found in the current project")
	}

	items := make([]PickerItem, len(agentList))
	for i, a := range agentList {
		label := a.Name
		if a.Description != nil && *a.Description != "" {
			desc := *a.Description
			if len(desc) > 55 {
				desc = desc[:52] + "…"
			}
			label = a.Name + "  " + desc
		}
		items[i] = PickerItem{ID: a.ID, Name: label}
	}

	id, _, err := promptResourcePicker("Select an agent", items)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", fmt.Errorf("agent ID is required")
	}
	return id, nil
}

func runListAgents(cmd *cobra.Command, args []string) error {
	// Resolve project first — this triggers the interactive picker when no
	// project is configured and the terminal is interactive.
	projectID, err := resolveProjectContext(cmd, agentProjectID)
	if err != nil {
		return err
	}

	c, err := getClient(cmd)
	if err != nil {
		return err
	}
	c.SetContext("", projectID)

	result, err := c.SDK.Agents.List(context.Background())
	if err != nil {
		return fmt.Errorf("failed to list agents: %w", err)
	}

	if listAgentsJSONOutput {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result.Data)
	}

	if len(result.Data) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No agents found.")
		return nil
	}

	total := len(result.Data)
	data := paginate(result.Data, agentListLimit, agentListPage)

	if compact {
		for _, a := range data {
			fmt.Fprintf(cmd.OutOrStdout(), "%-40s  %s\n", a.Name, a.ID)
		}
		return nil
	}

	if h := paginationHeader(total, agentListLimit, agentListPage); h != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "%s:\n\n", h)
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "Found %d agent(s):\n\n", total)
	}
	for i, a := range data {
		fmt.Fprintf(cmd.OutOrStdout(), "%d. %s\n", i+1, a.Name)
		fmt.Fprintf(cmd.OutOrStdout(), "   ID:           %s\n", a.ID)
		fmt.Fprintf(cmd.OutOrStdout(), "   Enabled:      %v\n", a.Enabled)
		fmt.Fprintf(cmd.OutOrStdout(), "   Trigger Type: %s\n", a.TriggerType)
		if a.CronSchedule != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "   Cron:         %s\n", a.CronSchedule)
		}
		if a.Description != nil && *a.Description != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "   Description:  %s\n", *a.Description)
		}
		if a.LastRunAt != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "   Last Run:     %s\n", a.LastRunAt.Format("2006-01-02 15:04:05"))
		}
		if a.LastRunStatus != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "   Last Status:  %s\n", *a.LastRunStatus)
		}
		fmt.Fprintln(cmd.OutOrStdout())
	}

	return nil
}

func runGetAgent(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	agentID, err := resolveAgentArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	result, err := c.SDK.Agents.Get(context.Background(), agentID)
	if err != nil {
		return fmt.Errorf("failed to get agent: %w", err)
	}

	a := result.Data
	if getAgentJSONOutput {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(a)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Agent: %s\n", a.Name)
	fmt.Fprintf(cmd.OutOrStdout(), "  ID:             %s\n", a.ID)
	fmt.Fprintf(cmd.OutOrStdout(), "  Project ID:     %s\n", a.ProjectID)
	fmt.Fprintf(cmd.OutOrStdout(), "  Strategy Type:  %s\n", a.StrategyType)
	fmt.Fprintf(cmd.OutOrStdout(), "  Enabled:        %v\n", a.Enabled)
	fmt.Fprintf(cmd.OutOrStdout(), "  Trigger Type:   %s\n", a.TriggerType)
	fmt.Fprintf(cmd.OutOrStdout(), "  Execution Mode: %s\n", a.ExecutionMode)
	if a.CronSchedule != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "  Cron Schedule:  %s\n", a.CronSchedule)
	}
	if a.Description != nil && *a.Description != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "  Description:    %s\n", *a.Description)
	}
	if a.Prompt != nil && *a.Prompt != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "  Prompt:         %s\n", *a.Prompt)
	}
	if a.ReactionConfig != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  Reaction Config:\n")
		if len(a.ReactionConfig.ObjectTypes) > 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "    Object Types: %s\n", strings.Join(a.ReactionConfig.ObjectTypes, ", "))
		}
		if len(a.ReactionConfig.Events) > 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "    Events:       %s\n", strings.Join(a.ReactionConfig.Events, ", "))
		}
	}
	if a.LastRunAt != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  Last Run At:    %s\n", fmtTime(*a.LastRunAt))
	}
	if a.LastRunStatus != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  Last Run Status: %s\n", *a.LastRunStatus)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "  Created At:     %s\n", fmtTime(a.CreatedAt))
	fmt.Fprintf(cmd.OutOrStdout(), "  Updated At:     %s\n", fmtTime(a.UpdatedAt))

	if len(a.Config) > 0 {
		printAgentConfig(cmd.OutOrStdout(), a.Config)
	}

	return nil
}

func runCreateAgent(cmd *cobra.Command, args []string) error {
	if agentName == "" {
		return fmt.Errorf("agent name is required. Use --name flag")
	}

	projectID, err := resolveProjectContext(cmd, agentProjectID)
	if err != nil {
		return err
	}

	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	createReq := &agents.CreateAgentRequest{
		ProjectID: projectID,
		Name:      agentName,
	}

	if agentStrategyType != "" {
		createReq.StrategyType = agentStrategyType
	}
	if agentPrompt != "" {
		createReq.Prompt = &agentPrompt
	}
	if agentCronSchedule != "" {
		createReq.CronSchedule = agentCronSchedule
	}
	if agentTriggerType != "" {
		createReq.TriggerType = agentTriggerType
	}
	if agentExecutionMode != "" {
		createReq.ExecutionMode = agentExecutionMode
	}
	if agentDescription != "" {
		createReq.Description = &agentDescription
	}
	if agentEnabled != "" {
		val := agentEnabled == "true"
		createReq.Enabled = &val
	}
	if agentReactionEvents != "" || agentReactionObjTypes != "" {
		createReq.ReactionConfig = &agents.ReactionConfig{}
		if agentReactionEvents != "" {
			createReq.ReactionConfig.Events = strings.Split(agentReactionEvents, ",")
		}
		if agentReactionObjTypes != "" {
			createReq.ReactionConfig.ObjectTypes = strings.Split(agentReactionObjTypes, ",")
		}
	}

	config, err := parseAgentConfig(agentConfig, agentConfigFile)
	if err != nil {
		return err
	}
	if config != nil {
		createReq.Config = config
	}

	result, err := c.SDK.Agents.Create(context.Background(), createReq)
	if err != nil {
		return annotateAgentConfigError("create", err, config, nil)
	}

	a := result.Data
	fmt.Fprintln(cmd.OutOrStdout(), "Agent created successfully!")
	fmt.Fprintf(cmd.OutOrStdout(), "  ID:   %s\n", a.ID)
	fmt.Fprintf(cmd.OutOrStdout(), "  Name: %s\n", a.Name)

	return nil
}

func runUpdateAgent(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	agentID, err := resolveAgentArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	updateReq := &agents.UpdateAgentRequest{}
	hasUpdate := false

	if cmd.Flags().Changed("name") {
		updateReq.Name = &agentName
		hasUpdate = true
	}
	if cmd.Flags().Changed("prompt") {
		updateReq.Prompt = &agentPrompt
		hasUpdate = true
	}
	if cmd.Flags().Changed("cron") {
		updateReq.CronSchedule = &agentCronSchedule
		hasUpdate = true
	}
	if cmd.Flags().Changed("trigger-type") {
		updateReq.TriggerType = &agentTriggerType
		hasUpdate = true
	}
	if cmd.Flags().Changed("execution-mode") {
		updateReq.ExecutionMode = &agentExecutionMode
		hasUpdate = true
	}
	if cmd.Flags().Changed("description") {
		updateReq.Description = &agentDescription
		hasUpdate = true
	}
	if cmd.Flags().Changed("enabled") {
		val := agentEnabled == "true"
		updateReq.Enabled = &val
		hasUpdate = true
	}
	var submittedConfig map[string]any
	if cmd.Flags().Changed("config") || cmd.Flags().Changed("config-file") {
		config, cfgErr := parseAgentConfig(agentConfig, agentConfigFile)
		if cfgErr != nil {
			return cfgErr
		}
		updateReq.Config = config
		submittedConfig = config
		hasUpdate = true
	}

	if !hasUpdate {
		return fmt.Errorf("no update flags specified. Use --name, --enabled, --cron, --trigger-type, --config, etc.")
	}

	result, err := c.SDK.Agents.Update(context.Background(), agentID, updateReq)
	if err != nil {
		if submittedConfig != nil {
			currentConfig, getErr := currentAgentConfig(c, agentID)
			if getErr == nil {
				return annotateAgentConfigError("update", err, submittedConfig, currentConfig)
			}
		}
		return fmt.Errorf("failed to update agent: %w", err)
	}

	a := result.Data
	fmt.Fprintln(cmd.OutOrStdout(), "Agent updated successfully!")
	fmt.Fprintf(cmd.OutOrStdout(), "  ID:      %s\n", a.ID)
	fmt.Fprintf(cmd.OutOrStdout(), "  Name:    %s\n", a.Name)
	fmt.Fprintf(cmd.OutOrStdout(), "  Enabled: %v\n", a.Enabled)

	return nil
}

// parseAgentConfig resolves the agent config object from --config or
// --config-file. A nil result with a nil error means neither flag was given.
// The top level must be a JSON object: the server stores config as a map and
// rejects anything else.
func parseAgentConfig(inline, file string) (map[string]any, error) {
	if inline != "" && file != "" {
		return nil, fmt.Errorf("--config and --config-file are mutually exclusive")
	}

	raw := inline
	source := "--config"
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("failed to read --config-file %s: %w", file, err)
		}
		raw = string(data)
		source = "--config-file " + file
	}
	if strings.TrimSpace(raw) == "" {
		if file != "" {
			return nil, fmt.Errorf("--config-file %s is empty", file)
		}
		if inline != "" {
			return nil, fmt.Errorf("--config is empty; pass a JSON object")
		}
		return nil, nil
	}

	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", source, err)
	}
	if cfg == nil {
		return nil, fmt.Errorf("%s must be a JSON object", source)
	}
	return cfg, nil
}

// currentAgentConfig fetches the stored config of an agent. Used only on the
// error path of a rejected config write, so a single extra GET is acceptable.
func currentAgentConfig(c *client.Client, agentID string) (map[string]any, error) {
	result, err := c.SDK.Agents.Get(context.Background(), agentID)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("empty response")
	}
	return result.Data.Config, nil
}

// annotateAgentConfigError adds the relevant config objects to a rejected
// config write. The server's 400 names the offending check; because an update
// replaces the whole config object, the operator also needs the current config
// to rebuild a valid replacement.
func annotateAgentConfigError(action string, cause error, submitted, current map[string]any) error {
	var b strings.Builder
	fmt.Fprintf(&b, "failed to %s agent: %v", action, cause)
	if current != nil {
		b.WriteString("\ncurrent stored config:")
		b.WriteString(indentJSON(current))
	}
	if submitted != nil {
		b.WriteString("\nsubmitted config:")
		b.WriteString(indentJSON(submitted))
	}
	if action == "update" {
		b.WriteString("\nconfig updates replace the whole object; resubmit every section you want to keep.")
	}
	return fmt.Errorf("%s", b.String())
}

func indentJSON(v any) string {
	b, err := json.MarshalIndent(v, "  ", "  ")
	if err != nil {
		return fmt.Sprintf(" %v", v)
	}
	return "\n  " + string(b)
}

// printAgentConfig renders the stored config under a Config: heading, one key
// per line. Sorting keeps output stable; each value stays on one line so
// triggerCondition and concurrency are readable.
func printAgentConfig(w io.Writer, cfg map[string]any) {
	_, _ = fmt.Fprintln(w, "  Config:")
	keys := make([]string, 0, len(cfg))
	for k := range cfg {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val, err := json.Marshal(cfg[k])
		if err != nil {
			_, _ = fmt.Fprintf(w, "    %s: %v\n", k, cfg[k])
			continue
		}
		_, _ = fmt.Fprintf(w, "    %s: %s\n", k, val)
	}
}

// registerAgentConfigFlags binds the agent config flags. The local --config
// shadows the global --config (CLI config file) on these subcommands;
// configFilePath() reads the config file path from the root persistent flag so
// discovery still works.
func registerAgentConfigFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&agentConfig, "config", "", "Agent config JSON object (triggerCondition, concurrency, ...); REPLACES the stored config on update")
	cmd.Flags().StringVar(&agentConfigFile, "config-file", "", "Path to an agent config JSON object; REPLACES the stored config on update")
	// Mark the local flag so configFilePath() keeps reading the global --config
	// (CLI config file) instead of treating this JSON as a path.
	if f := cmd.Flags().Lookup("config"); f != nil {
		if f.Annotations == nil {
			f.Annotations = map[string][]string{}
		}
		f.Annotations["memory_agent_config"] = []string{"true"}
	}
}

func runDeleteAgent(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	agentID, err := resolveAgentArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	err = c.SDK.Agents.Delete(context.Background(), agentID)
	if err != nil {
		return fmt.Errorf("failed to delete agent: %w", err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Agent %s deleted successfully.\n", agentID)
	return nil
}

func runTriggerAgent(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	agentID, err := resolveAgentArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	// Parse --env KEY=VALUE flags into a map
	var envVars map[string]string
	if len(triggerEnvVarsFlag) > 0 {
		envVars = make(map[string]string, len(triggerEnvVarsFlag))
		for _, kv := range triggerEnvVarsFlag {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 || parts[0] == "" {
				return fmt.Errorf("invalid --env value %q: expected KEY=VALUE format", kv)
			}
			envVars[parts[0]] = parts[1]
		}
	}

	var result *agents.TriggerResponse
	if triggerInputFlag != "" || triggerModelFlag != "" || len(envVars) > 0 {
		result, err = c.SDK.Agents.TriggerWithInput(context.Background(), agentID, agents.TriggerRequest{
			Input:   triggerInputFlag,
			Model:   triggerModelFlag,
			EnvVars: envVars,
		})
	} else {
		result, err = c.SDK.Agents.Trigger(context.Background(), agentID)
	}
	if err != nil {
		return fmt.Errorf("failed to trigger agent: %w", err)
	}

	if result.Success {
		fmt.Fprintln(cmd.OutOrStdout(), "Agent triggered successfully!")
		if result.Message != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", *result.Message)
		}
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), "Agent trigger failed.")
		if result.Error != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "  Error: %s\n", *result.Error)
		}
	}

	return nil
}

func runGetAgentRuns(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	agentID, err := resolveAgentArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	// Fetch agent name for a helpful header (best effort).
	agentLabel := agentID
	if a, err := c.SDK.Agents.Get(context.Background(), agentID); err == nil && a != nil {
		agentLabel = fmt.Sprintf("%s (%s)", a.Data.Name, agentID)
	}

	// Resolve project ID so we can both call GetRuns and fetch token usage per run.
	// Try --project flag first, then fall back to looking it up from the run IDs.
	projectID, _ := resolveProjectContext(cmd, agentProjectID)
	if projectID == "" {
		// Best-effort: derive project from the agent via the admin endpoint.
		projectID, _ = fetchProjectIDFromRunID(cmd, agentID)
	}
	if projectID != "" {
		c.SDK.Agents.SetContext("", projectID)
	}

	result, err := c.SDK.Agents.GetRuns(context.Background(), agentID, agentRunsLimit)
	if err != nil {
		return fmt.Errorf("failed to get agent runs: %w", err)
	}

	if len(result.Data) == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "No runs found for agent %s.\n", agentLabel)
		return nil
	}

	// Concurrently fetch token usage for each run (best effort).
	type usageResult struct {
		idx   int
		usage *runTokenUsage
	}
	usageCh := make(chan usageResult, len(result.Data))
	if projectID != "" {
		var wg sync.WaitGroup
		for i, r := range result.Data {
			wg.Add(1)
			go func(idx int, runID string) {
				defer wg.Done()
				info := fetchRunInfo(cmd, projectID, runID)
				if info != nil {
					usageCh <- usageResult{idx: idx, usage: info.Usage}
				} else {
					usageCh <- usageResult{idx: idx, usage: nil}
				}
			}(i, r.ID)
		}
		wg.Wait()
	}
	close(usageCh)

	usageByIdx := make(map[int]*runTokenUsage, len(result.Data))
	for ur := range usageCh {
		usageByIdx[ur.idx] = ur.usage
	}

	if runsAgentJSONOutput {
		type runOut struct {
			ID           string         `json:"id"`
			Status       string         `json:"status"`
			StartedAt    string         `json:"startedAt"`
			CompletedAt  string         `json:"completedAt,omitempty"`
			DurationMs   *int64         `json:"durationMs,omitempty"`
			TraceID      string         `json:"traceId,omitempty"`
			ErrorMessage string         `json:"errorMessage,omitempty"`
			SkipReason   string         `json:"skipReason,omitempty"`
			TokenUsage   *runTokenUsage `json:"tokenUsage,omitempty"`
		}
		out := make([]runOut, len(result.Data))
		for i, r := range result.Data {
			ro := runOut{
				ID:        r.ID,
				Status:    r.Status,
				StartedAt: r.StartedAt.Format(time.RFC3339),
			}
			if r.CompletedAt != nil {
				ro.CompletedAt = r.CompletedAt.Format(time.RFC3339)
			}
			if r.DurationMs != nil {
				ms := int64(*r.DurationMs)
				ro.DurationMs = &ms
			}
			if r.TraceID != nil {
				ro.TraceID = *r.TraceID
			}
			if r.ErrorMessage != nil {
				ro.ErrorMessage = *r.ErrorMessage
			}
			if r.SkipReason != nil {
				ro.SkipReason = *r.SkipReason
			}
			ro.TokenUsage = usageByIdx[i]
			out[i] = ro
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Runs for agent: %s\n\n", agentLabel)
	for i, r := range result.Data {
		fmt.Fprintf(cmd.OutOrStdout(), "%d. Run %s\n", i+1, r.ID)
		fmt.Fprintf(cmd.OutOrStdout(), "   Status:    %s\n", r.Status)
		fmt.Fprintf(cmd.OutOrStdout(), "   Started:   %s\n", fmtTime(r.StartedAt))
		if r.CompletedAt != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "   Completed: %s\n", fmtTimePTime(r.CompletedAt))
		}
		if r.DurationMs != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "   Duration:  %dms\n", *r.DurationMs)
		}
		if u := usageByIdx[i]; u != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "   Tokens:    %d in / %d out\n", u.TotalInputTokens, u.TotalOutputTokens)
			fmt.Fprintf(cmd.OutOrStdout(), "   Cost:      $%.6f\n", u.EstimatedCostUSD)
		}
		if r.TraceID != nil && *r.TraceID != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "   Trace:     %s\n", *r.TraceID)
		}
		if r.RootRunID != nil && *r.RootRunID != "" && *r.RootRunID != r.ID {
			fmt.Fprintf(cmd.OutOrStdout(), "   Root Run:  %s\n", *r.RootRunID)
		}
		if r.ErrorMessage != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "   Error:     %s\n", *r.ErrorMessage)
		}
		if r.SkipReason != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "   Skipped:   %s\n", *r.SkipReason)
		}
		fmt.Fprintln(cmd.OutOrStdout())
	}

	return nil
}

func runGetRunByID(cmd *cobra.Command, args []string) error {
	runID := args[0]

	c, clientErr := getClient(cmd)
	if clientErr != nil {
		return clientErr
	}

	// Use the global endpoint — run IDs are globally unique UUIDs, no project needed.
	result, runErr := c.SDK.Agents.GetRunByID(context.Background(), runID)
	if runErr != nil {
		return fmt.Errorf("failed to get run: %w", runErr)
	}

	r := result.Data

	// AgentName is now returned by the server in the global run response.
	// Fall back to the ID if the server is older and doesn't populate it.
	agentDisplayName := r.AgentID
	if r.AgentName != "" {
		agentDisplayName = fmt.Sprintf("%s (%s)", r.AgentName, r.AgentID)
	}

	// Consolidate token usage from the run's TokenUsage field (populated by GetRunByID).
	var usage *runTokenUsage
	if r.TokenUsage != nil {
		usage = &runTokenUsage{
			TotalInputTokens:  r.TokenUsage.TotalInputTokens,
			TotalOutputTokens: r.TokenUsage.TotalOutputTokens,
			EstimatedCostUSD:  r.TokenUsage.EstimatedCostUSD,
		}
	}

	if getRunJSONOutput {
		type jsonOut struct {
			ID           string         `json:"id"`
			AgentID      string         `json:"agentId"`
			AgentName    string         `json:"agentName,omitempty"`
			Status       string         `json:"status"`
			StartedAt    string         `json:"startedAt"`
			CompletedAt  string         `json:"completedAt,omitempty"`
			DurationMs   *int64         `json:"durationMs,omitempty"`
			TokenUsage   *runTokenUsage `json:"tokenUsage,omitempty"`
			TraceID      string         `json:"traceId,omitempty"`
			RootRunID    string         `json:"rootRunId,omitempty"`
			ErrorMessage string         `json:"errorMessage,omitempty"`
			SkipReason   string         `json:"skipReason,omitempty"`
		}
		out := jsonOut{
			ID:        r.ID,
			AgentID:   r.AgentID,
			AgentName: r.AgentName,
			Status:    r.Status,
			StartedAt: r.StartedAt.Format(time.RFC3339),
		}
		if r.CompletedAt != nil {
			out.CompletedAt = r.CompletedAt.Format(time.RFC3339)
		}
		if r.DurationMs != nil {
			ms := int64(*r.DurationMs)
			out.DurationMs = &ms
		}
		if usage != nil {
			out.TokenUsage = usage
		}
		if r.TraceID != nil {
			out.TraceID = *r.TraceID
		}
		if r.RootRunID != nil && *r.RootRunID != r.ID {
			out.RootRunID = *r.RootRunID
		}
		if r.ErrorMessage != nil {
			out.ErrorMessage = *r.ErrorMessage
		}
		if r.SkipReason != nil {
			out.SkipReason = *r.SkipReason
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Run: %s\n", r.ID)
	fmt.Fprintf(cmd.OutOrStdout(), "  Agent:     %s\n", agentDisplayName)
	fmt.Fprintf(cmd.OutOrStdout(), "  Status:    %s\n", r.Status)
	fmt.Fprintf(cmd.OutOrStdout(), "  Started:   %s\n", fmtTime(r.StartedAt))
	if r.CompletedAt != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  Completed: %s\n", fmtTimePTime(r.CompletedAt))
	}
	if r.DurationMs != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  Duration:  %dms\n", *r.DurationMs)
	}
	if usage != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  Tokens:    %d in / %d out\n", usage.TotalInputTokens, usage.TotalOutputTokens)
		fmt.Fprintf(cmd.OutOrStdout(), "  Cost:      $%.6f\n", usage.EstimatedCostUSD)
	}
	if r.TraceID != nil && *r.TraceID != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "  Trace:     %s\n", *r.TraceID)
	}
	if r.RootRunID != nil && *r.RootRunID != "" && *r.RootRunID != r.ID {
		fmt.Fprintf(cmd.OutOrStdout(), "  Root Run:  %s\n", *r.RootRunID)
	}
	if r.ErrorMessage != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  Error:     %s\n", *r.ErrorMessage)
	}
	if r.SkipReason != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "  Skipped:   %s\n", *r.SkipReason)
	}

	return nil
}

var questionsCmd = &cobra.Command{
	Use:   "questions",
	Short: "Manage agent questions",
	Long:  "Commands for listing and responding to agent questions",
}

var listQuestionsCmd = &cobra.Command{
	Use:   "list [run-id]",
	Short: "List questions for a run",
	Long: `List all questions asked by the agent during a specific run.

Outputs the full question list as indented JSON, including each question's ID,
status, prompt text, and response (if already answered).`,
	Args: cobra.ExactArgs(1),
	RunE: runListQuestions,
}

var listProjectQuestionsCmd = &cobra.Command{
	Use:   "list-project",
	Short: "List questions for a project",
	Long: `List all agent questions for the current project.

Outputs the full question list as indented JSON. Use --status to filter by
question status (e.g. pending, answered).`,
	RunE: runListProjectQuestions,
}

var respondToQuestionCmd = &cobra.Command{
	Use:   "respond [question-id] [response]",
	Short: "Respond to a question",
	Long: `Respond to a pending agent question and resume the paused agent run.

Sends the response text as the answer to the specified question. Outputs the
updated question record as indented JSON on success.`,
	Args: cobra.ExactArgs(2),
	RunE: runRespondToQuestion,
}

// Flags for questions
var (
	questionStatus string
)

// --- Webhook Hooks Commands ---

var hooksCmd = &cobra.Command{
	Use:   "hooks",
	Short: "Manage agent webhook hooks",
	Long:  "Commands for managing webhook hooks on agents (create, list, delete)",
}

var listHooksCmd = &cobra.Command{
	Use:   "list [agent-id]",
	Short: "List webhook hooks",
	Long: `List all webhook hooks configured for an agent.

Prints a numbered list with each hook's Label, ID, Enabled status, Rate Limit
configuration (requests/minute and burst size, if set), and Created timestamp.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runListHooks,
}

var createHookCmd = &cobra.Command{
	Use:   "create [agent-id]",
	Short: "Create a webhook hook",
	Long: `Create a new webhook hook for an agent. The plaintext token is only shown once.

Examples:
  memory agents hooks create <agent-id> --label "CI/CD Pipeline"
  memory agents hooks create <agent-id> --label "Staging" --rate-limit 30 --burst-size 5`,
	Args: cobra.MaximumNArgs(1),
	RunE: runCreateHook,
}

var deleteHookCmd = &cobra.Command{
	Use:   "delete [agent-id] [hook-id]",
	Short: "Delete a webhook hook",
	Long:  "Delete a webhook hook from an agent",
	Args:  cobra.ExactArgs(2),
	RunE:  runDeleteHook,
}

// Flags for hooks
var (
	hookLabel     string
	hookRateLimit int
	hookBurstSize int
)

func runListHooks(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	agentID, err := resolveAgentArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	result, err := c.SDK.Agents.ListWebhookHooks(context.Background(), agentID)
	if err != nil {
		return fmt.Errorf("failed to list webhook hooks: %w", err)
	}

	hooks := result.Data
	if len(hooks) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No webhook hooks found for this agent.")
		return nil
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Found %d webhook hook(s):\n\n", len(hooks))
	for i, h := range hooks {
		fmt.Fprintf(cmd.OutOrStdout(), "%d. %s\n", i+1, h.Label)
		fmt.Fprintf(cmd.OutOrStdout(), "   ID:        %s\n", h.ID)
		fmt.Fprintf(cmd.OutOrStdout(), "   Enabled:   %v\n", h.Enabled)
		if h.RateLimitConfig != nil {
			fmt.Fprintf(cmd.OutOrStdout(), "   Rate Limit: %d req/min (burst: %d)\n", h.RateLimitConfig.RequestsPerMinute, h.RateLimitConfig.BurstSize)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "   Created:   %s\n", fmtTime(h.CreatedAt))
		fmt.Fprintln(cmd.OutOrStdout())
	}

	return nil
}

func runCreateHook(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	agentID, err := resolveAgentArgOrPick(cmd, c, args)
	if err != nil {
		return err
	}

	if hookLabel == "" {
		return fmt.Errorf("hook label is required. Use --label flag")
	}

	createReq := &agents.CreateWebhookHookRequest{
		Label: hookLabel,
	}

	if hookRateLimit > 0 || hookBurstSize > 0 {
		createReq.RateLimitConfig = &agents.RateLimitConfig{
			RequestsPerMinute: hookRateLimit,
			BurstSize:         hookBurstSize,
		}
	}

	result, err := c.SDK.Agents.CreateWebhookHook(context.Background(), agentID, createReq)
	if err != nil {
		return fmt.Errorf("failed to create webhook hook: %w", err)
	}

	h := result.Data
	fmt.Fprintln(cmd.OutOrStdout(), "Webhook hook created successfully!")
	fmt.Fprintf(cmd.OutOrStdout(), "  ID:    %s\n", h.ID)
	fmt.Fprintf(cmd.OutOrStdout(), "  Label: %s\n", h.Label)
	if h.Token != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "\n  Token: %s\n", *h.Token)
		fmt.Fprintln(cmd.OutOrStdout(), "\n  WARNING: Save this token now. It will not be shown again.")
	}

	return nil
}

func runDeleteHook(cmd *cobra.Command, args []string) error {
	agentID := args[0]
	hookID := args[1]

	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	err = c.SDK.Agents.DeleteWebhookHook(context.Background(), agentID, hookID)
	if err != nil {
		return fmt.Errorf("failed to delete webhook hook: %w", err)
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Webhook hook %s deleted successfully.\n", hookID)
	return nil
}

func runListQuestions(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	runID := args[0]
	projectID, err := resolveProjectContext(cmd, agentProjectID)
	if err != nil {
		return fmt.Errorf("failed to resolve project ID: %w", err)
	}

	result, err := c.SDK.Agents.GetRunQuestions(context.Background(), projectID, runID)
	if err != nil {
		return fmt.Errorf("failed to list questions: %w", err)
	}

	s, err := internalui.FormatJSON(result, noColor)
	if err != nil {
		return fmt.Errorf("failed to marshal response: %w", err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), s)
	return nil
}

func runListProjectQuestions(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	projectID, err := resolveProjectContext(cmd, agentProjectID)
	if err != nil {
		return fmt.Errorf("failed to resolve project ID: %w", err)
	}

	result, err := c.SDK.Agents.ListProjectQuestions(context.Background(), projectID, questionStatus)
	if err != nil {
		return fmt.Errorf("failed to list project questions: %w", err)
	}

	s, err := internalui.FormatJSON(result, noColor)
	if err != nil {
		return fmt.Errorf("failed to marshal response: %w", err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), s)
	return nil
}

func runRespondToQuestion(cmd *cobra.Command, args []string) error {
	c, err := getClient(cmd)
	if err != nil {
		return err
	}

	questionID := args[0]
	response := args[1]

	projectID, err := resolveProjectContext(cmd, agentProjectID)
	if err != nil {
		return fmt.Errorf("failed to resolve project ID: %w", err)
	}

	req := &agents.RespondToQuestionRequest{
		Response: response,
	}

	result, err := c.SDK.Agents.RespondToQuestion(context.Background(), projectID, questionID, req)
	if err != nil {
		return fmt.Errorf("failed to respond to question: %w", err)
	}

	s, err := internalui.FormatJSON(result, noColor)
	if err != nil {
		return fmt.Errorf("failed to marshal response: %w", err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), s)
	return nil
}

func init() {
	// Persistent flags for all agent subcommands
	agentsCmd.PersistentFlags().StringVar(&agentProjectID, "project", "", "Project name or ID (auto-detected from config/env if not specified)")

	// Create agent flags
	createAgentCmd.Flags().StringVar(&agentName, "name", "", "Agent name (required)")
	createAgentCmd.Flags().StringVar(&agentStrategyType, "strategy-type", "", "Strategy type (e.g., graph_object_processor)")
	createAgentCmd.Flags().StringVar(&agentPrompt, "prompt", "", "Agent prompt")
	createAgentCmd.Flags().StringVar(&agentCronSchedule, "cron", "", "Cron schedule (standard 5-field, e.g. '0 2 * * *')")
	createAgentCmd.Flags().StringVar(&agentEnabled, "enabled", "", "Enable agent (true/false)")
	createAgentCmd.Flags().StringVar(&agentTriggerType, "trigger-type", "", "Trigger type (manual, schedule, reaction, webhook)")
	createAgentCmd.Flags().StringVar(&agentExecutionMode, "execution-mode", "", "Execution mode")
	createAgentCmd.Flags().StringVar(&agentDescription, "description", "", "Agent description")
	createAgentCmd.Flags().StringVar(&agentReactionEvents, "reaction-events", "", "Comma-separated reaction event types (e.g., created,updated)")
	createAgentCmd.Flags().StringVar(&agentReactionObjTypes, "reaction-object-types", "", "Comma-separated reaction object types (e.g., document,chunk)")
	registerAgentConfigFlags(createAgentCmd)
	_ = createAgentCmd.MarkFlagRequired("name")

	// Update agent flags
	updateAgentCmd.Flags().StringVar(&agentName, "name", "", "New agent name")
	updateAgentCmd.Flags().StringVar(&agentPrompt, "prompt", "", "New agent prompt")
	updateAgentCmd.Flags().StringVar(&agentCronSchedule, "cron", "", "New cron schedule")
	updateAgentCmd.Flags().StringVar(&agentEnabled, "enabled", "", "Enable/disable (true/false)")
	updateAgentCmd.Flags().StringVar(&agentTriggerType, "trigger-type", "", "New trigger type")
	updateAgentCmd.Flags().StringVar(&agentExecutionMode, "execution-mode", "", "New execution mode")
	updateAgentCmd.Flags().StringVar(&agentDescription, "description", "", "New description")
	registerAgentConfigFlags(updateAgentCmd)

	// List pagination flags
	listAgentsCmd.Flags().IntVar(&agentListLimit, "limit", 0, "Maximum number of agents to show (0 = all)")
	listAgentsCmd.Flags().IntVar(&agentListPage, "page", 1, "Page number (1-based, used with --limit)")

	// Runs limit flag
	runsAgentCmd.Flags().IntVar(&agentRunsLimit, "limit", 10, "Maximum number of runs to return")

	// get-run flags
	getRunCmd.Flags().BoolVar(&getRunJSONOutput, "json", false, "Output result as JSON")

	listAgentsCmd.Flags().BoolVar(&listAgentsJSONOutput, "json", false, "Output as JSON")
	getAgentCmd.Flags().BoolVar(&getAgentJSONOutput, "json", false, "Output as JSON")
	runsAgentCmd.Flags().BoolVar(&runsAgentJSONOutput, "json", false, "Output as JSON")

	// Questions flags
	listProjectQuestionsCmd.Flags().StringVar(&questionStatus, "status", "", "Filter by status (pending, answered, cancelled, expired)")

	// Register questions subcommands
	questionsCmd.AddCommand(listQuestionsCmd)
	questionsCmd.AddCommand(listProjectQuestionsCmd)
	questionsCmd.AddCommand(respondToQuestionCmd)

	// Webhook hooks flags
	createHookCmd.Flags().StringVar(&hookLabel, "label", "", "Hook label (required)")
	createHookCmd.Flags().IntVar(&hookRateLimit, "rate-limit", 0, "Rate limit in requests per minute (0 = server default)")
	createHookCmd.Flags().IntVar(&hookBurstSize, "burst-size", 0, "Burst size for rate limiting (0 = server default)")
	_ = createHookCmd.MarkFlagRequired("label")

	// Register hooks subcommands
	hooksCmd.AddCommand(listHooksCmd, createHookCmd, deleteHookCmd)

	// Register subcommands
	agentsCmd.AddCommand(listAgentsCmd)
	agentsCmd.AddCommand(getAgentCmd)
	agentsCmd.AddCommand(createAgentCmd)
	agentsCmd.AddCommand(updateAgentCmd)
	agentsCmd.AddCommand(deleteAgentCmd)

	triggerAgentCmd.Flags().StringVar(&triggerInputFlag, "input", "", "Initial message to pass to the agent at trigger time")
	triggerAgentCmd.Flags().StringVar(&triggerModelFlag, "model", "", "Override the model for this single run (e.g. claude-sonnet-4.7)")
	triggerAgentCmd.Flags().StringArrayVar(&triggerEnvVarsFlag, "env", nil, "Environment variable to inject into sandbox (KEY=VALUE, repeatable)")
	agentsCmd.AddCommand(triggerAgentCmd)

	agentsCmd.AddCommand(runsAgentCmd)
	agentsCmd.AddCommand(getRunCmd)
	agentsCmd.AddCommand(questionsCmd)
	agentsCmd.AddCommand(hooksCmd)
	rootCmd.AddCommand(agentsCmd)
}

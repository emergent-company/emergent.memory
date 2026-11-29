package cmd

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/acp"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/a2a"
	"github.com/spf13/cobra"
)

var acpAgent string

// acpCmd runs the CLI as an Agent Client Protocol (ACP) v1 agent over stdio.
// ACP clients (Paseo, Claude Code, Gemini CLI, …) spawn `memory acp` and speak
// newline-delimited JSON-RPC 2.0 on stdin/stdout; every prompt is forwarded to
// the configured Memory agent via A2A.
var acpCmd = &cobra.Command{
	Use:   "acp",
	Short: "Run as an ACP (Agent Client Protocol) agent over stdio",
	Long: `Run as an Agent Client Protocol v1 agent over stdio, bridging ACP clients
(Paseo, Claude Code, Gemini CLI, and others) to a Memory agent.

Select the Memory agent to front with --agent <skill-id> (the RFC 1123 slug
shown by 'memory a2a discover') or the MEMORY_AGENT environment variable.
Connection, auth, and project are read from the standard CLI config
(MEMORY_SERVER_URL / MEMORY_PROJECT_TOKEN) — set them as env vars so a
spawning ACP client can inject them.

Only ACP JSON-RPC messages are written to stdout; diagnostics go to stderr.`,
	GroupID: "ai",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		skill := acpAgent
		if skill == "" {
			skill = os.Getenv("MEMORY_AGENT")
		}
		if skill == "" {
			return fmt.Errorf("no Memory agent selected: pass --agent <skill-id> or set MEMORY_AGENT")
		}

		client, err := getA2AClient(cmd)
		if err != nil {
			return err
		}

		modes := discoverModes(cmd.Context(), client)
		agent := acp.NewAgent(client, skill, Version, modes)
		return acp.Run(cmd.Context(), os.Stdin, os.Stdout, os.Stderr, agent)
	},
}

// discoverModes fetches the extended AgentCard and derives the selectable
// modes. A failed or empty card yields nil, which the agent degrades to a single
// default mode — the ACP bridge still works, just without a mode selector.
//
// Each skill is one mode (the agent in its default build profile), and every
// profile the skill advertises adds one more ("<skill>-<profile>"). The composed
// id is only a picker label: the message still carries skillId plus profile, so
// a definition genuinely named "coding-plan" is addressed by its own skill id
// and can never be shadowed by the pairing.
func discoverModes(ctx context.Context, client *a2a.Client) []acp.Mode {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	card, err := client.ExtendedAgentCard(ctx)
	if err != nil || card == nil {
		return nil
	}
	modes := make([]acp.Mode, 0, len(card.Skills))
	// seen guards the composed ids: an agent and a profile can compose to an id
	// another skill already owns, and a duplicate mode id would make the picker
	// ambiguous. First one wins (skills before their profiles, card order).
	seen := make(map[string]bool, len(card.Skills))
	add := func(m acp.Mode) {
		if m.ID == "" || seen[m.ID] {
			return
		}
		seen[m.ID] = true
		modes = append(modes, m)
	}
	for _, s := range card.Skills {
		if s.ID == "" {
			continue
		}
		add(acp.Mode{ID: s.ID, Name: s.Name, Description: s.Description, Skill: s.ID})
	}
	for _, s := range card.Skills {
		if s.ID == "" {
			continue
		}
		for _, p := range s.Profiles() {
			label := p.Label
			if label == "" {
				label = p.ID
			}
			add(acp.Mode{
				ID:          s.ID + "-" + p.ID,
				Name:        s.Name + " · " + label,
				Description: p.Description,
				Skill:       s.ID,
				Profile:     p.ID,
			})
		}
	}
	return modes
}

func init() {
	acpCmd.Flags().StringVar(&acpAgent, "agent", "", "Memory agent skill id to front (default: $MEMORY_AGENT)")
	rootCmd.AddCommand(acpCmd)
}

// Command gen-agent-skills-index regenerates the public agent-skills discovery
// artifacts from the built-in skill catalog:
//
//   - apps/server/domain/skills/agent_skills/ — the v0.2.0 discovery index
//     served at /.well-known/agent-skills/index.json, plus the SKILL.md (or
//     tar.gz) artifact it points at; and
//   - .claude-plugin/marketplace.json — the Claude Code marketplace whose
//     plugin entry lists the same built-in skill directories.
//
// Both come from one snapshot of apps/cli/internal/skillsfs/skills, so they
// cannot disagree about which skills ship. The committed copies are build
// artifacts: run
//
//	go run ./cmd/gen-agent-skills-index
//
// from apps/server (or `task skills:index` from the repo root) after editing a
// built-in skill.
//
// The -check flag verifies the committed artifacts without writing and is what
// scripts/preflight/cli-skill-pin.sh runs, so a stale copy fails the required
// `ci` job instead of publishing an index that names the wrong skills.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/emergent-company/emergent.memory/pkg/agentskills"
)

const (
	defaultSkillDir    = "apps/cli/internal/skillsfs/skills"
	defaultOutDir      = "apps/server/domain/skills/agent_skills"
	defaultMarketplace = agentskills.MarketplaceFileName
	defaultOwnerName   = "Emergent Company"
	defaultOwnerURL    = "https://github.com/emergent-company"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the generator and returns a process exit code. The streams are
// injected so tests can exercise the CLI end to end.
func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("gen-agent-skills-index", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var (
		root        = flags.String("root", ".", "repository root")
		skillDir    = flags.String("skills", defaultSkillDir, "built-in skill catalog, relative to -root")
		outDir      = flags.String("out", defaultOutDir, "discovery artifact directory, relative to -root")
		marketplace = flags.String("marketplace", defaultMarketplace, "Claude Code marketplace path, relative to -root")
		ownerName   = flags.String("owner-name", defaultOwnerName, "marketplace owner name")
		ownerURL    = flags.String("owner-url", defaultOwnerURL, "marketplace owner URL")
		check       = flags.Bool("check", false, "verify the committed artifacts without writing")
	)
	if err := flags.Parse(args); err != nil {
		return 2
	}

	snapshot, err := agentskills.Build(os.DirFS(*root), filepath.ToSlash(*skillDir))
	if err != nil {
		fmt.Fprintf(stderr, "gen-agent-skills-index: %v\n", err)
		return 1
	}
	marketplaceJSON, err := agentskills.BuildMarketplace(snapshot.Index, filepath.ToSlash(*skillDir), *ownerName, *ownerURL)
	if err != nil {
		fmt.Fprintf(stderr, "gen-agent-skills-index: %v\n", err)
		return 1
	}

	if *check {
		if err := agentskills.Verify(snapshot, os.DirFS(*root), filepath.ToSlash(*outDir)); err != nil {
			fmt.Fprintf(stderr, "gen-agent-skills-index: %s: %v\n", *outDir, err)
			return 1
		}
		committed, err := os.ReadFile(filepath.Join(*root, *marketplace))
		if err != nil {
			fmt.Fprintf(stderr, "gen-agent-skills-index: %s is missing or unreadable (%v); regenerate it\n", *marketplace, err)
			return 1
		}
		if !bytes.Equal(committed, marketplaceJSON) {
			fmt.Fprintf(stderr, "gen-agent-skills-index: %s is out of date; regenerate it\n", *marketplace)
			return 1
		}
		fmt.Fprintf(stdout, "gen-agent-skills-index: OK (%d skills)\n", len(snapshot.Index.Skills))
		return 0
	}

	if err := writeSnapshot(snapshot, filepath.Join(*root, *outDir)); err != nil {
		fmt.Fprintf(stderr, "gen-agent-skills-index: %v\n", err)
		return 1
	}
	marketplacePath := filepath.Join(*root, *marketplace)
	if err := os.MkdirAll(filepath.Dir(marketplacePath), 0o755); err != nil {
		fmt.Fprintf(stderr, "gen-agent-skills-index: creating %s: %v\n", filepath.Dir(*marketplace), err)
		return 1
	}
	if err := os.WriteFile(marketplacePath, marketplaceJSON, 0o644); err != nil {
		fmt.Fprintf(stderr, "gen-agent-skills-index: writing %s: %v\n", *marketplace, err)
		return 1
	}

	fmt.Fprintf(stdout, "gen-agent-skills-index: wrote %d skills to %s and %s\n",
		len(snapshot.Index.Skills), *outDir, *marketplace)
	return 0
}

// writeSnapshot replaces dir with the snapshot's files. Removing the directory
// first is what makes a skill deleted from the catalog disappear from the
// served artifacts instead of lingering as an unreferenced copy.
func writeSnapshot(snapshot *agentskills.Snapshot, dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clearing %s: %w", dir, err)
	}
	for name, data := range snapshot.Files {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("creating directory for %s: %w", name, err)
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
	}
	return nil
}

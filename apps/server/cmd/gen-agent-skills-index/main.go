// Command gen-agent-skills-index regenerates the public agent-skills discovery
// artifacts from the built-in skill catalog:
//
//   - apps/server/domain/skills/agent_skills/index.json — the v0.2.0 discovery
//     index served at /.well-known/agent-skills/index.json; and
//   - .claude-plugin/marketplace.json — the Claude Code marketplace whose
//     plugin entry lists the same built-in skill directories.
//
// Both come from one snapshot of skillbundle/catalog.Builtin, so they cannot
// disagree about which skills ship. The skill bodies are not copied into the
// server tree: the server serves each entry's artifact from that same embedded
// catalog, so a 200 KB skill document is committed once, not twice (a duplicate
// that size is not reviewable through GitHub's diff API — product #1821).
//
// The committed index and marketplace are build artifacts: run
//
//	go run ./cmd/gen-agent-skills-index
//
// from apps/server (or `task skills:index` from the repo root) after editing a
// built-in skill.
//
// The -check flag verifies the committed artifacts without writing and is what
// scripts/preflight/cli-skill-pin.sh runs, so a stale index fails the required
// `ci` job instead of publishing an index that names the wrong content.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
	"github.com/emergent-company/emergent.memory/pkg/agentskills"
)

const (
	// defaultSkillsRoot is the repository-relative directory the marketplace
	// points at. It is also the location a human edits a built-in skill in; the
	// index is built from the catalog's embedded copy of that same directory.
	defaultSkillsRoot  = "apps/server/pkg/skillbundle/catalog/builtin"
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
	return runWithCatalog(args, stdout, stderr, catalog.Builtin())
}

// runWithCatalog is run against an injected catalog snapshot, so a test does
// not have to edit the real embedded skills.
func runWithCatalog(args []string, stdout, stderr io.Writer, catalogFS fs.FS) int {
	flags := flag.NewFlagSet("gen-agent-skills-index", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var (
		root        = flags.String("root", ".", "repository root")
		skillsRoot  = flags.String("skills-root", defaultSkillsRoot, "built-in skill directory the marketplace points at, relative to -root")
		outDir      = flags.String("out", defaultOutDir, "discovery index directory, relative to -root")
		marketplace = flags.String("marketplace", defaultMarketplace, "Claude Code marketplace path, relative to -root")
		ownerName   = flags.String("owner-name", defaultOwnerName, "marketplace owner name")
		ownerURL    = flags.String("owner-url", defaultOwnerURL, "marketplace owner URL")
		check       = flags.Bool("check", false, "verify the committed artifacts without writing")
	)
	if err := flags.Parse(args); err != nil {
		return 2
	}

	// Build from the embedded catalog, not from -root: the bytes the index
	// digests are exactly the bytes the server serves.
	snapshot, err := agentskills.Build(catalogFS, ".")
	if err != nil {
		fmt.Fprintf(stderr, "gen-agent-skills-index: %v\n", err)
		return 1
	}
	marketplaceJSON, err := agentskills.BuildMarketplace(snapshot.Index, filepath.ToSlash(*skillsRoot), *ownerName, *ownerURL)
	if err != nil {
		fmt.Fprintf(stderr, "gen-agent-skills-index: %v\n", err)
		return 1
	}

	if *check {
		if err := agentskills.VerifyIndex(snapshot, os.DirFS(*root), filepath.ToSlash(*outDir)); err != nil {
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

	if err := writeIndex(snapshot, filepath.Join(*root, *outDir)); err != nil {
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

// writeIndex replaces dir with just the generated index. Removing the directory
// first is deliberate: an older build committed a copy of every skill body
// beside the index, and a regeneration must leave that copy gone rather than
// keep serving (and committing) a stale duplicate.
func writeIndex(snapshot *agentskills.Snapshot, dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clearing %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	data, ok := snapshot.Files[agentskills.IndexFile]
	if !ok {
		return fmt.Errorf("snapshot has no %s", agentskills.IndexFile)
	}
	if err := os.WriteFile(filepath.Join(dir, agentskills.IndexFile), data, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", agentskills.IndexFile, err)
	}
	return nil
}

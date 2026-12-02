// Package agentskills builds the two public discovery artifacts for the
// built-in skill catalog:
//
//   - the agentskills.io discovery index (v0.2.0), served at
//     /.well-known/agent-skills/index.json so `npx skills add <host>` can read
//     it; and
//   - the Claude Code plugin marketplace (.claude-plugin/marketplace.json),
//     whose plugin entry points at the built-in skill directories.
//
// Both are produced from one snapshot of the catalog, so they can never
// disagree about which skills ship in a release. They are build artifacts, not
// hand-maintained files: cmd/gen-agent-skills-index writes them and
// scripts/preflight/cli-skill-pin.sh fails when the committed copies drift.
//
// Only the index and the marketplace are committed. The skill bodies are not
// copied into the server tree: the server serves them from the same embedded
// catalog the CLI installs (skillbundle/catalog.Builtin), so a 200 KB skill
// document is never committed a second time — a duplicated copy of that size is
// not reviewable through GitHub's diff API (product #1821).
package agentskills

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
)

const (
	// DiscoverySchemaURL is the v0.2.0 discovery index schema. Its presence is
	// what makes a `skills` client read artifact entries (name/type/url/digest)
	// instead of the legacy directory listing.
	DiscoverySchemaURL = "https://schemas.agentskills.io/discovery/0.2.0/schema.json"

	// IndexFile is the index's name inside the well-known directory.
	IndexFile = "index.json"

	// SkillFileName is the body file of every skill directory.
	SkillFileName = skillbundle.SkillDirFile

	// ArtifactTypeSkillMD marks an entry whose artifact is a single SKILL.md.
	ArtifactTypeSkillMD = "skill-md"
	// ArtifactTypeArchive marks an entry whose artifact is a tar.gz holding
	// SKILL.md and the skill's supporting files.
	ArtifactTypeArchive = "archive"

	// MarketplaceFileName is the repository-relative path of the Claude Code
	// marketplace, used in generator drift messages.
	MarketplaceFileName = ".claude-plugin/marketplace.json"
)

// Index is a v0.2.0 discovery index.
type Index struct {
	Schema string  `json:"$schema"`
	Skills []Entry `json:"skills"`
}

// Entry is one skill's artifact in a v0.2.0 discovery index. URL is relative:
// the skills client resolves it against the index URL, so the same artifact
// serves every host the product runs on.
type Entry struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description"`
	URL         string `json:"url"`
	Digest      string `json:"digest"`
}

// Snapshot is one generation of the discovery artifacts.
type Snapshot struct {
	Index Index
	// Files maps artifact-relative slash paths (index.json, <name>/SKILL.md,
	// <name>.tar.gz) to the bytes that must be served for that path.
	Files map[string][]byte
}

// Build generates the discovery snapshot from the skill catalog rooted at dir
// in fsys. Every entry is validated with skillbundle.WalkDir, the same rules an
// import applies, so a broken built-in skill fails the generator instead of
// publishing an index a client cannot install. A skill whose directory holds
// only SKILL.md becomes a skill-md entry; a skill with supporting files becomes
// an archive entry so those files are not silently dropped.
func Build(fsys fs.FS, dir string) (*Snapshot, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("reading skill catalog %q: %w", dir, err)
	}

	snapshot := &Snapshot{Files: make(map[string][]byte, len(entries)+1)}
	for _, entry := range entries {
		if !entry.IsDir() {
			return nil, fmt.Errorf("skill catalog %q contains %q; only skill directories belong there", dir, entry.Name())
		}

		skillDir := path.Join(dir, entry.Name())
		bundle, _, err := skillbundle.WalkDir(fsys, skillDir)
		if err != nil {
			return nil, fmt.Errorf("invalid built-in skill %q: %w", entry.Name(), err)
		}
		skillMD, err := fs.ReadFile(fsys, path.Join(skillDir, SkillFileName))
		if err != nil {
			return nil, fmt.Errorf("reading %q: %w", path.Join(skillDir, SkillFileName), err)
		}

		artifact := skillMD
		artifactPath := path.Join(entry.Name(), SkillFileName)
		artifactType := ArtifactTypeSkillMD
		if len(bundle.Files) > 0 {
			artifact, err = archive(skillMD, bundle.Files)
			if err != nil {
				return nil, fmt.Errorf("archiving built-in skill %q: %w", entry.Name(), err)
			}
			artifactPath = entry.Name() + ".tar.gz"
			artifactType = ArtifactTypeArchive
		}

		snapshot.Files[artifactPath] = artifact
		snapshot.Index.Skills = append(snapshot.Index.Skills, Entry{
			Name:        bundle.Frontmatter.Name,
			Type:        artifactType,
			Description: bundle.Frontmatter.Description,
			URL:         artifactPath,
			Digest:      Digest(artifact),
		})
	}

	// fs.ReadDir is already sorted; sorting explicitly keeps the artifact
	// independent of the filesystem's ordering.
	sort.Slice(snapshot.Index.Skills, func(i, j int) bool {
		return snapshot.Index.Skills[i].Name < snapshot.Index.Skills[j].Name
	})
	snapshot.Index.Schema = DiscoverySchemaURL

	indexJSON, err := marshal(snapshot.Index)
	if err != nil {
		return nil, fmt.Errorf("encoding discovery index: %w", err)
	}
	snapshot.Files[IndexFile] = indexJSON
	return snapshot, nil
}

// Digest returns the artifact digest in the discovery index's
// "sha256:<hex>" form.
func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// VerifyIndex reports whether dir in fsys holds exactly the snapshot's index
// and nothing else. This is what the generator's -check flag runs, because the
// skill bodies are not committed: they are served from the embedded catalog, so
// index.json is the only artifact on disk to compare.
func VerifyIndex(snapshot *Snapshot, fsys fs.FS, dir string) error {
	want, ok := snapshot.Files[IndexFile]
	if !ok {
		return fmt.Errorf("snapshot has no %s", IndexFile)
	}
	indexPath := path.Join(dir, IndexFile)

	var problems []string
	got, err := fs.ReadFile(fsys, indexPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		problems = append(problems, "missing "+IndexFile)
	case err != nil:
		return fmt.Errorf("reading %q: %w", indexPath, err)
	case !bytes.Equal(got, want):
		problems = append(problems, "out of date "+IndexFile)
	}

	// Only the index belongs on disk. A leftover skill body or archive is a
	// stale artifact from a build that copied them into the tree.
	walkErr := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || p == indexPath {
			return nil
		}
		problems = append(problems, "unexpected "+strings.TrimPrefix(p, dir+"/"))
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) {
		return fmt.Errorf("reading %q: %w", dir, walkErr)
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("generated artifacts are stale: %s", strings.Join(problems, "; "))
	}
	return nil
}

// Verify reports whether the files under dir in fsys are exactly the snapshot's
// artifacts. It reports every missing, extra and differing path so a stale
// committed copy names what to regenerate.
func Verify(snapshot *Snapshot, fsys fs.FS, dir string) error {
	prefix := strings.TrimSuffix(path.Clean(dir), "/")
	if prefix == "." {
		prefix = ""
	} else {
		prefix += "/"
	}

	actual := make(map[string][]byte)
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(p, prefix)
		data, readErr := fs.ReadFile(fsys, p)
		if readErr != nil {
			return readErr
		}
		actual[rel] = data
		return nil
	})
	if err != nil {
		return fmt.Errorf("reading %q: %w", dir, err)
	}

	var problems []string
	for name, want := range snapshot.Files {
		got, ok := actual[name]
		switch {
		case !ok:
			problems = append(problems, "missing "+name)
		case !bytes.Equal(got, want):
			problems = append(problems, "out of date "+name)
		}
	}
	for name := range actual {
		if _, ok := snapshot.Files[name]; !ok {
			problems = append(problems, "unexpected "+name)
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("generated artifacts are stale: %s", strings.Join(problems, "; "))
	}
	return nil
}

// BuildMarketplace generates the Claude Code marketplace from the same index,
// pointing each plugin skill at a directory under skillsRoot (repository
// relative, e.g. "apps/server/pkg/skillbundle/catalog/builtin").
func BuildMarketplace(index Index, skillsRoot, ownerName, ownerURL string) ([]byte, error) {
	marketplace := Marketplace{
		Name:  "emergent-memory",
		Owner: Owner{Name: ownerName, URL: ownerURL},
		Plugins: []Plugin{{
			Name:        "memory",
			Source:      "./",
			Description: "Built-in Memory skills: graph, query, schemas, agents, blueprints, branches, journal, providers, onboarding, CLI reference, and issue reporting.",
		}},
	}
	for _, entry := range index.Skills {
		marketplace.Plugins[0].Skills = append(
			marketplace.Plugins[0].Skills,
			"./"+path.Join(skillsRoot, entry.Name),
		)
	}
	data, err := marshal(marketplace)
	if err != nil {
		return nil, fmt.Errorf("encoding Claude Code marketplace: %w", err)
	}
	return data, nil
}

// Marketplace is the subset of .claude-plugin/marketplace.json this product
// writes. name, owner and plugins are the fields Claude Code requires.
type Marketplace struct {
	Name    string   `json:"name"`
	Owner   Owner    `json:"owner"`
	Plugins []Plugin `json:"plugins"`
}

// Owner is the marketplace's maintainer block.
type Owner struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

// Plugin is one marketplace plugin entry. Source is the path from the
// marketplace root to the plugin; Skills lists directories scanned for
// <name>/SKILL.md folders, relative to the plugin root.
type Plugin struct {
	Name        string   `json:"name"`
	Source      string   `json:"source"`
	Description string   `json:"description,omitempty"`
	Skills      []string `json:"skills,omitempty"`
}

// archive builds a deterministic tar.gz of SKILL.md and the supporting files.
// Determinism matters: the digest in the index is computed over these bytes, so
// two builds of the same catalog must produce the same archive.
func archive(skillMD []byte, files []skillbundle.File) ([]byte, error) {
	members := make([]skillbundle.File, 0, len(files)+1)
	members = append(members, skillbundle.File{Path: SkillFileName, Content: skillMD, Mode: skillbundle.FileModeData})
	members = append(members, files...)
	sort.Slice(members, func(i, j int) bool { return members[i].Path < members[j].Path })

	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	// A zero ModTime and empty Name keep the gzip header independent of the
	// build machine's clock.
	gz.Header.ModTime = time.Time{}
	gz.Header.OS = 255

	tw := tar.NewWriter(gz)
	for _, member := range members {
		header := &tar.Header{
			Name:     member.Path,
			Mode:     int64(member.Mode),
			Size:     int64(len(member.Content)),
			Typeflag: tar.TypeReg,
			Format:   tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := tw.Write(member.Content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func marshal(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

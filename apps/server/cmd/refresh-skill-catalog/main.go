// Command refresh-skill-catalog regenerates the embedded curated skill snapshot
// (apps/server/pkg/skillbundle/catalog/curated — one directory per row plus the
// index that orders them) from a reviewed source list (sources.txt).
//
// Each line of the source list is a pinned locator:
//
//	owner/repo@<40-hex commit>#path/to/skill-dir
//
// The tool fetches the repository's licence, the file tree at that commit, and
// every file in the skill directory, then writes one snapshot row per source.
// A branch or tag is refused: only a commit SHA is a reviewable pin. A
// repository whose SPDX licence is missing or not permissive is refused, and
// the whole run fails without touching the catalog file — a partial catalog is
// never written.
//
// Run from apps/server:
//
//	go run ./cmd/refresh-skill-catalog
//
// The resulting snapshot is reviewed via PR alongside sources.txt, the same
// route the curated MCP registry takes (domain/mcpregistry + cmd/refresh-mcp-catalog).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
)

const (
	defaultSources = "pkg/skillbundle/catalog/curated/sources.txt"
	defaultOut     = "pkg/skillbundle/catalog/curated"
	defaultAPIBase = "https://api.github.com"
	defaultRawBase = "https://raw.githubusercontent.com"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the refresh and returns a process exit code. stdout/stderr are
// injected so the tool is end-to-end testable.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("refresh-skill-catalog", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		sourcesPath = fs.String("sources", defaultSources, "path to the curated source list")
		outPath     = fs.String("out", defaultOut, "directory to write the generated snapshot (index.json + entries/)")
		apiBase     = fs.String("api-base", defaultAPIBase, "base URL of the GitHub API")
		rawBase     = fs.String("raw-base", defaultRawBase, "base URL for raw file downloads")
	)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected arguments: %v\n", fs.Args())
		return 2
	}

	refs, err := readSources(*sourcesPath)
	if err != nil {
		fmt.Fprintf(stderr, "reading sources: %v\n", err)
		return 1
	}
	if len(refs) == 0 {
		fmt.Fprintf(stderr, "sources list is empty\n")
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client := &http.Client{Timeout: 60 * time.Second}

	entries, err := refresh(ctx, client, *apiBase, *rawBase, refs)
	if err != nil {
		fmt.Fprintf(stderr, "refresh failed: %v\n", err)
		return 1
	}
	if err := writeCatalog(*outPath, entries); err != nil {
		fmt.Fprintf(stderr, "writing catalog: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %d curated skills to %s\n", len(entries), *outPath)
	return 0
}

// readSources parses one pinned ref per line; blank lines and `#` comments are
// ignored.
func readSources(p string) ([]string, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var refs []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		refs = append(refs, line)
	}
	return refs, nil
}

// refresh builds every entry in memory. It returns on the first failure, so a
// 404 or a licence problem can never produce a partial catalog.
func refresh(ctx context.Context, client *http.Client, apiBase, rawBase string, refs []string) ([]catalog.Entry, error) {
	licenses := make(map[string]string)
	entries := make([]catalog.Entry, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		entry, err := fetchEntry(ctx, client, apiBase, rawBase, ref, licenses)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref, err)
		}
		if seen[entry.Name] {
			return nil, fmt.Errorf("%s: duplicate skill name %q", ref, entry.Name)
		}
		seen[entry.Name] = true
		if err := catalog.ValidateCurated(entry); err != nil {
			return nil, fmt.Errorf("%s: %w", ref, err)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func fetchEntry(ctx context.Context, client *http.Client, apiBase, rawBase, ref string, licenses map[string]string) (catalog.Entry, error) {
	owner, repo, sha, dir, err := catalog.ParseRef(ref)
	if err != nil {
		return catalog.Entry{}, err
	}
	license, err := repoLicense(ctx, client, apiBase, owner, repo, licenses)
	if err != nil {
		return catalog.Entry{}, err
	}

	var tree struct {
		Tree []struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			Type string `json:"type"`
			Size int64  `json:"size"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	treeURL := fmt.Sprintf("%s/repos/%s/%s/git/trees/%s?recursive=1", apiBase, owner, repo, sha)
	if err := getJSON(ctx, client, treeURL, &tree); err != nil {
		return catalog.Entry{}, fmt.Errorf("fetching tree: %w", err)
	}
	if tree.Truncated {
		return catalog.Entry{}, errors.New("repository file tree is truncated")
	}

	prefix := strings.TrimSuffix(dir, "/") + "/"
	type blob struct {
		path string
		mode int
	}
	var blobs []blob
	for _, t := range tree.Tree {
		if t.Type != "blob" || !strings.HasPrefix(t.Path, prefix) {
			continue
		}
		mode := 0o644
		if t.Mode == "100755" {
			mode = 0o755
		}
		if t.Size > skillbundle.MaxFileBytesCeiling {
			return catalog.Entry{}, fmt.Errorf("%s is %d bytes, above the %d-byte file ceiling", t.Path, t.Size, skillbundle.MaxFileBytesCeiling)
		}
		blobs = append(blobs, blob{path: t.Path, mode: mode})
	}
	sort.Slice(blobs, func(i, j int) bool { return blobs[i].path < blobs[j].path })
	if len(blobs) == 0 {
		return catalog.Entry{}, fmt.Errorf("no files found under %q at %s", dir, sha)
	}

	var (
		skillMD  string
		files    []catalog.File
		totalLen int
	)
	for _, b := range blobs {
		rel := strings.TrimPrefix(b.path, prefix)
		content, err := getRaw(ctx, client, fmt.Sprintf("%s/%s/%s/%s/%s", rawBase, owner, repo, sha, b.path))
		if err != nil {
			return catalog.Entry{}, fmt.Errorf("fetching %s: %w", b.path, err)
		}
		totalLen += len(content)
		if totalLen > skillbundle.MaxBundleBytesCeiling {
			return catalog.Entry{}, fmt.Errorf("skill bundle exceeds the %d-byte bundle ceiling", skillbundle.MaxBundleBytesCeiling)
		}
		if rel == skillbundle.SkillDirFile {
			skillMD = string(content)
			continue
		}
		files = append(files, catalog.File{Path: rel, Mode: b.mode, Content: string(content)})
	}
	if skillMD == "" {
		return catalog.Entry{}, errors.New("no SKILL.md in the skill directory")
	}
	bundle, err := skillbundle.ParseSkillMarkdown([]byte(skillMD))
	if err != nil {
		return catalog.Entry{}, fmt.Errorf("parsing SKILL.md: %w", err)
	}
	if bundle.Name() != path.Base(dir) {
		return catalog.Entry{}, fmt.Errorf("SKILL.md name %q does not match directory %q", bundle.Name(), path.Base(dir))
	}
	return catalog.Entry{
		Name:    bundle.Name(),
		License: license,
		Source:  catalog.SourceCurated,
		Ref:     ref,
		SkillMD: skillMD,
		Files:   files,
		Digest:  catalog.ComputeDigest(skillMD, files),
	}, nil
}

// repoLicense resolves the repository's SPDX licence, cached per owner/repo. A
// missing or non-permissive licence is an error, never a blank field: the
// licence is a gate, not metadata.
func repoLicense(ctx context.Context, client *http.Client, apiBase, owner, repo string, cache map[string]string) (string, error) {
	key := owner + "/" + repo
	if l, ok := cache[key]; ok {
		if l == "" {
			return "", fmt.Errorf("%s has no permissive licence", key)
		}
		return l, nil
	}
	var meta struct {
		License *struct {
			SPDXID string `json:"spdx_id"`
		} `json:"license"`
	}
	if err := getJSON(ctx, client, fmt.Sprintf("%s/repos/%s/%s", apiBase, owner, repo), &meta); err != nil {
		return "", fmt.Errorf("fetching repository licence: %w", err)
	}
	spdx := ""
	if meta.License != nil {
		spdx = meta.License.SPDXID
	}
	if spdx == "" || spdx == "NOASSERTION" || !catalog.PermissiveLicenses[spdx] {
		cache[key] = ""
		return "", fmt.Errorf("%s licence %q is not on the permissive allowlist", key, spdx)
	}
	cache[key] = spdx
	return spdx, nil
}

func getJSON(ctx context.Context, client *http.Client, url string, out any) error {
	body, err := getRaw(ctx, client, url)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decoding %s: %w", url, err)
	}
	return nil
}

func getRaw(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "memory-refresh-skill-catalog")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, skillbundle.MaxFileBytesCeiling+1))
}

// writeCatalog atomically replaces the reviewed snapshot under outDir: one
// directory per row in entries/, then index.json naming their order. Each
// directory holds meta.json, the skill's SKILL.md and every supporting file
// verbatim, so a reviewed artifact is small and readable instead of one large
// escaped-JSON blob GitHub withholds the patch for (product #1821).
//
// Entry directories are written before the index, and a row the new snapshot no
// longer lists is removed after it: a crash mid-write leaves the old index and a
// stale entry (which the loader rejects loudly) rather than an index naming a
// row that was never written.
func writeCatalog(outDir string, entries []catalog.Entry) error {
	entriesDir := filepath.Join(outDir, "entries")
	if err := os.MkdirAll(entriesDir, 0o755); err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.Name == "" || strings.ContainsAny(e.Name, `/\\`) || e.Name == "." || e.Name == ".." {
			return fmt.Errorf("entry name %q is not usable as a directory name", e.Name)
		}
		if seen[e.Name] {
			return fmt.Errorf("entry %q is listed twice", e.Name)
		}
		seen[e.Name] = true
		if err := writeEntry(filepath.Join(entriesDir, e.Name), e); err != nil {
			return err
		}
		names = append(names, e.Name)
	}

	index, err := json.MarshalIndent(struct {
		Entries []string `json:"entries"`
	}{Entries: names}, "", "  ")
	if err != nil {
		return err
	}
	index = append(index, '\n')
	if err := writeFileAtomic(filepath.Join(outDir, "index.json"), index, 0o644); err != nil {
		return err
	}

	// A row dropped from sources.txt must not linger as an unlisted snapshot:
	// the loader refuses a directory the index does not name, so leaving it
	// behind would fail every build instead of shrinking the catalog.
	stale, err := os.ReadDir(entriesDir)
	if err != nil {
		return err
	}
	for _, f := range stale {
		if !seen[f.Name()] {
			if err := os.RemoveAll(filepath.Join(entriesDir, f.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeEntry replaces one entry directory with the reviewed bytes. The
// directory is cleared first so a file the new revision drops, or a skill that
// changes from a bundle to a single document, cannot linger and be rejected by
// the loader's manifest check.
func writeEntry(dir string, e catalog.Entry) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, "SKILL.md"), []byte(e.SkillMD), 0o644); err != nil {
		return err
	}
	manifest := make([]manifestFile, 0, len(e.Files))
	for _, f := range e.Files {
		rel := filepath.FromSlash(f.Path)
		if rel == "" || filepath.IsAbs(rel) || rel != filepath.Clean(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("entry %q: file path %q escapes the skill directory", e.Name, f.Path)
		}
		target := filepath.Join(dir, "files", rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		// The reviewed file is written 0644 even when it installs 0755: the
		// executable bit is metadata in meta.json, and writing it on disk would
		// make every regeneration a mode-only diff of the repository (git tracks
		// only that bit).
		if err := writeFileAtomic(target, []byte(f.Content), 0o644); err != nil {
			return err
		}
		manifest = append(manifest, manifestFile{Path: f.Path, Mode: f.Mode})
	}
	meta, err := json.MarshalIndent(struct {
		Name    string         `json:"name"`
		License string         `json:"license"`
		Ref     string         `json:"ref"`
		Digest  string         `json:"digest"`
		Files   []manifestFile `json:"files,omitempty"`
	}{Name: e.Name, License: e.License, Ref: e.Ref, Digest: e.Digest, Files: manifest}, "", "  ")
	if err != nil {
		return err
	}
	meta = append(meta, '\n')
	return writeFileAtomic(filepath.Join(dir, "meta.json"), meta, 0o644)
}

// manifestFile is one row of meta.json's file manifest.
type manifestFile struct {
	Path string `json:"path"`
	Mode int    `json:"mode,omitempty"`
}

// writeFileAtomic writes data to path through a temp file in the same directory,
// so a reader never sees a half-written artifact.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".skill-catalog-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

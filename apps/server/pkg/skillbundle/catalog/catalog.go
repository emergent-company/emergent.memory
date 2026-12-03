// Package catalog is the single source of truth for the installable skill
// catalog: the built-in memory-* skills and a small set of pinned third-party
// skills.
//
// It is a package of the shared skillbundle module for the same reason the
// bundle rules are: the server and the CLI both need it, neither may import the
// other, and a second copy of the catalog is the drift this package exists to
// prevent. The built-in skills are embedded here once; the CLI's
// `memory skills import --builtin` and the server's browse surface read the
// same bytes.
//
// A catalog entry is not a second ingest path. It carries the same
// SKILL.md + bundle files a normal import reads, so installing an entry runs
// the normal import walker rather than a catalog-specific writer.
//
// Two sources exist:
//
//   - builtin: the memory-* skills that ship in the binary. No licence gate:
//     these are first-party.
//   - curated: third-party skills pinned to a commit. A curated row is only
//     usable when it records a permissive licence and a commit SHA — never a
//     branch — and its snapshot digest matches the bytes it ships. The
//     refresh tool (cmd/refresh-skill-catalog) writes that snapshot through a
//     reviewed PR; TestCuratedCatalogIsPinnedToSources fails in CI when the
//     rows and the reviewed source list disagree.
package catalog

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle"
)

// The two catalog sources.
const (
	SourceBuiltin = "builtin"
	SourceCurated = "curated"
)

// Sources returns every source in browse order: the first-party skills first,
// then the curated third-party set.
func Sources() []string { return []string{SourceBuiltin, SourceCurated} }

// File is one supporting file in a catalog snapshot, relative to the skill
// directory. SKILL.md itself is not in Files: it is the skill body and is
// carried separately as Entry.SkillMD.
type File struct {
	Path    string `json:"path"`
	Mode    int    `json:"mode,omitempty"`
	Content string `json:"content"`
}

// Entry is one installable catalog row.
type Entry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version,omitempty"`
	// License is the entry's licence. It is required for a curated row and
	// optional (first-party, no upstream to attribute) for a builtin row.
	License string `json:"license,omitempty"`
	Source  string `json:"source,omitempty"`
	// Ref is the pinned upstream locator of a curated row:
	// owner/repo@<40-hex commit>#path. Empty for a builtin row.
	Ref string `json:"ref,omitempty"`
	// SkillMD is the whole SKILL.md file (frontmatter and body).
	SkillMD string `json:"skill_md,omitempty"`
	// Files are the bundle's supporting files (never SKILL.md).
	Files []File `json:"files,omitempty"`
	// Digest is the content digest of SkillMD + Files. A curated row whose
	// digest does not match its bytes is rejected: it points at content nobody
	// reviewed.
	Digest string `json:"digest,omitempty"`
}

// PermissiveLicenses is the SPDX allowlist a curated row must match. Curated
// rows are third-party code we redistribute as a snapshot, so copyleft and
// unlicensed entries are refused rather than recorded and ignored.
var PermissiveLicenses = map[string]bool{
	"MIT":          true,
	"Apache-2.0":   true,
	"BSD-2-Clause": true,
	"BSD-3-Clause": true,
	"ISC":          true,
	"0BSD":         true,
	"Unlicense":    true,
	"CC0-1.0":      true,
	"MPL-2.0":      true,
	"CC-BY-4.0":    true,
}

// refPattern is owner/repo@<40-hex sha>#path. A branch or tag cannot match: it
// has no 40-hex commit, which is what stops a curated row from drifting to
// content nobody reviewed.
var refPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+@[0-9a-f]{40}#[^#]+$`)

//go:embed builtin
var builtinFS embed.FS

// The curated snapshot is a reviewed tree, one directory per row:
//
//	curated/index.json                    {"entries": ["<name>", ...]}
//	curated/entries/<name>/meta.json      name, licence, pinned ref, digest, file manifest
//	curated/entries/<name>/SKILL.md       the reviewed skill body
//	curated/entries/<name>/files/<path>   each supporting file, verbatim
//
// The files stay separate and verbatim so every reviewable artifact is small
// and readable. A single blob is not reviewable at all: GitHub withholds the
// patch above a size limit (a 315 KB JSON row, and even a 114 KB one, come back
// with no patch), and the review gate refuses a verdict for content no read can
// render (product #1821). Escaped JSON also hid the markdown from review; here
// the reviewed content is the markdown itself.
const (
	curatedIndexFile = "curated/index.json"
	curatedEntryDir  = "curated/entries"
	curatedMetaFile  = "meta.json"
	curatedSkillFile = "SKILL.md"
	curatedFilesDir  = "files"
)

//go:embed curated/index.json curated/entries
var curatedFS embed.FS

// curatedMeta is the on-disk shape of curated/entries/<name>/meta.json. The
// skill body and the supporting files are not duplicated here: they are the
// SKILL.md and files/<path> next to it, and the digest covers exactly those
// bytes.
type curatedMeta struct {
	Name     string        `json:"name"`
	License  string        `json:"license"`
	Ref      string        `json:"ref"`
	Digest   string        `json:"digest"`
	Manifest []curatedFile `json:"files,omitempty"`

	// SkillMD and Files are loaded from the bytes beside meta.json; they are
	// never stored in it.
	SkillMD string `json:"-"`
	Files   []File `json:"-"`
}

// toEntry assembles the catalog row this directory describes.
func (m curatedMeta) toEntry() Entry {
	return Entry{
		Name:    m.Name,
		License: m.License,
		Ref:     m.Ref,
		Digest:  m.Digest,
		SkillMD: m.SkillMD,
		Files:   m.Files,
	}
}

// curatedFile is one manifest row: the path under files/ and the mode to
// restore when the skill is installed.
type curatedFile struct {
	Path string `json:"path"`
	Mode int    `json:"mode,omitempty"`
}

var (
	loadOnce  sync.Once
	catalog   []Entry
	catalogNo error
)

// Builtin returns the embedded built-in skills as an fs.FS rooted at the
// skills directory, one sub-directory per skill. It is the exact tree
// `memory skills import --builtin` installs.
func Builtin() fs.FS {
	sub, err := fs.Sub(builtinFS, "builtin")
	if err != nil {
		panic("catalog: failed to sub into builtin: " + err.Error())
	}
	return sub
}

// Entries returns every catalog row, built-in rows first, each source in file
// order. The slice is a defensive copy.
func Entries() ([]Entry, error) {
	all, err := load()
	if err != nil {
		return nil, err
	}
	return cloneEntries(all), nil
}

// List returns the rows of one source. An empty source returns every row.
func List(source string) ([]Entry, error) {
	all, err := load()
	if err != nil {
		return nil, err
	}
	if source == "" {
		return cloneEntries(all), nil
	}
	out := make([]Entry, 0, len(all))
	for _, e := range all {
		if e.Source == source {
			out = append(out, e)
		}
	}
	return cloneEntries(out), nil
}

// Search returns the rows matching query as a case-insensitive substring of
// name or description, optionally restricted to one source ("" for all).
// Name matches rank before description matches; within a rank entries keep
// catalog order, so the result is deterministic. An empty query lists all.
func Search(query, source string) ([]Entry, error) {
	all, err := load()
	if err != nil {
		return nil, err
	}
	if source != "" {
		filtered := make([]Entry, 0, len(all))
		for _, e := range all {
			if e.Source == source {
				filtered = append(filtered, e)
			}
		}
		all = filtered
	}
	if query == "" {
		return cloneEntries(all), nil
	}
	q := strings.ToLower(query)
	var nameMatches, descMatches []Entry
	for _, e := range all {
		switch {
		case strings.Contains(strings.ToLower(e.Name), q):
			nameMatches = append(nameMatches, e)
		case strings.Contains(strings.ToLower(e.Description), q):
			descMatches = append(descMatches, e)
		}
	}
	return cloneEntries(append(nameMatches, descMatches...)), nil
}

// Get returns the row with the exact name.
func Get(name string) (Entry, bool, error) {
	all, err := load()
	if err != nil {
		return Entry{}, false, err
	}
	for _, e := range all {
		if e.Name == name {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

func cloneEntries(in []Entry) []Entry {
	out := make([]Entry, len(in))
	for i, e := range in {
		out[i] = e
		out[i].Files = append([]File(nil), e.Files...)
	}
	return out
}

func load() ([]Entry, error) {
	loadOnce.Do(func() { catalog, catalogNo = build() })
	return catalog, catalogNo
}

func build() ([]Entry, error) {
	builtin, err := builtinEntries()
	if err != nil {
		return nil, err
	}
	curated, err := curatedEntries(curatedFS)
	if err != nil {
		return nil, err
	}
	entries := append(builtin, curated...)
	seen := make(map[string]string, len(entries))
	for _, e := range entries {
		if prev, ok := seen[e.Name]; ok {
			return nil, fmt.Errorf("catalog: skill %q is listed twice (%s and %s)", e.Name, prev, e.Source)
		}
		seen[e.Name] = e.Source
	}
	return entries, nil
}

// builtinEntries walks the embedded first-party skills with the shared bundle
// rules, so a malformed built-in skill fails the build's tests rather than
// being silently skipped at import time.
func builtinEntries() ([]Entry, error) {
	fsys := Builtin()
	dirs, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("catalog: reading builtin skills: %w", err)
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name() < dirs[j].Name() })
	entries := make([]Entry, 0, len(dirs))
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		entry, err := entryFromFS(fsys, d.Name(), SourceBuiltin, "")
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// entryFromFS reads one skill directory with the shared walker. It fails on any
// walker warning (an empty directory cannot be reproduced by an install) so the
// catalog never advertises a bundle it cannot reproduce exactly.
func entryFromFS(fsys fs.FS, dir, source, ref string) (Entry, error) {
	bundle, warnings, err := skillbundle.WalkDir(fsys, dir)
	if err != nil {
		return Entry{}, fmt.Errorf("catalog: %s skill %q: %w", source, dir, err)
	}
	if len(warnings) > 0 {
		return Entry{}, fmt.Errorf("catalog: %s skill %q is not reproducible: %s", source, dir, strings.Join(warnings, "; "))
	}
	skillMD, err := fs.ReadFile(fsys, path.Join(dir, skillbundle.SkillDirFile))
	if err != nil {
		return Entry{}, fmt.Errorf("catalog: %s skill %q: reading SKILL.md: %w", source, dir, err)
	}
	files := make([]File, 0, len(bundle.Files))
	for _, f := range bundle.Files {
		files = append(files, File{Path: f.Path, Mode: f.Mode, Content: string(f.Content)})
	}
	return Entry{
		Name:        bundle.Name(),
		Description: bundle.Frontmatter.Description,
		Version:     bundle.Frontmatter.Version,
		License:     bundle.Frontmatter.License,
		Source:      source,
		Ref:         ref,
		SkillMD:     string(skillMD),
		Files:       files,
		Digest:      ComputeDigest(string(skillMD), files),
	}, nil
}

// curatedIndex is the on-disk shape of curated/index.json: the reviewed order
// of the curated rows. The rows themselves live one directory each in
// curated/entries so every reviewed artifact stays small and readable instead of
// one blob whose patch GitHub withholds.
type curatedIndex struct {
	Entries []string `json:"entries"`
}

// curatedEntries parses and validates the embedded curated snapshot. Every
// guardrail is enforced here, at load time, so a bad row cannot be listed,
// shown or installed: a missing licence, an unpinned ref, a name that disagrees
// with its SKILL.md, or a digest that does not match the bytes all fail closed.
//
// The index is the reviewed order; an entry directory it does not list is an
// error rather than a silently unshipped skill, and a listed row with no
// directory is an error rather than a silently missing one.
func curatedEntries(fsys fs.FS) ([]Entry, error) {
	if fsys == nil {
		return nil, errors.New("catalog: curated catalog is empty")
	}
	data, err := fs.ReadFile(fsys, curatedIndexFile)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading %s: %w", curatedIndexFile, err)
	}
	var idx curatedIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("catalog: parsing %s: %w", curatedIndexFile, err)
	}
	if len(idx.Entries) == 0 {
		return nil, errors.New("catalog: curated catalog is empty")
	}
	listed := make(map[string]bool, len(idx.Entries))
	entries := make([]Entry, 0, len(idx.Entries))
	for i, name := range idx.Entries {
		name = strings.TrimSpace(name)
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			return nil, fmt.Errorf("catalog: curated index row %d has an unusable name %q", i, name)
		}
		if listed[name] {
			return nil, fmt.Errorf("catalog: curated index lists %q twice", name)
		}
		listed[name] = true

		dir := path.Join(curatedEntryDir, name)
		meta, err := readCuratedEntry(fsys, dir)
		if err != nil {
			return nil, fmt.Errorf("catalog: curated entry %q: %w", name, err)
		}
		if meta.Name != name {
			return nil, fmt.Errorf("catalog: curated entry %s/%s carries %q, not the index row %q", dir, curatedMetaFile, meta.Name, name)
		}
		validated, err := validateCuratedRow(meta.toEntry())
		if err != nil {
			return nil, fmt.Errorf("catalog: curated entry %d (%q): %w", i, meta.Name, err)
		}
		entries = append(entries, validated)
	}

	files, err := fs.ReadDir(fsys, curatedEntryDir)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading %s: %w", curatedEntryDir, err)
	}
	for _, f := range files {
		if !f.IsDir() {
			return nil, fmt.Errorf("catalog: %s/%s is a stray file; a curated row is a directory named for its skill", curatedEntryDir, f.Name())
		}
		if !listed[f.Name()] {
			return nil, fmt.Errorf("catalog: curated snapshot %s/%s is not listed in %s; it would be committed and never shipped", curatedEntryDir, f.Name(), curatedIndexFile)
		}
	}
	return entries, nil
}

// readCuratedEntry loads one entry directory: meta.json, SKILL.md and every
// manifest file, and refuses a directory holding anything the manifest does not
// name. A file nobody listed would be committed and never installed, so it is a
// generation error rather than dead weight.
func readCuratedEntry(fsys fs.FS, dir string) (curatedMeta, error) {
	metaJSON, err := fs.ReadFile(fsys, path.Join(dir, curatedMetaFile))
	if err != nil {
		return curatedMeta{}, fmt.Errorf("reading %s: %w", curatedMetaFile, err)
	}
	var meta curatedMeta
	if err := json.Unmarshal(metaJSON, &meta); err != nil {
		return curatedMeta{}, fmt.Errorf("parsing %s: %w", curatedMetaFile, err)
	}
	skillMD, err := fs.ReadFile(fsys, path.Join(dir, curatedSkillFile))
	if err != nil {
		return curatedMeta{}, fmt.Errorf("reading %s: %w", curatedSkillFile, err)
	}
	meta.SkillMD = string(skillMD)
	meta.Files = make([]File, 0, len(meta.Manifest))

	named := map[string]bool{
		curatedMetaFile:  true,
		curatedSkillFile: true,
	}
	for _, f := range meta.Manifest {
		if f.Path == "" || path.IsAbs(f.Path) || f.Path != path.Clean(f.Path) || f.Path == ".." || strings.HasPrefix(f.Path, "../") {
			return curatedMeta{}, fmt.Errorf("manifest path %q is not a clean relative path", f.Path)
		}
		rel := path.Join(curatedFilesDir, f.Path)
		if named[rel] {
			return curatedMeta{}, fmt.Errorf("manifest lists %q twice", f.Path)
		}
		named[rel] = true
		data, err := fs.ReadFile(fsys, path.Join(dir, rel))
		if err != nil {
			return curatedMeta{}, fmt.Errorf("manifest lists %q but %s is missing: %w", f.Path, rel, err)
		}
		meta.Files = append(meta.Files, File{Path: f.Path, Mode: f.Mode, Content: string(data)})
	}

	err = fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(p, dir+"/")
		if !named[rel] {
			return fmt.Errorf("%s is not named by %s; regenerate the snapshot", rel, curatedMetaFile)
		}
		return nil
	})
	if err != nil {
		return curatedMeta{}, err
	}
	return meta, nil
}

// validateCuratedRow parses one curated row against its SKILL.md and its digest.
func validateCuratedRow(e Entry) (Entry, error) {
	if err := ValidateCurated(e); err != nil {
		return Entry{}, err
	}
	e.Source = SourceCurated
	bundle, err := skillbundle.ParseSkillMarkdown([]byte(e.SkillMD))
	if err != nil {
		return Entry{}, err
	}
	if bundle.Name() != e.Name {
		return Entry{}, fmt.Errorf("SKILL.md name is %q", bundle.Name())
	}
	e.Description = bundle.Frontmatter.Description
	e.Version = bundle.Frontmatter.Version
	computed := ComputeDigest(e.SkillMD, e.Files)
	if e.Digest == "" {
		return Entry{}, fmt.Errorf("digest is required; run cmd/refresh-skill-catalog")
	}
	if e.Digest != computed {
		return Entry{}, fmt.Errorf("digest mismatch (%s, snapshot is %s); the snapshot was edited without running cmd/refresh-skill-catalog", e.Digest, computed)
	}
	return e, nil
}

// ValidateCurated enforces every guardrail on one curated row. It is exported
// so the refresh tool refuses to write a row the loader would reject, rather
// than committing it and failing at startup.
func ValidateCurated(e Entry) error {
	if e.Name == "" {
		return errors.New("name is required")
	}
	if _, _, _, _, err := ParseRef(e.Ref); err != nil {
		return err
	}
	if e.License == "" {
		return errors.New("no licence recorded; a curated row needs a permissive SPDX licence")
	}
	if !PermissiveLicenses[e.License] {
		return fmt.Errorf("licence %q is not permissive", e.License)
	}
	if strings.TrimSpace(e.SkillMD) == "" {
		return errors.New("skill_md is required")
	}
	for _, f := range e.Files {
		if f.Path == skillbundle.SkillDirFile {
			return errors.New("SKILL.md must be carried in skill_md, not files")
		}
		if path.IsAbs(f.Path) || strings.HasPrefix(f.Path, "../") || strings.Contains(f.Path, "/../") {
			return fmt.Errorf("file path %q escapes the skill directory", f.Path)
		}
	}
	return nil
}

// ParseRef splits owner/repo@<sha>#path and enforces the pin: a ref must name a
// 40-hex commit, never a branch or tag.
func ParseRef(ref string) (owner, repo, sha, dir string, err error) {
	if !refPattern.MatchString(ref) {
		return "", "", "", "", fmt.Errorf("ref %q must be owner/repo@<40-hex commit>#path (a branch is not a pin)", ref)
	}
	at := strings.LastIndex(ref, "@")
	hash := strings.Index(ref, "#")
	ownerRepo := ref[:at]
	// modelref:allow this splits a catalog ref's owner/repo, not a routed model
	// name, so it is not provider-identity parsing.
	parts := strings.SplitN(ownerRepo, "/", 2)
	dir = ref[hash+1:]
	if strings.Contains(dir, "..") {
		return "", "", "", "", fmt.Errorf("ref %q escapes the repository", ref)
	}
	return parts[0], parts[1], ref[at+1 : hash], dir, nil
}

// ComputeDigest is the canonical snapshot digest: the SKILL.md bytes plus every
// supporting file, in path order, with each file's path, mode and length
// included so a rename or mode change is visible too.
func ComputeDigest(skillMD string, files []File) string {
	h := sha256.New()
	fmt.Fprintf(h, "skill_md\x00%d\x00", len(skillMD))
	h.Write([]byte(skillMD))
	sorted := append([]File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	for _, f := range sorted {
		fmt.Fprintf(h, "\x00file\x00%s\x00%d\x00%d\x00", f.Path, f.Mode, len(f.Content))
		h.Write([]byte(f.Content))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

package blueprints

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/domain/skills"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// GitHub blueprint import limits. These bound the resources a single import can
// consume: the compressed download, the total uncompressed bytes, and the number
// of archive entries. Exceeding any of them aborts the import with 413.
const (
	maxArchiveBytes    int64 = 50 << 20  // 50 MiB compressed tarball
	maxExtractedBytes  int64 = 200 << 20 // 200 MiB total uncompressed
	maxArchiveFiles          = 20000
	githubFetchTimeout       = 60 * time.Second

	githubHost   = "github.com"
	codeloadHost = "codeload.github.com"
)

// codeloadBaseURL is the only origin the server is allowed to download a
// repository tarball from.
const codeloadBaseURL = "https://codeload.github.com"

// manifestFileNames are the optional repo-root manifest descriptors. When one
// is present it is parsed directly as a BlueprintManifest (plus optional
// name/version/description/author metadata); otherwise the directory layout
// used by `memory blueprints` (schemas|packs/, agents/, skills/, seed/) is
// loaded.
var manifestFileNames = []string{"blueprint.json", "blueprint.yaml", "blueprint.yml"}

// orgRepoRe constrains GitHub org and repo path segments. Ref characters are
// validated separately (they may contain '/', e.g. refs/tags/v1).
var orgRepoRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// refRe constrains a git ref used in the codeload path so it cannot smuggle
// path separators, traversal, query or fragment delimiters.
var refRe = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)

// ImportGitHubRequest is the request body for POST /api/blueprints/import.
// Token is optional and is only ever used as an outbound Authorization header;
// it is never persisted, logged, or echoed in responses or errors.
// ModelOverrides maps an agent name to a `provider/model` reference (or an empty
// string to select the project default). The stored manifest is NOT rewritten at
// import time: with apply:true the overrides are applied at apply time and
// persisted per-project; with apply:false they are persisted per-project for a
// later apply (skipped for a global/superadmin import, which has no project
// override scope). Apply atomically publishes AND applies the blueprint,
// rolling back the published row if apply fails.
type ImportGitHubRequest struct {
	URL            string            `json:"url"`
	Ref            string            `json:"ref,omitempty"`
	Token          string            `json:"token,omitempty"`
	ModelOverrides map[string]string `json:"modelOverrides,omitempty"`
	Apply          bool              `json:"apply,omitempty"`
	// MergeTypeConflicts allows an apply=true import to proceed when a pack
	// declares an object type name already registered in the project.
	MergeTypeConflicts bool `json:"mergeTypeConflicts,omitempty"`
}

// BlueprintPreview is the create-nothing result of a GitHub import preview:
// the manifest (after model overrides) plus the record metadata, so the caller
// can map agent models before committing the import.
type BlueprintPreview struct {
	Name        string          `json:"name"`
	Version     string          `json:"version"`
	Description string          `json:"description"`
	Author      string          `json:"author"`
	Manifest    json.RawMessage `json:"manifest"`
	// TypeConflicts is populated when the preview runs in project scope: the
	// object-type collisions an apply would hit, with property-level detail.
	TypeConflicts []schemas.MergePreviewConflict `json:"typeConflicts,omitempty"`
}

// GitHubFetcher downloads and safely extracts a GitHub repository tarball. All
// fields are injectable so tests can point the fetch at an httptest server and
// tighten the limits; production uses newGitHubFetcher.
type GitHubFetcher struct {
	client          *http.Client
	codeloadBaseURL string // e.g. "https://codeload.github.com" (no trailing slash)
	codeloadHost    string // host of codeloadBaseURL; every request hop must match
	maxArchiveBytes int64
	maxExtractBytes int64
	maxFiles        int
}

// newGitHubFetcher returns the production fetcher: no redirects to hosts other
// than codeload.github.com, bounded timeout, and the documented limits.
func newGitHubFetcher() *GitHubFetcher {
	f := &GitHubFetcher{
		codeloadBaseURL: codeloadBaseURL,
		codeloadHost:    codeloadHost,
		maxArchiveBytes: maxArchiveBytes,
		maxExtractBytes: maxExtractedBytes,
		maxFiles:        maxArchiveFiles,
	}
	f.client = f.newClient()
	return f
}

// newClient builds the outbound HTTP client with the redirect allowlist policy.
// Split out so tests can construct a fetcher bound to an httptest origin with
// the same redirect policy.
func (f *GitHubFetcher) newClient() *http.Client {
	return &http.Client{
		Timeout: githubFetchTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Do not blindly follow redirects: every hop must stay on the
			// allowlisted codeload host over https. A redirect elsewhere is
			// refused.
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing redirect to non-https scheme %q", req.URL.Scheme)
			}
			if !strings.EqualFold(req.URL.Host, f.codeloadHost) {
				return fmt.Errorf("refusing redirect to non-allowlisted host %q", req.URL.Host)
			}
			return nil
		},
	}
}

// ──────────────────────────────────────────────
// Service entry point
// ──────────────────────────────────────────────

// ImportFromGitHub fetches a blueprint from a GitHub repository URL, extracts
// it safely, loads and validates its manifest, and creates + publishes a
// blueprint through the existing service methods. projectID scopes the created
// blueprint ("" = global; the caller is responsible for authorizing a global
// write before calling). The optional token is used for private repos and is
// never stored. When req.Apply is true the blueprint is also applied and, on an
// apply failure, the just-created row is hard-deleted so a retry re-imports
// cleanly (no 409).
func (s *Service) ImportFromGitHub(ctx context.Context, projectID string, req *ImportGitHubRequest) (*Blueprint, error) {
	if req == nil {
		return nil, apperror.NewBadRequest("url is required")
	}
	if req.Apply && projectID == "" {
		return nil, apperror.NewBadRequest("project context required (X-Project-ID header or API token)")
	}

	org, repo, ref, err := parseGitHubURL(req.URL, req.Ref)
	if err != nil {
		return nil, err
	}
	sourceKind, sourceURL, sourceRef := sourceProvenance(org, repo, ref)

	desc, manifest, sourceManifest, err := s.fetchAndLoadManifest(ctx, req)
	if err != nil {
		return nil, err
	}

	return s.importLoaded(ctx, projectID, importPayload{
		desc:           desc,
		manifest:       manifest,
		sourceManifest: sourceManifest,
		sourceKind:     sourceKind,
		sourceURL:      sourceURL,
		sourceRef:      sourceRef,
		origin:         OriginImport,
	}, importOptions{
		apply:              req.Apply,
		modelOverrides:     req.ModelOverrides,
		mergeTypeConflicts: req.MergeTypeConflicts,
	})
}

// importPayload is the already-fetched, already-parsed input to the shared
// create → publish → apply pipeline. GitHub and local/marketplace imports differ
// only in how they obtain this payload.
type importPayload struct {
	desc           *blueprintDescriptor
	manifest       json.RawMessage
	sourceManifest json.RawMessage
	sourceKind     string
	sourceURL      string
	sourceRef      string
	origin         string
}

// importOptions controls the shared import pipeline.
type importOptions struct {
	apply              bool
	modelOverrides     map[string]string
	mergeTypeConflicts bool
	skillProvenance    *SkillProvenance
}

// importLoaded creates (or adopts) a blueprint from a loaded descriptor and,
// when requested, publishes and applies it. This is the single pipeline shared
// by GitHub imports and local/marketplace archive imports — the two sources
// differ only in how they produce the directory and source provenance.
func (s *Service) importLoaded(ctx context.Context, projectID string, payload importPayload, opts importOptions) (*Blueprint, error) {
	if opts.apply && projectID == "" {
		return nil, apperror.NewBadRequest("project context required (X-Project-ID header or API token)")
	}
	if payload.desc == nil {
		return nil, apperror.NewInternal("import payload is missing a blueprint descriptor", nil)
	}
	if payload.origin == "" {
		payload.origin = OriginImport
	}

	var scope *string
	if projectID != "" {
		scope = &projectID
	}

	bp, created, err := s.createOrAdopt(ctx, scope, payload.desc, payload.manifest, payload.sourceManifest, payload.sourceKind, payload.sourceURL, payload.sourceRef, payload.origin)
	if err != nil {
		return nil, err
	}

	adoptedDraft := !created && bp.Status == StatusDraft

	if bp.Status == StatusDraft {
		published, perr := s.PublishBlueprint(ctx, projectID, bp.ID)
		if perr != nil {
			return nil, perr
		}
		bp = published
	}

	if !opts.apply {
		if projectID != "" && len(opts.modelOverrides) > 0 {
			if err := s.repo.UpsertModelOverrides(ctx, projectID, bp.Name, opts.modelOverrides); err != nil {
				return nil, err
			}
		}
		return bp, nil
	}

	applyOpts := ApplyOptions{
		ModelOverrides:     opts.modelOverrides,
		MergeTypeConflicts: opts.mergeTypeConflicts,
		SkillProvenance:    opts.skillProvenance,
	}
	if _, applyErr := s.Apply(ctx, bp.ID, projectID, callerUserID(ctx), applyOpts); applyErr != nil {
		if !created {
			if adoptedDraft {
				if rerr := s.repo.UpdateStatus(ctx, bp.ID, StatusDraft, bp.Checksum); rerr != nil {
					s.log.Error("atomic import: failed to revert adopted draft after apply failure",
						logger.Error(rerr), slog.String("blueprint_id", bp.ID))
					return nil, errors.Join(applyErr, rerr)
				}
			}
			return nil, applyErr
		}
		if claimErr := s.repo.DeletePackClaimsForBlueprint(ctx, bp.ID); claimErr != nil {
			s.log.Error("atomic import rollback: failed to clear blueprint pack claims",
				logger.Error(claimErr), slog.String("blueprint_id", bp.ID))
			return nil, errors.Join(applyErr, claimErr)
		}
		if delErr := s.repo.Delete(ctx, bp.ID); delErr != nil {
			s.log.Error("atomic import rollback: failed to delete blueprint row",
				logger.Error(delErr), slog.String("blueprint_id", bp.ID))
			return nil, errors.Join(applyErr, delErr)
		}
		return nil, applyErr
	}
	return bp, nil
}

// createOrAdopt creates a blueprint for a GitHub import, or — when a (name,
// version) already exists in the same scope — adopts the existing row instead of
// returning a 409 (the permanent conflict behind repeated imports of the same
// repository). A pre-existing draft is refreshed in place; a pre-existing
// published row is reused unchanged. The bool reports whether a new row was
// created (true) or an existing row adopted (false). sourceManifest is the raw
// upstream manifest (pre model-override), used to baseline the update check.
// The token is never involved here and is never logged.
func (s *Service) createOrAdopt(ctx context.Context, scope *string, desc *blueprintDescriptor, manifest, sourceManifest json.RawMessage, sourceKind, sourceURL, sourceRef, origin string) (*Blueprint, bool, error) {
	bp, err := s.CreateBlueprint(ctx, &CreateBlueprintRequest{
		Name:        desc.Name,
		Version:     desc.Version,
		Description: desc.Description,
		Author:      desc.Author,
		ProjectID:   scope,
		Manifest:    manifest,
		SourceKind:  sourceKind,
		SourceURL:   sourceURL,
		SourceRef:   sourceRef,
		// Baseline the update check against the raw upstream content, not the
		// override-applied stored manifest.
		SourceManifestChecksum: canonicalManifestHash(sourceManifest),
		Origin:                 origin,
	})
	if err == nil {
		return bp, true, nil
	}
	if !isConflict(err) {
		return nil, false, err
	}

	var scopeStr string
	if scope != nil {
		scopeStr = *scope
	}
	existing, lookupErr := s.repo.GetByNameVersion(ctx, scopeStr, desc.Name, desc.Version)
	if lookupErr != nil {
		// The existing row could not be resolved; surface the original conflict.
		return nil, false, err
	}

	if existing.Status == StatusDraft {
		existing.Description = desc.Description
		existing.Author = desc.Author
		existing.Manifest = manifest
		existing.Checksum = manifestChecksum(manifest)
		existing.SourceKind = sourceKind
		existing.SourceURL = sourceURL
		existing.SourceRef = sourceRef
		existing.SourceManifestChecksum = canonicalManifestHash(sourceManifest)
		if uerr := s.repo.Update(ctx, existing); uerr != nil {
			return nil, false, uerr
		}
	}
	return existing, false, nil
}

// PreviewFromGitHub performs the SAME fetch + parse + model-override pipeline as
// ImportFromGitHub but creates NOTHING, returning the preview metadata and the
// final manifest JSON so the caller can map agent models before committing.
func (s *Service) PreviewFromGitHub(ctx context.Context, req *ImportGitHubRequest) (*BlueprintPreview, error) {
	if req == nil {
		return nil, apperror.NewBadRequest("url is required")
	}

	desc, manifest, _, err := s.fetchAndLoadManifest(ctx, req)
	if err != nil {
		return nil, err
	}

	// Apply model overrides in-memory (create-nothing): the preview must show
	// the manifest AS IT WILL BE APPLIED, so the caller can map agent models
	// before committing. This mirrors Apply's in-memory override application
	// without persisting anything.
	manifest, err = applyPreviewModelOverrides(manifest, req.ModelOverrides)
	if err != nil {
		return nil, err
	}

	return &BlueprintPreview{
		Name:        desc.Name,
		Version:     desc.Version,
		Description: desc.Description,
		Author:      desc.Author,
		Manifest:    manifest,
	}, nil
}

// applyPreviewModelOverrides unmarshals a pristine manifest, applies the given
// model overrides in memory, and re-marshals it. An empty override map returns
// the pristine bytes unchanged.
func applyPreviewModelOverrides(manifest json.RawMessage, overrides map[string]string) (json.RawMessage, error) {
	if len(overrides) == 0 {
		return manifest, nil
	}
	var m BlueprintManifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, apperror.NewBadRequest("blueprint manifest is not valid JSON: " + err.Error())
	}
	applyModelOverrides(&m, overrides)
	out, err := json.Marshal(m)
	if err != nil {
		return nil, apperror.NewBadRequest("blueprint manifest is not serializable")
	}
	return out, nil
}

// fetchAndLoadManifest parses the GitHub URL, fetches + safely extracts the
// archive, loads + validates the blueprint descriptor, and returns the
// descriptor and the PRISTINE manifest JSON (twice: as the stored manifest and
// as the raw upstream baseline used for update-check comparison). Model
// overrides are NOT applied here — they are applied at apply time (see Apply)
// and/or persisted per-project, so the stored manifest always reflects the raw
// upstream content. Shared by ImportFromGitHub and PreviewFromGitHub.
func (s *Service) fetchAndLoadManifest(ctx context.Context, req *ImportGitHubRequest) (*blueprintDescriptor, json.RawMessage, json.RawMessage, error) {
	org, repo, ref, err := parseGitHubURL(req.URL, req.Ref)
	if err != nil {
		return nil, nil, nil, err
	}

	fetcher := s.fetcher
	if fetcher == nil {
		fetcher = newGitHubFetcher()
	}

	root, cleanup, err := fetcher.Fetch(ctx, org, repo, ref, req.Token)
	if err != nil {
		return nil, nil, nil, err
	}
	defer cleanup()

	desc, err := loadBlueprintDir(os.DirFS(root), ".", repo)
	if err != nil {
		return nil, nil, nil, err
	}

	manifest, err := json.Marshal(desc.BlueprintManifest)
	if err != nil {
		return nil, nil, nil, apperror.NewBadRequest("blueprint manifest is not serializable")
	}
	// sourceManifest is the raw upstream form, kept as the update-check baseline.
	// Because overrides no longer rewrite the stored manifest, the two are
	// identical.
	return desc, manifest, manifest, nil
}

// callerUserID extracts the acting user id from the request context, or "" when
// unavailable (e.g. a service-to-service import without an authenticated user).
func callerUserID(ctx context.Context) string {
	if u := auth.UserFromContext(ctx); u != nil {
		return u.ID
	}
	return ""
}

// ──────────────────────────────────────────────
// URL guard
// ──────────────────────────────────────────────

// parseGitHubURL validates a repository URL and returns org, repo, and ref.
// Only https://github.com/<org>/<repo> is accepted, optionally with a
// /tree/<ref> path and/or a #<ref> fragment. An explicit ref argument wins over
// both. Every other host/scheme is rejected with 400.
func parseGitHubURL(rawURL, refOverride string) (org, repo, ref string, err error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", "", "", apperror.NewBadRequest("url is required")
	}
	u, perr := url.Parse(rawURL)
	if perr != nil || u.Host == "" {
		return "", "", "", apperror.NewBadRequest("invalid GitHub URL: expected https://github.com/<org>/<repo>[#ref]")
	}
	if u.Scheme != "https" {
		return "", "", "", apperror.NewBadRequest("invalid GitHub URL: only https is allowed")
	}
	if u.User != nil {
		return "", "", "", apperror.NewBadRequest("invalid GitHub URL: credentials are not allowed")
	}
	if err := validatePublicHost(u.Hostname()); err != nil {
		return "", "", "", err
	}
	// Exact host match; a port or any other host is rejected.
	if !strings.EqualFold(u.Host, githubHost) {
		return "", "", "", apperror.NewBadRequest("invalid GitHub URL: only github.com is allowed")
	}

	path := strings.Trim(u.Path, "/")
	// modelref:allow — this splits a GitHub URL path into org/repo/ref
	// segments, not a model reference, so modelref.Parse does not apply.
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", apperror.NewBadRequest("invalid GitHub URL: expected https://github.com/<org>/<repo>[#ref]")
	}
	org = parts[0]
	repo = strings.TrimSuffix(parts[1], ".git")
	if !orgRepoRe.MatchString(org) || !orgRepoRe.MatchString(repo) {
		return "", "", "", apperror.NewBadRequest("invalid GitHub URL: malformed org or repo")
	}

	if len(parts) > 2 {
		// Accept /tree/<ref> (and deeper paths, which are part of the ref).
		if parts[2] != "tree" || len(parts) < 4 {
			return "", "", "", apperror.NewBadRequest("invalid GitHub URL: unexpected path")
		}
		ref = strings.Join(parts[3:], "/")
	}
	if frag := u.Fragment; frag != "" {
		ref = frag
	}
	if refOverride != "" {
		ref = refOverride
	}
	if ref == "" {
		ref = "HEAD"
	}
	if !refRe.MatchString(ref) || strings.Contains(ref, "..") || strings.HasPrefix(ref, "/") {
		return "", "", "", apperror.NewBadRequest("invalid GitHub URL: malformed ref")
	}
	return org, repo, ref, nil
}

// sourceProvenance returns the normalized GitHub source provenance for a parsed
// URL: the kind ("github"), the canonical https://github.com/<org>/<repo> URL
// (no ref, no .git), and the ref, with the "HEAD" sentinel normalized to "" so
// an omitted ref means the repository default branch.
func sourceProvenance(org, repo, ref string) (kind, sourceURL, sourceRef string) {
	if ref == "HEAD" {
		ref = ""
	}
	return "github", "https://github.com/" + org + "/" + repo, ref
}

// validatePublicHost rejects hosts that must never be dialed or fetched on
// behalf of a caller: IP literals, localhost, and (for defence in depth) any
// host that resolves to a private/link-local/loopback/metadata range is handled
// by the exact-host allowlist. This is the host-level SSRF guard.
func validatePublicHost(host string) error {
	if host == "" {
		return apperror.NewBadRequest("invalid GitHub URL: missing host")
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return apperror.NewBadRequest("invalid GitHub URL: IP-literal hosts are not allowed")
	}
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") ||
		lower == "metadata" || strings.HasSuffix(lower, ".internal") ||
		strings.HasSuffix(lower, ".local") {
		return apperror.NewBadRequest("invalid GitHub URL: internal hosts are not allowed")
	}
	return nil
}

// ──────────────────────────────────────────────
// Fetch + extract
// ──────────────────────────────────────────────

// Fetch downloads the repository tarball for org/repo at ref, extracts it
// safely underneath a fresh temp directory, and returns the blueprint root
// (the single top-level directory of the archive, when present) plus a cleanup
// function. token, when non-empty, is sent as an Authorization header and is
// never logged.
func (f *GitHubFetcher) Fetch(ctx context.Context, org, repo, ref, token string) (string, func(), error) {
	archiveURL := f.codeloadBaseURL + "/" + org + "/" + repo + "/tar.gz/" + ref

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, archiveURL, nil)
	if err != nil {
		return "", func() {}, apperror.NewInternal("failed to build archive request", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}

	resp, err := f.client.Do(req)
	if err != nil {
		return "", func() {}, fetchFailed("failed to download repository archive", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "", func() {}, fetchFailed("repository or ref not found (private repositories require a token)", nil)
	}
	if resp.StatusCode != http.StatusOK {
		return "", func() {}, fetchFailed(fmt.Sprintf("unexpected HTTP %d from codeload.github.com", resp.StatusCode), nil)
	}

	tmpDir, err := os.MkdirTemp("", "memory-blueprints-import-*")
	if err != nil {
		return "", func() {}, apperror.NewInternal("failed to create temp directory", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	// Cap the download as it streams to disk so a hostile/oversized tarball
	// cannot exhaust memory or disk.
	archiveFile, err := os.CreateTemp(tmpDir, "archive-*.tar.gz")
	if err != nil {
		cleanup()
		return "", func() {}, apperror.NewInternal("failed to create temp archive", err)
	}
	archivePath := archiveFile.Name()
	n, copyErr := io.Copy(archiveFile, io.LimitReader(resp.Body, f.maxArchiveBytes+1))
	closeErr := archiveFile.Close()
	if copyErr != nil {
		cleanup()
		return "", func() {}, fetchFailed("failed to read repository archive", copyErr)
	}
	if closeErr != nil {
		cleanup()
		return "", func() {}, apperror.NewInternal("failed to store repository archive", closeErr)
	}
	if n > f.maxArchiveBytes {
		cleanup()
		return "", func() {}, archiveTooLarge()
	}

	in, err := os.Open(archivePath)
	if err != nil {
		cleanup()
		return "", func() {}, apperror.NewInternal("failed to open repository archive", err)
	}
	defer in.Close()

	extractDir := filepath.Join(tmpDir, "extracted")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		cleanup()
		return "", func() {}, apperror.NewInternal("failed to create extraction directory", err)
	}
	if err := extractTarGzSafe(in, extractDir, f.maxFiles, f.maxExtractBytes); err != nil {
		cleanup()
		return "", func() {}, err
	}

	root, err := findTopLevelDir(extractDir)
	if err != nil {
		cleanup()
		return "", func() {}, apperror.NewBadRequest("invalid repository archive: no blueprint files")
	}
	return root, cleanup, nil
}

// extractTarGzSafe extracts an archive stream under dest, rejecting path
// traversal, absolute paths, links and every special entry (devices, fifos),
// and enforcing entry-count and total-byte caps. PAX metadata headers are
// skipped, not refused: a real GitHub tarball opens with one. It accepts
// gzip-compressed and plain tar streams (the GitHub tarball is gzipped; a
// marketplace canonical bundle may be either).
func extractTarGzSafe(r io.Reader, dest string, maxFiles int, maxBytes int64) error {
	return extractArchiveSafe(r, dest, maxFiles, maxBytes)
}

// ExtractCanonicalTar extracts a marketplace canonical tar (gzipped or plain)
// with the same traversal/link/special-entry and size limits as a GitHub import.
// The caller owns dest and is responsible for removing it.
func ExtractCanonicalTar(r io.Reader, dest string) error {
	return extractArchiveSafe(r, dest, maxArchiveFiles, maxExtractedBytes)
}

func extractArchiveSafe(r io.Reader, dest string, maxFiles int, maxBytes int64) error {
	br := bufio.NewReader(r)
	var stream io.Reader = br
	if magic, err := br.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return apperror.NewBadRequest("invalid archive: not a gzip stream")
		}
		defer gz.Close()
		stream = gz
	}

	tr := tar.NewReader(stream)
	entries := 0
	var total int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return apperror.NewBadRequest("invalid archive: corrupt tar")
		}

		// A PAX metadata header is not a file. GitHub's codeload tarballs open
		// with a global one — a `pax_global_header` entry carrying the commit id
		// — and archive/tar hands it back from Next() like any other entry, so a
		// strict type switch refused every real GitHub import as a "non-regular
		// entry". Skipping it before the name checks keeps the file budget for
		// files and writes nothing: a per-file (TypeXHeader) record is consumed
		// by archive/tar itself, and this covers both shapes if that changes.
		// Devices, fifos and every other special entry stay refused below.
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}

		name := strings.TrimPrefix(filepath.Clean(hdr.Name), string(os.PathSeparator))
		name = strings.TrimPrefix(name, "./")
		if name == "" || name == "." {
			continue
		}
		// Reject absolute paths and any traversal outside the extraction root.
		if filepath.IsAbs(hdr.Name) || !filepath.IsLocal(name) {
			return apperror.NewBadRequest("unsafe archive: path traversal")
		}
		target := filepath.Join(dest, name)
		if target != dest && !strings.HasPrefix(target, dest+string(os.PathSeparator)) {
			return apperror.NewBadRequest("unsafe archive: path traversal")
		}

		entries++
		if entries > maxFiles {
			return archiveTooLarge()
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return apperror.NewInternal("failed to create archive directory", err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 {
				return apperror.NewBadRequest("unsafe archive: negative entry size")
			}
			total += hdr.Size
			if total > maxBytes {
				return archiveTooLarge()
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return apperror.NewInternal("failed to create archive parent directory", err)
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return apperror.NewInternal("failed to create extracted file", err)
			}
			if _, err := io.Copy(out, io.LimitReader(tr, hdr.Size)); err != nil { //nolint:gosec
				_ = out.Close()
				return apperror.NewInternal("failed to write extracted file", err)
			}
			if err := out.Close(); err != nil {
				return apperror.NewInternal("failed to close extracted file", err)
			}
		case tar.TypeSymlink, tar.TypeLink:
			// No links at all: an escaping symlink/hardlink is the classic
			// archive-escape vector.
			return apperror.NewBadRequest("unsafe archive: links are not allowed")
		default:
			// Char/block devices, fifos and every other non-regular entry are
			// refused rather than silently skipped: a canonical bundle is
			// files and directories only.
			return apperror.NewBadRequest("unsafe archive: non-regular entries are not allowed")
		}
	}
	return nil
}

// findTopLevelDir returns the single subdirectory of dir (GitHub tarballs wrap
// their contents in <repo>-<ref>/), or dir itself when there is not exactly one.
func findTopLevelDir(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(dir, e.Name()))
		}
	}
	if len(dirs) == 1 {
		return dirs[0], nil
	}
	return dir, nil
}

// ──────────────────────────────────────────────
// Manifest loading
// ──────────────────────────────────────────────

// blueprintDescriptor is a BlueprintManifest plus the blueprint-record metadata
// (name/version/description/author) derived from the imported repository. The
// embedded manifest fields are inlined on JSON/YAML decode.
type blueprintDescriptor struct {
	Name        string `json:"name,omitempty"`
	Version     string `json:"version,omitempty"`
	Description string `json:"description,omitempty"`
	Author      string `json:"author,omitempty"`
	BlueprintManifest
}

// loadBlueprintDir loads a validated blueprint descriptor from a blueprint
// directory within fsys. A repo-root manifest file wins; otherwise the
// optional project.yaml metadata (name/version/description/author) is read and
// the `memory blueprints` directory layout is loaded. fallbackName is used as
// the blueprint name when the contents carry none (e.g. a seed-only blueprint).
func loadBlueprintDir(fsys fs.FS, dir, fallbackName string) (*blueprintDescriptor, error) {
	for _, name := range manifestFileNames {
		data, err := fs.ReadFile(fsys, path.Join(dir, name))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, apperror.NewBadRequest("failed to read blueprint manifest")
		}
		var desc blueprintDescriptor
		if err := decodeManifestFile(name, data, &desc); err != nil {
			return nil, apperror.NewBadRequest("invalid blueprint manifest: " + err.Error())
		}
		if err := finalizeDescriptor(&desc, fallbackName); err != nil {
			return nil, err
		}
		return &desc, nil
	}
	return loadBlueprintLayout(fsys, dir, fallbackName)
}

// loadBlueprintLayout loads the `memory blueprints` directory layout:
// schemas/ (or packs/) packs, agents/, skills/<name>/SKILL.md, and
// seed/{objects,relationships}/*.jsonl. An optional project.yaml supplies
// record metadata (name/version/description/author) for packs that carry no
// schema file (pure-agent blueprints).
func loadBlueprintLayout(fsys fs.FS, dir, fallbackName string) (*blueprintDescriptor, error) {
	desc := &blueprintDescriptor{}

	// Optional project.yaml metadata: name/version/description/author only.
	if b, err := fs.ReadFile(fsys, path.Join(dir, "project.yaml")); err == nil {
		var pf blueprintProjectFile
		if yaml.Unmarshal(b, &pf) == nil {
			desc.Name = pf.Name
			desc.Version = pf.Version
			desc.Description = pf.Description
			desc.Author = pf.Author
		}
	}

	packs, err := loadPackDir(fsys, resolveSchemasDir(fsys, dir))
	if err != nil {
		return nil, err
	}
	desc.Packs = packs

	agents, err := loadAgentDir(fsys, path.Join(dir, "agents"))
	if err != nil {
		return nil, err
	}
	desc.Agents = agents

	skills, err := loadSkillDir(fsys, path.Join(dir, "skills"))
	if err != nil {
		return nil, err
	}
	desc.Skills = skills

	objects, err := loadSeedObjects(fsys, path.Join(dir, "seed", "objects"))
	if err != nil {
		return nil, err
	}
	rels, err := loadSeedRelationships(fsys, path.Join(dir, "seed", "relationships"))
	if err != nil {
		return nil, err
	}
	if len(objects) > 0 || len(rels) > 0 {
		desc.Seed = &SeedManifest{Objects: objects, Relationships: rels}
	}

	if err := finalizeDescriptor(desc, fallbackName); err != nil {
		return nil, err
	}
	return desc, nil
}

// blueprintProjectFile is the optional metadata block of a blueprint directory
// (project.yaml). It supplies name/version/description/author for packs that
// carry no schema file (pure-agent blueprints).
type blueprintProjectFile struct {
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Description string `yaml:"description"`
	Author      string `yaml:"author"`
}

// finalizeDescriptor derives missing record metadata and validates the manifest.
func finalizeDescriptor(desc *blueprintDescriptor, fallbackName string) error {
	if len(desc.Packs) == 0 && len(desc.Agents) == 0 && len(desc.Skills) == 0 && desc.Seed == nil {
		return apperror.NewBadRequest("invalid blueprint: repository contains no blueprint files")
	}
	for i := range desc.Packs {
		p := &desc.Packs[i]
		if p.Name == "" || p.Version == "" || len(p.ObjectTypes) == 0 {
			return apperror.NewBadRequest("invalid blueprint manifest: each pack requires name, version, and objectTypes")
		}
	}
	for i := range desc.Agents {
		if desc.Agents[i].Name == "" {
			return apperror.NewBadRequest("invalid blueprint manifest: each agent requires a name")
		}
	}
	if desc.Name == "" {
		switch {
		case len(desc.Packs) > 0:
			desc.Name = desc.Packs[0].Name
			desc.Version = desc.Packs[0].Version
			desc.Description = desc.Packs[0].Description
			desc.Author = desc.Packs[0].Author
		case len(desc.Agents) > 0:
			desc.Name = desc.Agents[0].Name
		case len(desc.Skills) > 0:
			desc.Name = desc.Skills[0].Name
		default:
			desc.Name = fallbackName
		}
	}
	if desc.Version == "" {
		desc.Version = "1.0.0"
	}
	if desc.Name == "" || desc.Version == "" {
		return apperror.NewBadRequest("invalid blueprint: could not determine a name and version")
	}
	return nil
}

// resolveSchemasDir prefers schemas/ and falls back to packs/.
func resolveSchemasDir(fsys fs.FS, dir string) string {
	schemasDir := path.Join(dir, "schemas")
	if info, err := fs.Stat(fsys, schemasDir); err == nil && info.IsDir() {
		return schemasDir
	}
	return path.Join(dir, "packs")
}

// loadPackDir parses every *.json|*.yaml|*.yml pack file in dir.
func loadPackDir(fsys fs.FS, dir string) ([]PackManifest, error) {
	paths, err := listDataFiles(fsys, dir)
	if err != nil {
		return nil, err
	}
	var packs []PackManifest
	for _, p := range paths {
		var pack PackManifest
		if err := decodeDataFile(fsys, p, &pack); err != nil {
			return nil, apperror.NewBadRequest("invalid pack " + path.Base(p) + ": " + err.Error())
		}
		packs = append(packs, pack)
	}
	return packs, nil
}

// loadAgentDir parses every *.json|*.yaml|*.yml agent file in dir.
func loadAgentDir(fsys fs.FS, dir string) ([]AgentManifest, error) {
	paths, err := listDataFiles(fsys, dir)
	if err != nil {
		return nil, err
	}
	var agents []AgentManifest
	for _, p := range paths {
		var a AgentManifest
		if err := decodeDataFile(fsys, p, &a); err != nil {
			return nil, apperror.NewBadRequest("invalid agent " + path.Base(p) + ": " + err.Error())
		}
		agents = append(agents, a)
	}
	return agents, nil
}

// loadSkillDir walks each <name>/ subdirectory under dir with the shared skill
// bundle walker, so a blueprint skill and a CLI-imported skill are parsed by
// exactly the same rules: `name` must equal the directory name, symlinks and
// non-regular entries are rejected, modes are normalised, and the caps apply.
// A malformed skill fails the import instead of being skipped.
func loadSkillDir(fsys fs.FS, dir string) ([]SkillManifest, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, apperror.NewBadRequest("failed to read skills directory")
	}
	var out []SkillManifest
	for _, e := range entries {
		name := e.Name()
		// A symlinked skill directory is skipped, not followed: the walker
		// refuses symlinks inside a bundle, and following one here would make
		// the imported content depend on where the repository was checked out.
		if e.Type()&fs.ModeSymlink != 0 {
			slog.Default().Warn("skipping symlinked skill directory",
				slog.String("skills_dir", dir), slog.String("entry", name))
			continue
		}
		if !e.IsDir() {
			continue
		}
		// A subdirectory without SKILL.md is not a skill (README directories,
		// scratch folders). Skip it with a warning rather than failing the whole
		// blueprint import; a directory that DOES have SKILL.md is validated
		// strictly by the walker.
		if _, statErr := fs.Stat(fsys, path.Join(dir, name, skills.SkillDirFile)); statErr != nil {
			slog.Default().Warn("skipping directory without SKILL.md",
				slog.String("skills_dir", dir), slog.String("entry", name))
			continue
		}
		bundle, warnings, err := skills.WalkSkillDir(fsys, path.Join(dir, name))
		if err != nil {
			return nil, apperror.NewValidationf("invalid skill %s: %v", name, err)
		}
		for _, w := range warnings {
			slog.Default().Warn("skill bundle warning", slog.String("skill", e.Name()), slog.String("warning", w))
		}
		files := make([]SkillFileManifest, 0, len(bundle.Files))
		for _, f := range bundle.Files {
			files = append(files, SkillFileManifest{Path: f.Path, Content: f.Content, Mode: f.Mode})
		}
		sm := SkillManifest{
			Name:          bundle.Frontmatter.Name,
			Description:   bundle.Frontmatter.Description,
			Content:       bundle.Body,
			License:       bundle.Frontmatter.License,
			Compatibility: bundle.Frontmatter.Compatibility,
			AllowedTools:  bundle.Frontmatter.AllowedTools,
			Files:         &files,
		}
		if len(bundle.Frontmatter.Metadata) > 0 {
			sm.Metadata = make(map[string]any, len(bundle.Frontmatter.Metadata))
			for k, v := range bundle.Frontmatter.Metadata {
				sm.Metadata[k] = v
			}
		}
		out = append(out, sm)
	}
	return out, nil
}

// loadSeedObjects parses every *.jsonl file in dir into SeedObjectRecord values.
func loadSeedObjects(fsys fs.FS, dir string) ([]SeedObjectRecord, error) {
	var out []SeedObjectRecord
	err := eachJSONLine(fsys, dir, func(line []byte) error {
		var rec SeedObjectRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return err
		}
		if rec.Type == "" {
			return fmt.Errorf("seed object requires a type")
		}
		out = append(out, rec)
		return nil
	})
	return out, err
}

// loadSeedRelationships parses every *.jsonl file in dir into
// SeedRelationshipRecord values.
func loadSeedRelationships(fsys fs.FS, dir string) ([]SeedRelationshipRecord, error) {
	var out []SeedRelationshipRecord
	err := eachJSONLine(fsys, dir, func(line []byte) error {
		var rec SeedRelationshipRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return err
		}
		if rec.Type == "" || rec.SrcKey == "" || rec.DstKey == "" {
			return fmt.Errorf("seed relationship requires type, srcKey, and dstKey")
		}
		out = append(out, rec)
		return nil
	})
	return out, err
}

// ──────────────────────────────────────────────
// Decode helpers
// ──────────────────────────────────────────────

// listDataFiles returns the sorted *.json|*.yaml|*.yml files directly under
// dir. A missing directory is not an error.
func listDataFiles(fsys fs.FS, dir string) ([]string, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, apperror.NewBadRequest("failed to read blueprint directory")
	}
	var paths []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch strings.ToLower(path.Ext(e.Name())) {
		case ".json", ".yaml", ".yml":
			paths = append(paths, path.Join(dir, e.Name()))
		}
	}
	return paths, nil
}

// decodeDataFile decodes a JSON or YAML file into v. YAML is round-tripped
// through JSON so the camelCase manifest field names decode uniformly.
func decodeDataFile(fsys fs.FS, p string, v any) error {
	data, err := fs.ReadFile(fsys, p)
	if err != nil {
		return err
	}
	return decodeManifestFile(p, data, v)
}

func decodeManifestFile(p string, data []byte, v any) error {
	if strings.EqualFold(path.Ext(p), ".json") {
		return json.Unmarshal(data, v)
	}
	var raw any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return err
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// eachJSONLine reads every *.jsonl file in dir and invokes fn for each
// non-empty line. A missing directory is not an error.
func eachJSONLine(fsys fs.FS, dir string, fn func([]byte) error) error {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return apperror.NewBadRequest("failed to read seed directory")
	}
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(path.Ext(e.Name()), ".jsonl") {
			continue
		}
		data, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return apperror.NewBadRequest("failed to read seed file " + e.Name())
		}
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
			if line == "" {
				continue
			}
			if err := fn([]byte(line)); err != nil {
				return apperror.NewBadRequest("invalid seed record in " + e.Name() + ": " + err.Error())
			}
		}
	}
	return nil
}

// ──────────────────────────────────────────────
// Error helpers (status mapping)
// ──────────────────────────────────────────────

// archiveTooLarge maps archive/extraction limit breaches to HTTP 413.
func archiveTooLarge() *apperror.Error {
	return apperror.New(http.StatusRequestEntityTooLarge, "archive_too_large", "blueprint archive exceeds the size limit")
}

// fetchFailed maps outbound fetch failures (including a redirect off the
// allowlist) to HTTP 502. Constructed directly (rather than via
// WithInternal) so call sites do not grow the apperror Style A lint-ratchet
// count, mirroring apperror.NewDatabase/NewValidation.
func fetchFailed(message string, err error) *apperror.Error {
	return &apperror.Error{
		HTTPStatus: http.StatusBadGateway,
		Code:       "fetch_failed",
		Message:    message,
		Internal:   err,
	}
}

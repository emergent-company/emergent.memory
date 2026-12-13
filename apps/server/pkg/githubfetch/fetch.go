// Package githubfetch downloads and safely extracts an archive for an import.
// It exists so more than one domain can fetch content without importing another
// domain: blueprints own blueprint manifests, skills own skill bundles.
//
// It has two entry points, with deliberately different rules. Fetcher is the
// GitHub one: a codeload origin fixed by deployment configuration
// (GITHUB_CODELOAD_BASE_URL, default codeload.github.com), an https redirect
// policy bound to that origin's host, a bounded download, and an extraction that
// refuses symlinks and every non-regular entry. ArchiveFetcher serves the generic
// form — a caller-supplied .zip or .tar.gz URL — and is therefore reachable only
// through an operator allowlist, guarded by internal/outbound.
//
// Both are domain-neutral: they return the path of the extracted tree (and a
// cleanup function) and leave manifest and bundle parsing to the caller.
package githubfetch

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// GitHub tarball fetch limits. These bound the resources a single fetch can
// consume: the compressed download, the total uncompressed bytes, and the
// number of archive entries. Exceeding any of them aborts the fetch with 413.
//
// They are exported because a caller that can see the archive's contents before
// downloading it — the skill import plan reads the repository tree — has to
// predict the same refusal instead of promising an install the fetch then
// answers 413 for. The compressed size is the exception: it is only known once
// the archive is downloaded, so no plan can predict it.
const (
	MaxArchiveBytes   int64 = 50 << 20  // 50 MiB compressed tarball
	MaxExtractedBytes int64 = 200 << 20 // 200 MiB total uncompressed
	MaxArchiveFiles         = 20000

	fetchTimeout = 60 * time.Second

	codeloadHost = "codeload.github.com"
)

// codeloadBaseURL is the only origin the server is allowed to download a
// repository tarball from.
const codeloadBaseURL = "https://codeload.github.com"

// OrgRepoRe constrains GitHub org and repo path segments. Ref characters are
// validated separately (they may contain '/', e.g. refs/tags/v1).
var OrgRepoRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// RefRe constrains a git ref used in the codeload path so it cannot smuggle
// path separators, traversal, query or fragment delimiters.
var RefRe = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)

// Config is the injectable configuration of a Fetcher. The zero value is the
// production configuration: codeload.github.com over https, a 60 s bound, and
// the documented limits. Production code calls New; a test builds a Fetcher
// with a non-zero Config to bind it to an httptest server.
type Config struct {
	// BaseURL is the origin the tarball is requested from. Empty means
	// https://codeload.github.com.
	BaseURL string
	// AllowedHost is the only host the request URL and every redirect may
	// reach. Empty means codeload.github.com. A test sets it to the httptest
	// server's host; production leaves it empty so the rule cannot be widened.
	AllowedHost string
	// Client supplies the transport (and cookie jar) for the request. Empty
	// means http.DefaultTransport. The fetcher always applies its own timeout
	// and redirect policy, so an injected client cannot widen either.
	Client *http.Client
	// MaxArchiveBytes caps the compressed download. Zero means 50 MiB.
	MaxArchiveBytes int64
	// MaxExtractedBytes caps the total uncompressed bytes. Zero means 200 MiB.
	MaxExtractedBytes int64
	// MaxFiles caps the number of archive entries. Zero means 20000.
	MaxFiles int
}

// Fetcher downloads and safely extracts a GitHub repository tarball. All fields
// are injectable through Config so tests can point the fetch at an httptest
// server and tighten the limits; production uses New.
type Fetcher struct {
	client          *http.Client
	baseURL         string
	allowedHost     string
	maxArchiveBytes int64
	maxExtractBytes int64
	maxFiles        int
}

// New returns the production fetcher: no redirects to hosts other than the
// production codeload host, a 60 s bound, and the documented limits.
func New() *Fetcher {
	return NewWith(Config{})
}

// NewWith returns a fetcher built from cfg. Empty fields keep their production
// value, so the zero Config is the same fetcher New returns.
func NewWith(cfg Config) *Fetcher {
	if cfg.BaseURL == "" {
		cfg.BaseURL = codeloadBaseURL
	}
	if cfg.AllowedHost == "" {
		cfg.AllowedHost = codeloadHost
	}
	if cfg.MaxArchiveBytes == 0 {
		cfg.MaxArchiveBytes = MaxArchiveBytes
	}
	if cfg.MaxExtractedBytes == 0 {
		cfg.MaxExtractedBytes = MaxExtractedBytes
	}
	if cfg.MaxFiles == 0 {
		cfg.MaxFiles = MaxArchiveFiles
	}
	f := &Fetcher{
		baseURL:         cfg.BaseURL,
		allowedHost:     cfg.AllowedHost,
		maxArchiveBytes: cfg.MaxArchiveBytes,
		maxExtractBytes: cfg.MaxExtractedBytes,
		maxFiles:        cfg.MaxFiles,
	}
	f.client = f.newClient(cfg.Client)
	return f
}

// newClient builds the outbound HTTP client with the redirect allowlist policy
// and the fetch timeout applied on top of the caller's transport. The timeout
// and the redirect rule are the fetcher's, never the injected client's: a test
// client may trust an httptest TLS certificate, but cannot widen either bound.
func (f *Fetcher) newClient(base *http.Client) *http.Client {
	c := &http.Client{Transport: http.DefaultTransport}
	if base != nil {
		c.Transport = base.Transport
		c.Jar = base.Jar
	}
	c.Timeout = fetchTimeout
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Do not blindly follow redirects: every hop must stay on the
		// allowlisted codeload host over https. A redirect elsewhere is
		// refused.
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("refusing redirect to non-https scheme %q", req.URL.Scheme)
		}
		if !strings.EqualFold(req.URL.Host, f.allowedHost) {
			return fmt.Errorf("refusing redirect to non-allowlisted host %q", req.URL.Host)
		}
		return nil
	}
	return c
}

// Fetch downloads the repository tarball for org/repo at ref, extracts the
// subtree at repoPath underneath a fresh temp directory, and returns that
// subtree's root plus a cleanup function. repoPath is repository-relative and
// "" means the whole repository, which returns the archive's single top-level
// directory (when present) exactly as it always has.
//
// Scoping to a subtree is what lets a repository with a symlink anywhere outside
// the requested path still be imported: entries outside repoPath are ignored
// rather than refused, so a vendored tree, a `latest -> v2` docs link or a
// `LICENSE -> ../LICENSE` elsewhere in the repository cannot block installing
// one skill. Every entry inside repoPath keeps the strict rules — links,
// non-regular entries, absolute/traversal paths, and the caps are all still
// enforced there. An unsafe path anywhere is still refused rather than
// extracted, and the whole-repository caller (repoPath "") sees exactly today's
// behaviour.
//
// token, when non-empty, is sent as an Authorization header and is never
// logged.
//
// The request URL is checked against the allowlisted host before any request is
// made, so a fetch pointed at any other origin is refused rather than dialled.
func (f *Fetcher) Fetch(ctx context.Context, org, repo, ref, token, repoPath string) (string, func(), error) {
	prefix, err := normalizeRepoPrefix(repoPath)
	if err != nil {
		return "", func() {}, err
	}

	archiveURL := f.baseURL + "/" + org + "/" + repo + "/tar.gz/" + ref

	u, err := url.Parse(archiveURL)
	if err != nil {
		return "", func() {}, fetchFailed("invalid repository archive URL", err)
	}
	if !strings.EqualFold(u.Host, f.allowedHost) {
		return "", func() {}, fetchFailed(fmt.Sprintf("refusing to fetch from non-allowlisted host %q", u.Host), nil)
	}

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
	if err := extractArchiveScoped(in, extractDir, f.maxFiles, f.maxExtractBytes, prefix); err != nil {
		cleanup()
		return "", func() {}, err
	}

	root, err := findTopLevelDir(extractDir)
	if err != nil {
		cleanup()
		return "", func() {}, apperror.NewBadRequest("invalid repository archive: no blueprint files")
	}
	if prefix != "" {
		// The requested subtree lives under the archive's wrapper directory
		// (`<repo>-<ref>/`), so it is the wrapper root plus the prefix. A
		// prefix with nothing extracted under it is the caller's error, not an
		// empty install: the archive was read successfully and did not contain
		// the path the plan named.
		root = filepath.Join(root, filepath.FromSlash(prefix))
		if info, statErr := os.Stat(root); statErr != nil || !info.IsDir() {
			cleanup()
			return "", func() {}, apperror.NewBadRequest(fmt.Sprintf(
				"invalid repository archive: no files under %q", prefix))
		}
	}
	return root, cleanup, nil
}

// normalizeRepoPrefix validates the repository-relative subtree a caller wants
// extracted. "" (and ".") mean the whole repository. A prefix is a directory
// path inside the repository, so an absolute path or one with a ".." segment is
// refused before any request is made rather than resolved.
func normalizeRepoPrefix(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
		return "", invalidRepoPrefix(p)
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", invalidRepoPrefix(p)
	}
	return cleaned, nil
}

// invalidRepoPrefix names the path in the refusal, because the caller's own
// string is the only thing it can act on.
func invalidRepoPrefix(p string) *apperror.Error {
	return apperror.NewBadRequest(fmt.Sprintf(
		"invalid repository path %q: it must be a relative path inside the repository", p))
}

// ExtractArchive extracts a tar or tar.gz stream under dest with the production
// GitHub-import limits: path traversal, links and every non-regular entry are
// refused, and entry-count and total-byte caps apply. The caller owns dest and
// is responsible for removing it. It exists for a consumer that already holds
// the archive bytes (a marketplace canonical bundle) rather than a URL.
func ExtractArchive(r io.Reader, dest string) error {
	return extractArchiveSafe(r, dest, MaxArchiveFiles, MaxExtractedBytes)
}

// ExtractArchiveFile extracts an archive already downloaded to path under dest.
// Unlike ExtractArchive it dispatches on the file's content — zip magic,
// otherwise the tar path, which accepts gzip-compressed and plain tar — so a
// caller that streams its bytes to disk while hashing them (a marketplace or
// well-known artifact, verified against an advertised digest before anything is
// extracted) gets the same behaviour ArchiveFetcher applies to a downloaded
// archive, without holding it in memory. The caps are the production import
// limits, and the caller owns dest.
func ExtractArchiveFile(path, dest string) error {
	return extractFileSafe(path, dest, MaxArchiveFiles, MaxExtractedBytes)
}

// extractArchiveSafe extracts a whole archive stream under dest. It is the
// whole-repository form of extractArchiveScoped: every entry is in scope.
func extractArchiveSafe(r io.Reader, dest string, maxFiles int, maxBytes int64) error {
	return extractArchiveScoped(r, dest, maxFiles, maxBytes, "")
}

// extractArchiveScoped extracts an archive stream under dest, rejecting path
// traversal, absolute paths, links and every special entry (devices, fifos) in
// scope, and enforcing entry-count and total-byte caps over what it extracts.
// prefix is a repository-relative subtree ("" = the whole archive); an entry
// outside it is ignored, so a link elsewhere in the repository does not block an
// import that does not name it.
//
// Every entry's path is still checked for absolute/traversal names before the
// scope test: a hostile entry is refused wherever it sits in the archive, not
// silently skipped because the caller asked for another subtree.
//
// A codeload archive wraps every entry in one `<repo>-<ref>/` directory, which a
// caller's prefix never names, so the scope comparison strips exactly one
// leading segment (see repoRelativeEntryPath).
//
// PAX metadata headers are skipped, not refused: a real GitHub tarball opens
// with one. It accepts gzip-compressed and plain tar streams (the GitHub tarball
// is gzipped; a marketplace canonical bundle may be either).
func extractArchiveScoped(r io.Reader, dest string, maxFiles int, maxBytes int64, prefix string) error {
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
		target, ok, err := archiveEntryTarget(dest, hdr.Name)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if !withinRepoPrefix(repoRelativeEntryPath(hdr.Name), prefix) {
			// Out of scope: nothing is written and nothing counts against the
			// caps. The path checks above still applied, so a traversal or an
			// absolute name cannot hide out here.
			continue
		}

		entries++
		if entries > maxFiles {
			return archiveTooLarge()
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := checkEntryCollision(dest, target, hdr.Name, true); err != nil {
				return err
			}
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
			if err := checkEntryCollision(dest, target, hdr.Name, false); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return apperror.NewInternal("failed to create archive parent directory", err)
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, extractedFileMode(fs.FileMode(hdr.Mode)))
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
			// No links at all in scope: an escaping symlink/hardlink is the
			// classic archive-escape vector. The refusal names the entry so the
			// caller can say which path in the archive caused it.
			return unsafeArchiveEntry("link", hdr.Name)
		default:
			// Char/block devices, fifos and every other non-regular entry are
			// refused rather than silently skipped: a canonical bundle is
			// files and directories only.
			return unsafeArchiveEntry("non-regular entry", hdr.Name)
		}
	}
	return nil
}

// repoRelativeEntryPath maps one archive entry name to the repository-relative
// path the scope comparison uses. A codeload tarball wraps every entry in a
// single `<repo>-<ref>/` directory; a caller's prefix names a path inside that
// wrapper, so exactly one leading segment is removed. The wrapper's own entry
// (`repo-HEAD/`, or the bare `repo-HEAD`) maps to "", which is outside every
// non-empty prefix.
func repoRelativeEntryPath(rawName string) string {
	name := filepath.ToSlash(strings.TrimPrefix(filepath.Clean(rawName), string(os.PathSeparator)))
	name = strings.TrimPrefix(name, "./")
	if i := strings.IndexByte(name, '/'); i >= 0 {
		return name[i+1:]
	}
	return ""
}

// withinRepoPrefix reports whether rel is the prefix itself or under it. An
// empty prefix is the whole repository, so every entry is in scope.
func withinRepoPrefix(rel, prefix string) bool {
	if prefix == "" {
		return true
	}
	return rel == prefix || strings.HasPrefix(rel, prefix+"/")
}

// archiveEntryTarget resolves one archive entry name to the path it may be
// written to under dest, refusing absolute names and any traversal outside dest.
// ok is false for an entry that names the extraction root itself ("" or "."),
// which is skipped rather than refused. Both the tar and the zip extractor go
// through it, so the one rule cannot drift between the two formats.
func archiveEntryTarget(dest, rawName string) (target string, ok bool, err error) {
	name := strings.TrimPrefix(filepath.Clean(rawName), string(os.PathSeparator))
	name = strings.TrimPrefix(name, "./")
	if name == "" || name == "." {
		return "", false, nil
	}
	if filepath.IsAbs(rawName) || !filepath.IsLocal(name) {
		return "", false, apperror.NewBadRequest(fmt.Sprintf("unsafe archive: path %q escapes the extraction root", rawName))
	}
	target = filepath.Join(dest, name)
	if target != dest && !strings.HasPrefix(target, dest+string(os.PathSeparator)) {
		return "", false, apperror.NewBadRequest(fmt.Sprintf("unsafe archive: path %q escapes the extraction root", rawName))
	}
	return target, true, nil
}

// checkEntryCollision refuses an entry whose target collides with an entry of a
// different type: a directory where this entry is a file, a file where it is a
// directory, or an ancestor that is a file. Such an archive is malformed, so the
// caller gets the bad-archive 400 instead of the 500 the failed syscall would
// otherwise raise; a hostile archive must not shape a 500. A same-type duplicate
// is allowed, last extraction wins.
//
// Both the tar and the zip extractor go through it, so the rule cannot drift
// between the two formats (the zip path grew it first, in #1734).
func checkEntryCollision(dest, target, name string, wantDir bool) error {
	// Walk the ancestors of target from dest downwards. MkdirAll creates the
	// missing levels, so a missing ancestor is not a collision — but the first
	// one that exists and is not a directory is, including one that is not the
	// direct parent (a/b/c under a file a), where MkdirAll fails with ENOTDIR.
	// Walking downwards rather than statting the parent directly is what keeps
	// that case a 400: statting "a/b" under a file "a" returns ENOTDIR, which
	// would otherwise look like an internal failure.
	rel, err := filepath.Rel(dest, filepath.Dir(target))
	if err != nil {
		return apperror.NewInternal("failed to inspect archive entry", err)
	}
	if rel != "." {
		cur := dest
		for _, part := range strings.Split(rel, string(os.PathSeparator)) {
			cur = filepath.Join(cur, part)
			info, err := os.Lstat(cur)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					break // no deeper ancestor exists; MkdirAll creates them
				}
				return apperror.NewInternal("failed to inspect archive entry", err)
			}
			if !info.IsDir() {
				return invalidArchiveCollision(name)
			}
		}
	}

	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return apperror.NewInternal("failed to inspect archive entry", err)
	}
	if info.IsDir() != wantDir {
		return invalidArchiveCollision(name)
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

// CodeArchiveTooLarge is the error code a cap breach carries. It is exported so
// a caller that predicts a breach before downloading (the skill import plan)
// answers with the exact classification the fetch would, rather than inventing a
// lookalike.
const CodeArchiveTooLarge = "archive_too_large"

// ArchiveTooLargef returns the 413 a cap breach carries, with a message the
// caller can make specific (which candidate, which cap, how much over). Both
// fetchers and a plan that predicts their refusal use it, so the status and code
// cannot drift.
func ArchiveTooLargef(format string, args ...any) *apperror.Error {
	return apperror.New(http.StatusRequestEntityTooLarge, CodeArchiveTooLarge, fmt.Sprintf(format, args...))
}

// archiveTooLarge maps archive/extraction limit breaches to HTTP 413. The
// message is format- and consumer-neutral because both the GitHub tarball and a
// generic archive source reach it.
func archiveTooLarge() *apperror.Error {
	return ArchiveTooLargef("archive exceeds the size limit")
}

// unsafeArchiveEntry names the offending entry, so a refusal says which path in
// the archive caused it — the one thing a caller can act on.
func unsafeArchiveEntry(kind, name string) *apperror.Error {
	return apperror.NewBadRequest(fmt.Sprintf("unsafe archive: %s %q is not allowed", kind, name))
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

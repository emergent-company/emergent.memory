package githubfetch

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/internal/outbound"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// The generic archive form of a fetch: a caller-supplied URL serving a `.zip` or
// a `.tar.gz`, used for skill import sources that are not a GitHub repository.
//
// It deliberately shares nothing with the codeload rule above it. Fetch/Fetcher
// stay codeload-only and unchanged, because a blueprint import must not become
// pointable at any other origin; this fetcher can be pointed at an operator-
// named host, and it buys that with two guards it does not implement itself:
//
//   - the operator allowlist (SKILL_IMPORT_ALLOWED_HOSTS, read from
//     internal/config SkillsConfig.ImportPolicy). Empty means every archive URL
//     is refused 400 naming the setting.
//   - internal/outbound: ValidateURL before the request, and a client built by
//     outbound.NewClientWithTransport so the dial-time address check and the
//     redirect policy are the shared ones. No second SSRF check is written here.
//
// The extraction reuses the same tar extractor, caps and refusals as the GitHub
// tarball (absolute/traversal names, links, non-regular entries, entry count,
// total extracted bytes), and adds the zip equivalent of each.

// ArchiveConfig is the injectable configuration of an ArchiveFetcher.
//
// Policy is required: its AllowedHosts is the operator allowlist, so the zero
// Policy refuses every archive. The limits default to the GitHub tarball's
// values (50 MiB compressed, 200 MiB extracted, 20000 entries, 60 s), so an
// archive source cannot consume more of the server than a repository tarball.
type ArchiveConfig struct {
	// Policy is the outbound policy for every archive hop. AllowedHosts is the
	// SKILL_IMPORT_ALLOWED_HOSTS allowlist; empty refuses every URL.
	Policy outbound.Policy
	// MaxArchiveBytes caps the compressed download, enforced while streaming.
	// Zero means the shared 50 MiB.
	MaxArchiveBytes int64
	// MaxExtractedBytes caps the total uncompressed bytes. Zero means the
	// shared 200 MiB.
	MaxExtractedBytes int64
	// MaxFiles caps the number of archive entries. Zero means the shared 20000.
	MaxFiles int
	// Timeout bounds the whole transfer. Zero means the shared 60 s.
	Timeout time.Duration
	// Transport is the base transport the shared guard wraps (see
	// outbound.NewClientWithTransport). A test supplies one that trusts an
	// httptest TLS certificate, or one that fails the test if it is dialled;
	// production leaves it nil. It cannot widen the address or redirect policy.
	Transport *http.Transport
}

// ArchiveFetcher downloads and safely extracts a caller-named archive under an
// operator allowlist. Build it with NewArchiveFetcher.
type ArchiveFetcher struct {
	policy          outbound.Policy
	maxArchiveBytes int64
	maxExtractBytes int64
	maxFiles        int
	timeout         time.Duration
	transport       *http.Transport
}

// NewArchiveFetcher returns a fetcher built from cfg. Empty limits keep their
// production value; Policy is used as given, so an empty policy refuses every
// archive rather than defaulting to "anything".
func NewArchiveFetcher(cfg ArchiveConfig) *ArchiveFetcher {
	if cfg.MaxArchiveBytes == 0 {
		cfg.MaxArchiveBytes = maxArchiveBytes
	}
	if cfg.MaxExtractedBytes == 0 {
		cfg.MaxExtractedBytes = maxExtractedBytes
	}
	if cfg.MaxFiles == 0 {
		cfg.MaxFiles = maxArchiveFiles
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = fetchTimeout
	}
	return &ArchiveFetcher{
		policy:          cfg.Policy,
		maxArchiveBytes: cfg.MaxArchiveBytes,
		maxExtractBytes: cfg.MaxExtractedBytes,
		maxFiles:        cfg.MaxFiles,
		timeout:         cfg.Timeout,
		transport:       cfg.Transport,
	}
}

// Fetch downloads rawURL, extracts it safely underneath a fresh temp directory,
// and returns its root plus a cleanup function the caller must run. Unlike
// Fetcher.Fetch the root is always the extraction directory: an arbitrary
// archive has no GitHub-style single wrapper directory, and unwrapping one would
// hide the files that sit beside it.
//
// Every refusal of the caller's URL that needs no network is a 400 — a
// non-https scheme, userinfo, a host outside SKILL_IMPORT_ALLOWED_HOSTS, a
// literal address the shared guard blocks. An upstream failure is a 502; that
// includes an allowlisted hostname whose resolved address the dial guard refuses,
// because that refusal happens while connecting, not while validating the URL.
// A cap breach is the shared 413 (archiveTooLarge).
func (f *ArchiveFetcher) Fetch(ctx context.Context, rawURL string) (string, func(), error) {
	noop := func() {}

	u, err := f.validateSource(ctx, rawURL)
	if err != nil {
		return "", noop, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", noop, archiveSourceInvalid("archive URL is not a valid absolute URL")
	}
	// No credentials of any kind: an allowlisted archive host is not a GitHub
	// host, so a caller's token must never travel to it.

	client := f.httpClient(u.String())
	resp, err := client.Do(req)
	if err != nil {
		return "", noop, fetchFailed("failed to download archive", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", noop, fetchFailed(fmt.Sprintf("unexpected HTTP %d from %s", resp.StatusCode, u.Hostname()), nil)
	}
	// A declared length over the cap is refused before a byte is written; the
	// streaming counter below is what bounds a chunked response that declares
	// nothing.
	if resp.ContentLength > f.maxArchiveBytes {
		return "", noop, archiveTooLarge()
	}

	tmpDir, err := os.MkdirTemp("", "memory-archive-import-*")
	if err != nil {
		return "", noop, apperror.NewInternal("failed to create temp directory", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	// The archive reaches disk under the cap as it streams, and never in
	// memory: zip needs random access, so both forms are downloaded to a file
	// and opened from there.
	archiveFile, err := os.CreateTemp(tmpDir, "archive-*")
	if err != nil {
		cleanup()
		return "", noop, apperror.NewInternal("failed to create temp archive", err)
	}
	archivePath := archiveFile.Name()
	_, copyErr := copyBounded(archiveFile, resp.Body, f.maxArchiveBytes)
	closeErr := archiveFile.Close()
	if copyErr != nil {
		cleanup()
		if errors.Is(copyErr, errArchiveTooLarge) {
			return "", noop, archiveTooLarge()
		}
		return "", noop, fetchFailed("failed to read archive", copyErr)
	}
	if closeErr != nil {
		cleanup()
		return "", noop, apperror.NewInternal("failed to store archive", closeErr)
	}

	extractDir := filepath.Join(tmpDir, "extracted")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		cleanup()
		return "", noop, apperror.NewInternal("failed to create extraction directory", err)
	}
	if err := extractFileSafe(archivePath, extractDir, f.maxFiles, f.maxExtractBytes); err != nil {
		cleanup()
		return "", noop, err
	}
	return extractDir, cleanup, nil
}

// validateSource applies the caller-URL rules before any request: an https URL
// with a host on the operator allowlist that the shared SSRF guard does not
// reject. All three failures are the caller's, so all three are 400.
func (f *ArchiveFetcher) validateSource(ctx context.Context, rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return nil, archiveSourceInvalid("archive URL is not a valid absolute URL")
	}
	if u.User != nil {
		return nil, archiveSourceInvalid("archive URL must not contain credentials")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, archiveSourceInvalid(fmt.Sprintf("archive URL scheme %q is not allowed (only https)", u.Scheme))
	}
	if len(f.policy.AllowedHosts) == 0 {
		return nil, archiveSourceInvalid("archive sources are disabled: SKILL_IMPORT_ALLOWED_HOSTS is empty")
	}
	host := strings.ToLower(u.Hostname())
	if !outbound.HostAllowed(host, f.policy.AllowedHosts) {
		return nil, archiveSourceInvalid(fmt.Sprintf("archive host %q is not in SKILL_IMPORT_ALLOWED_HOSTS", host))
	}
	// The allowlist is ours; the address guard is the shared one. This rejects a
	// literal blocked IP named directly (ValidateURL classifies a literal IPv4
	// without DNS) and any other guard refusal, but it does NOT resolve an
	// allowlisted hostname: ValidateURL trusts an allowlisted name by design, so
	// that a name the operator listed can be an internal host. The refusal for
	// such a name whose address is blocked comes from the dial guard while
	// connecting, and surfaces as a 502 (an upstream failure), not this 400. The
	// dial guard is therefore load-bearing for an allowlisted name and must not
	// be dropped on the assumption that this check covers it.
	if err := outbound.ValidateURL(ctx, u.String(), f.policy); err != nil {
		return nil, archiveSourceInvalid(fmt.Sprintf("archive URL refused: %v", err))
	}
	return u, nil
}

// httpClient builds the guarded client for one fetch: outbound owns the
// dial-time address check and the redirect policy, and this fetcher adds only
// what outbound cannot know — that a hop must stay on https and on a host the
// operator allowlisted. The allowlist wrap extends the shared redirect check; it
// does not replace or re-derive it.
func (f *ArchiveFetcher) httpClient(rawURL string) *http.Client {
	c := outbound.NewClientWithTransport(rawURL, f.policy, f.transport)
	c.Timeout = f.timeout

	guard := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if guard != nil {
			if err := guard(req, via); err != nil {
				return err
			}
		}
		if !strings.EqualFold(req.URL.Scheme, "https") {
			return fmt.Errorf("refusing redirect to non-https scheme %q", req.URL.Scheme)
		}
		host := strings.ToLower(req.URL.Hostname())
		if !outbound.HostAllowed(host, f.policy.AllowedHosts) {
			return fmt.Errorf("refusing redirect to non-allowlisted host %q", req.URL.Host)
		}
		return nil
	}
	return c
}

// errArchiveTooLarge is the in-flight signal of copyBounded. It never escapes a
// Fetch: the caller maps it to archiveTooLarge's 413.
var errArchiveTooLarge = errors.New("archive exceeds the size limit")

// copyBounded copies src to dst while refusing to exceed max bytes, returning
// errArchiveTooLarge the moment the transfer crosses the cap. Checking inside
// the loop — not against the final count — is what makes the cap a bound on the
// transfer rather than on the copy: the body is abandoned mid-read and the
// connection closes, so an oversized (or endless) archive cannot be downloaded
// in full and then measured.
func copyBounded(dst io.Writer, src io.Reader, max int64) (int64, error) {
	buf := make([]byte, 32<<10)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > max {
				return total, errArchiveTooLarge
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return total, werr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
	}
}

// extractFileSafe dispatches an already-downloaded archive by its content — zip
// magic, otherwise the tar path (which handles gzip-compressed and plain tar
// streams). Content, not the URL suffix, because a source URL need not carry a
// truthful extension.
func extractFileSafe(path, dest string, maxFiles int, maxBytes int64) error {
	head := make([]byte, 4)
	f, err := os.Open(path)
	if err != nil {
		return apperror.NewInternal("failed to open archive", err)
	}
	n, readErr := io.ReadFull(f, head)
	closeErr := f.Close()
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return apperror.NewInternal("failed to read archive", readErr)
	}
	if closeErr != nil {
		return apperror.NewInternal("failed to close archive", closeErr)
	}
	if isZipMagic(head[:n]) {
		return extractZipSafe(path, dest, maxFiles, maxBytes)
	}

	in, err := os.Open(path)
	if err != nil {
		return apperror.NewInternal("failed to open archive", err)
	}
	defer in.Close()
	return extractArchiveSafe(in, dest, maxFiles, maxBytes)
}

// isZipMagic reports the local-file-header ("PK\x03\x04"), empty-archive
// ("PK\x05\x06") and spanned/central-directory ("PK\x07\x08") signatures.
func isZipMagic(head []byte) bool {
	if len(head) < 4 || head[0] != 'P' || head[1] != 'K' {
		return false
	}
	return (head[2] == 0x03 && head[3] == 0x04) ||
		(head[2] == 0x05 && head[3] == 0x06) ||
		(head[2] == 0x07 && head[3] == 0x08)
}

// extractZipSafe extracts a zip archive held at path under dest, applying the
// same refusals as the tar extractor: absolute and traversal names, links, every
// non-regular entry, the entry-count cap and the total-bytes cap. A zip entry
// carries its mode in the archive, so a symlink is a mode, not a body: it is
// refused before anything is written.
//
// An entry with no unix mode metadata at all (mode 0, as a naive writer
// produces) is a plain file, not a special entry: refusing it would break
// perfectly ordinary archives.
func extractZipSafe(path, dest string, maxFiles int, maxBytes int64) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return apperror.NewBadRequest("invalid archive: corrupt zip")
	}
	defer zr.Close()

	// OpenReader parses the whole central directory before any per-entry limit
	// can apply, so the entry-count cap does not bound that parse: the compressed
	// download cap (maxArchiveBytes) is what bounds it. Failing fast here, before
	// the loop, at least refuses a directory that names more entries than the
	// limit allows without doing any per-entry work. It counts central-directory
	// records, which is a superset of the entries extracted below (root-record
	// entries are skipped there), so the bound holds.
	if len(zr.File) > maxFiles {
		return archiveTooLarge()
	}

	var total int64
	for _, zf := range zr.File {
		target, ok, err := archiveEntryTarget(dest, zf.Name)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}

		mode := zf.Mode()
		switch {
		case mode&fs.ModeSymlink != 0:
			return unsafeArchiveEntry("link", zf.Name)
		case mode&(fs.ModeDevice|fs.ModeCharDevice|fs.ModeNamedPipe|fs.ModeSocket|fs.ModeIrregular) != 0:
			return unsafeArchiveEntry("non-regular entry", zf.Name)
		case zf.FileInfo().IsDir():
			if err := checkZipEntryCollision(target, zf.Name, true); err != nil {
				return err
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				return apperror.NewInternal("failed to create archive directory", err)
			}
		default:
			n, err := extractZipFile(zf, target, maxBytes-total)
			total += n
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// checkZipEntryCollision refuses an entry whose target collides with an entry of
// a different type: a directory where this entry is a file, a file where it is a
// directory, or an ancestor that is a file. Such an archive is malformed, so the
// caller gets the bad-archive 400 instead of the 500 the failed syscall would
// otherwise raise; a hostile archive must not shape a 500. A same-type duplicate
// is allowed, last extraction wins.
func checkZipEntryCollision(target, name string, wantDir bool) error {
	if info, err := os.Stat(filepath.Dir(target)); err == nil && !info.IsDir() {
		return invalidArchiveCollision(name)
	}
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return apperror.NewInternal("failed to inspect archive entry", err)
	}
	if info.IsDir() != wantDir {
		return invalidArchiveCollision(name)
	}
	return nil
}

// invalidArchiveCollision is a malformed-archive caller error: the entry names a
// path that another entry already occupies as the other type.
func invalidArchiveCollision(name string) *apperror.Error {
	return apperror.NewBadRequest(fmt.Sprintf("invalid archive: entry %q collides with another entry", name))
}

// extractZipFile writes one entry, enforcing budget as the entry inflates rather
// than against the size the archive declares for itself.
func extractZipFile(zf *zip.File, target string, budget int64) (int64, error) {
	rc, err := zf.Open()
	if err != nil {
		return 0, apperror.NewInternal("failed to read archive entry", err)
	}
	defer rc.Close()

	if err := checkZipEntryCollision(target, zf.Name, false); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, apperror.NewInternal("failed to create archive parent directory", err)
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, apperror.NewInternal("failed to create extracted file", err)
	}
	n, copyErr := copyBounded(out, rc, budget)
	closeErr := out.Close()
	if copyErr != nil {
		if errors.Is(copyErr, errArchiveTooLarge) {
			return n, archiveTooLarge()
		}
		return n, apperror.NewInternal("failed to write extracted file", copyErr)
	}
	if closeErr != nil {
		return n, apperror.NewInternal("failed to close extracted file", closeErr)
	}
	return n, nil
}

// archiveSourceInvalid maps a caller-supplied archive URL this server refuses —
// a bad scheme, a host outside the operator allowlist, an address the shared
// guard blocks — to HTTP 400: nothing upstream was trusted or even contacted.
func archiveSourceInvalid(message string) *apperror.Error {
	return apperror.New(http.StatusBadRequest, "invalid_archive_source", message)
}

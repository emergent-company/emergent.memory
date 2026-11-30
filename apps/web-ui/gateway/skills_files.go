package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
)

// --- Skill bundle files (read surface) ---

// skillFilePreviewRegionID is the preview region's element id. It is the
// contract between the two halves of the interaction: the page renders the
// region, a row's Preview control targets it, and the fragment response carries
// it back (ui-pattern htmx.region-refresh).
const skillFilePreviewRegionID = "skill-file-preview"

// skillFilePreviewSlotID names the stable element that owns the panel's preview
// requests: every row's Preview carries hx-sync="#skill-file-preview-slot
// :replace", so the slot's request queue is shared and a second click aborts the
// first request instead of letting two responses race into one region. The slot
// is never swapped (only the region inside it is), so the queue outlives a swap.
const skillFilePreviewSlotID = "skill-file-preview-slot"

// skillFilePreviewLiveID names the live-region wrapper that holds the preview.
// It must sit OUTSIDE the swapped region: an aria-live attribute on the node
// hx-swap="outerHTML" replaces is removed and re-added with the swap, which
// suppresses the announcement. The wrapper persists, so the new content lands in
// an established live region.
const skillFilePreviewLiveID = "skill-file-preview-live"

// skillFilePreviewIndicatorID names the spinner. Like the live wrapper it sits
// outside the region: a spinner rendered inside the swapped node would disappear
// at the exact moment the next request needs it.
const skillFilePreviewIndicatorID = skillFilePreviewRegionID + "-loading"

// skillFilePreviewMaxBytes caps what a preview renders. A bundle file may be up
// to 1 MiB; a preview is a glance and the download is the whole file, so the
// region stays small and the truncation is stated on screen.
const skillFilePreviewMaxBytes = 256 << 10

// SkillFileMeta mirrors memory's SkillFileMeta: one stored file of a skill
// bundle, metadata only. A listing never carries bytes — a preview or a
// download fetches them for one path.
type SkillFileMeta struct {
	Path   string `json:"path"`
	Size   int    `json:"size"`
	Mode   int    `json:"mode"`
	SHA256 string `json:"sha256"`
}

// Executable reports whether the stored mode marks the file executable (memory
// normalises 0644 / 0755, so this is a script the sandbox runs).
func (f SkillFileMeta) Executable() bool { return f.Mode&0o111 != 0 }

// ListSkillFiles lists one skill's stored files (GET /api/skills/{id}/files).
// The route is global, like GetSkill: the server applies the skill's own tier
// authority. The response is bare JSON ({"files":[...]}), not an envelope.
func (m *MemoryClient) ListSkillFiles(ctx context.Context, skillID string) ([]SkillFileMeta, error) {
	var out struct {
		Files []SkillFileMeta `json:"files"`
	}
	if err := m.do(ctx, http.MethodGet, "/api/skills/"+url.PathEscape(skillID)+"/files", nil, &out); err != nil {
		return nil, err
	}
	return out.Files, nil
}

// DownloadSkillFile fetches one stored file's bytes (GET
// /api/skills/{id}/files/{path}). Like DownloadDocument it returns the raw body
// and the content type memory sniffed from the bytes — the caller streams both
// and owns the returned ReadCloser. A non-2xx response is an error.
func (m *MemoryClient) DownloadSkillFile(ctx context.Context, skillID, filePath string) (io.ReadCloser, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		m.baseURL+"/api/skills/"+url.PathEscape(skillID)+"/files/"+escapeFilePath(filePath), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+m.tokenFor(ctx))
	for k, v := range m.documentHeaders(ctx) {
		req.Header.Set(k, v)
	}
	for k, v := range sessionHeaders(ctx) {
		req.Header.Set(k, v)
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode >= 400 {
		defer func() { _ = resp.Body.Close() }()
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if rerr != nil {
			return nil, "", rerr
		}
		return nil, "", parseMemoryError(resp.StatusCode, raw)
	}
	return resp.Body, resp.Header.Get("Content-Type"), nil
}

// escapeFilePath escapes one stored file path for a URL while keeping its
// separators: url.PathEscape on the whole path would encode the slashes and the
// route's trailing wildcard would read one segment. Each segment is escaped
// independently, so a path holding a space or a '#' still addresses the file
// memory stored.
func escapeFilePath(filePath string) string {
	segments := strings.Split(filePath, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

// formatFileSize renders a byte count the way a person reads it. Sizes are
// binary (KiB/MiB) because the bundle caps are stated in MiB.
func formatFileSize(n int) string {
	switch {
	case n < 1024:
		return strconv.Itoa(n) + " B"
	case n < 1024*1024:
		return strconv.FormatFloat(float64(n)/1024, 'f', 1, 64) + " KiB"
	default:
		return strconv.FormatFloat(float64(n)/(1024*1024), 'f', 1, 64) + " MiB"
	}
}

// skillFilePreviewSize labels how much of the file a preview read. A truncated
// read only proves the file is larger than the cap, so it says "over <cap>"
// rather than reporting the number of bytes that happened to fit.
func skillFilePreviewSize(size int, truncated bool) string {
	if truncated {
		return "over " + formatFileSize(skillFilePreviewMaxBytes)
	}
	return formatFileSize(size)
}

// skillFileIsText reports whether a file's bytes can be shown as text: no NUL
// byte, and valid UTF-8 once a trailing partial rune is dropped. A read that hit
// the preview cap can cut a multi-byte sequence in half, and without that trim
// every preview of a large UTF-8 file would call itself binary.
func skillFileIsText(data []byte) bool {
	if bytes.IndexByte(data, 0) >= 0 {
		return false
	}
	return utf8.Valid(trimPartialRune(data))
}

// trimPartialRune drops a trailing multi-byte sequence a read cut in half. A
// valid buffer is returned untouched, so the normal path costs one check.
func trimPartialRune(data []byte) []byte {
	for i := 0; i < utf8.UTFMax && len(data) > 0 && !utf8.Valid(data); i++ {
		data = data[:len(data)-1]
	}
	return data
}

// skillFileIDPattern is the UUID shape memory issues for a skill id. Anything
// else cannot name a skill, and resolving it would put a caller-controlled
// string into the outbound URL.
var skillFileIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var (
	// errSkillFileMalformed rejects a request whose skill id or path shape can
	// never name a bundle file. Nothing is sent upstream for these.
	errSkillFileMalformed = errors.New("skill file request is malformed")
	// errSkillFileNotInBundle rejects a well-formed path the skill's own listing
	// does not contain.
	errSkillFileNotInBundle = errors.New("skill file is not in the bundle")
)

// skillFileRequestShapeOK validates the parts of the request the proxy would
// otherwise hand to the outbound URL. url.PathEscape("..") is "..", so a
// traversal attempt survives per-segment escaping; the shape check removes it
// (and NUL, an absolute path, and empty segments) before it can be built.
func skillFileRequestShapeOK(skillID, filePath string) bool {
	if !skillFileIDPattern.MatchString(skillID) {
		return false
	}
	if filePath == "" || strings.ContainsRune(filePath, 0) || strings.HasPrefix(filePath, "/") {
		return false
	}
	for _, segment := range strings.Split(filePath, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// skillFileRequestedPath returns the file path a request addresses, decoded
// exactly once. Echo routes on URL.RawPath when the request used an escape whose
// re-encoding differs from the decoded path (a %2f, for instance), and in that
// case the wildcard parameter still carries the escapes — so it must be decoded
// before it is validated or compared. When RawPath is empty the router already
// matched the decoded Path and the parameter is final.
func skillFileRequestedPath(c echo.Context) string {
	raw := c.Param("*")
	if c.Request().URL.RawPath == "" {
		return raw
	}
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

// resolveSkillFile turns a requested (skill id, path) into the bundle entry it
// names. The skill's own listing is authoritative: a path memory does not list
// is not readable, so traversal is unrepresentable rather than filtered — the
// outbound path is always one memory returned. The shape check runs first, so a
// malformed id or path makes no request at all, not even the listing.
func (s *Server) resolveSkillFile(ctx context.Context, skillID, filePath string) (SkillFileMeta, error) {
	if !skillFileRequestShapeOK(skillID, filePath) {
		return SkillFileMeta{}, errSkillFileMalformed
	}
	files, err := s.memory.ListSkillFiles(ctx, skillID)
	if err != nil {
		return SkillFileMeta{}, err
	}
	for _, f := range files {
		if f.Path == filePath {
			return f, nil
		}
	}
	return SkillFileMeta{}, errSkillFileNotInBundle
}

// skillFileExecutableMediaTypes are the types a browser will parse and run as a
// document in the gateway origin. attachment + nosniff already stop execution,
// so this list is the defence-in-depth layer: even if memory's sniffing changed,
// the proxy would still refuse to label a stored file as active markup. SVG
// carries script, HTML/XHTML are documents, and both XML media types (RFC 7303
// siblings) can carry an XSLT stylesheet, which a browser executes.
var skillFileExecutableMediaTypes = map[string]bool{
	"image/svg+xml":         true,
	"text/html":             true,
	"text/xml":              true,
	"application/xml":       true,
	"application/xhtml+xml": true,
}

// skillFileContentType decides the Content-Type for a download. The upstream
// sniffed type is echoed only for types a browser cannot execute as markup in
// the gateway origin; an executable type, and any type outside the passive
// allowlist, downloads as an opaque stream.
func skillFileContentType(upstream string) string {
	mediaType, _, err := mime.ParseMediaType(upstream)
	if err != nil {
		return "application/octet-stream"
	}
	mediaType = strings.ToLower(mediaType)
	if skillFileExecutableMediaTypes[mediaType] {
		return "application/octet-stream"
	}
	switch {
	case strings.HasPrefix(mediaType, "text/"),
		strings.HasPrefix(mediaType, "image/"),
		mediaType == "application/json",
		mediaType == "application/pdf",
		// application/xml stays in the passive allowlist on purpose, and the
		// executable overlay above is what refuses it: the refusal is then
		// explicit, and cannot be undone by accident when the allowlist is
		// edited. (Its RFC 7303 sibling text/xml is refused by the text/ prefix
		// plus the same overlay.)
		mediaType == "application/xml",
		mediaType == "application/octet-stream":
		return upstream
	}
	return "application/octet-stream"
}

// skillFileContentDisposition is the download header for a stored file name.
// mime.FormatMediaType does the two things a hand-built quoted string gets
// wrong: it quotes only when the value needs it, and it sends a non-ASCII name
// as RFC 6266's filename* parameter (RFC 2231 encoding) instead of raw UTF-8
// inside a quoted-string — a form RFC 6266 does not define, which clients
// render as mojibake, replace with a placeholder character, or ignore outright.
// A token-safe name stays bare (filename=run.sh); browsers were verified to save
// those exactly. The bare "attachment" fallback can only be reached if the name
// itself is invalid to encode, and it still forces a download.
func skillFileContentDisposition(filename string) string {
	if header := mime.FormatMediaType("attachment", map[string]string{"filename": filename}); header != "" {
		return header
	}
	return "attachment"
}

// uiSkillFile downloads one stored file through the gateway. The page never
// points at the API host: memory's bytes are proxied here, and the gateway sets
// the response headers itself rather than trusting the hop — Content-Disposition
// is always an attachment and X-Content-Type-Options is always nosniff, so a
// stored HTML file cannot execute in the gateway origin even if the upstream
// ever stopped sending one.
//
// The request is resolved against the skill's listing first, so this route can
// only ever read a file the bundle contains: an unknown path (and every
// traversal attempt) is a 404 before any outbound call.
//
// Status mapping: a rejected request and an absent path are both 404. A 4xx from
// memory while reading a listed file is about this request, so its status is
// preserved — the proxy must not turn a client error into a server error.
// Transport failures and 5xx become 502.
func (s *Server) uiSkillFile(c echo.Context) error {
	ctx := c.Request().Context()
	file, err := s.resolveSkillFile(ctx, c.Param("id"), skillFileRequestedPath(c))
	if err != nil {
		return skillFileErrorStatus(c, err)
	}

	body, contentType, err := s.memory.DownloadSkillFile(ctx, c.Param("id"), file.Path)
	if err != nil {
		return skillFileErrorStatus(c, err)
	}
	defer func() { _ = body.Close() }()

	c.Response().Header().Set(echo.HeaderContentType, skillFileContentType(contentType))
	c.Response().Header().Set(echo.HeaderContentDisposition,
		skillFileContentDisposition(path.Base(file.Path)))
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")

	if _, err := io.Copy(c.Response(), body); err != nil {
		return err
	}
	return nil
}

// skillFileErrorStatus maps a resolve/read failure to the download response: a
// rejected or unlisted request is a 404, a 4xx from memory keeps its status, and
// everything else (transport, 5xx) is a 502.
func skillFileErrorStatus(c echo.Context, err error) error {
	if errors.Is(err, errSkillFileMalformed) || errors.Is(err, errSkillFileNotInBundle) {
		return c.NoContent(http.StatusNotFound)
	}
	if status := memoryStatus(err); status >= http.StatusBadRequest && status < http.StatusInternalServerError {
		return c.NoContent(status)
	}
	return c.NoContent(http.StatusBadGateway)
}

// uiSkillFilePreview answers the Files panel's on-demand preview with the
// preview region and nothing else. It is a fragment route, so it never branches
// on HX-Request: the region is the whole response (ui-rule
// htmx-fragment-scope). Failures are the region's own states — a binary file, a
// file that left the bundle — never an error page, because htmx swaps whatever
// comes back into a live region.
//
// A malformed request is the exception: no rendered state exists for it, and it
// is not something a person can produce by clicking, so it is a 404 with no body
// (and, like the download route, no outbound call).
func (s *Server) uiSkillFilePreview(c echo.Context) error {
	ctx := c.Request().Context()
	filePath := skillFileRequestedPath(c)
	file, err := s.resolveSkillFile(ctx, c.Param("id"), filePath)
	switch {
	case errors.Is(err, errSkillFileMalformed):
		return c.NoContent(http.StatusNotFound)
	case errors.Is(err, errSkillFileNotInBundle):
		s.renderSkillFilePreview(c, skillFilePreviewNotice(filePath,
			"This file is no longer in the bundle. Reload the page to see the current files.", "lucide--file-x"))
		return nil
	case err != nil:
		s.renderSkillFilePreview(c, skillFilePreviewNotice(filePath,
			"This file could not be read. Reload the page and try again.", "lucide--file-x"))
		return nil
	}

	body, _, err := s.memory.DownloadSkillFile(ctx, c.Param("id"), file.Path)
	if err != nil {
		note := "This file could not be read. Reload the page and try again."
		if isMemoryNotFound(err) {
			note = "This file is no longer in the bundle. Reload the page to see the current files."
		}
		s.renderSkillFilePreview(c, skillFilePreviewNotice(file.Path, note, "lucide--file-x"))
		return nil
	}
	defer func() { _ = body.Close() }()

	data, err := io.ReadAll(io.LimitReader(body, skillFilePreviewMaxBytes+1))
	if err != nil {
		s.renderSkillFilePreview(c, skillFilePreviewNotice(file.Path,
			"This file could not be read. Reload the page and try again.", "lucide--file-x"))
		return nil
	}
	truncated := len(data) > skillFilePreviewMaxBytes
	if truncated {
		data = data[:skillFilePreviewMaxBytes]
	}

	if !skillFileIsText(data) {
		s.renderSkillFilePreview(c, skillFilePreviewNotice(file.Path,
			"This file is binary — download it to open it.", "lucide--file-lock"))
		return nil
	}
	text := string(trimPartialRune(data))
	s.renderSkillFilePreview(c, skillFilePreviewText(file.Path, text, len(data), truncated))
	return nil
}

// renderSkillFilePreview renders the preview region through renderPartial, so
// the fragment's own href/hx-* attributes keep the request's scope base.
func (s *Server) renderSkillFilePreview(c echo.Context, body templ.Component) {
	renderPartial(c.Response(), c.Request(), skillFilePreviewRegion(body))
}

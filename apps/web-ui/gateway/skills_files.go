package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"path"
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

// uiSkillFile downloads one stored file through the gateway. The page never
// points at the API host: memory's bytes are proxied here, and the gateway sets
// the response headers itself rather than trusting the hop — Content-Disposition
// is always an attachment and X-Content-Type-Options is always nosniff, so a
// stored HTML file cannot execute in the gateway origin even if the upstream
// ever stopped sending one.
//
// Status mapping: a 4xx from memory is about this request (a path no longer in
// the bundle, a path memory rejects), so its status is preserved — the proxy
// must not turn a client error into a server error. Transport failures and 5xx
// mean the gateway could not get a usable answer and become 502.
func (s *Server) uiSkillFile(c echo.Context) error {
	filePath := c.Param("*")
	if strings.TrimSpace(filePath) == "" {
		return c.NoContent(http.StatusNotFound)
	}
	body, contentType, err := s.memory.DownloadSkillFile(c.Request().Context(), c.Param("id"), filePath)
	if err != nil {
		if status := memoryStatus(err); status >= http.StatusBadRequest && status < http.StatusInternalServerError {
			return c.NoContent(status)
		}
		return c.NoContent(http.StatusBadGateway)
	}
	defer func() { _ = body.Close() }()

	if contentType == "" {
		contentType = "application/octet-stream"
	}
	c.Response().Header().Set(echo.HeaderContentType, contentType)
	c.Response().Header().Set(echo.HeaderContentDisposition,
		"attachment; filename="+strconv.Quote(path.Base(filePath)))
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")

	if _, err := io.Copy(c.Response(), body); err != nil {
		return err
	}
	return nil
}

// uiSkillFilePreview answers the Files panel's on-demand preview with the
// preview region and nothing else. It is a fragment route, so it never branches
// on HX-Request: the region is the whole response (ui-rule
// htmx-fragment-scope). Failures are the region's own states — a binary file, a
// missing file — never an error page, because htmx swaps whatever comes back
// into a live region.
func (s *Server) uiSkillFilePreview(c echo.Context) error {
	ctx := c.Request().Context()
	filePath := c.Param("*")
	if strings.TrimSpace(filePath) == "" {
		return c.NoContent(http.StatusNotFound)
	}

	body, _, err := s.memory.DownloadSkillFile(ctx, c.Param("id"), filePath)
	if err != nil {
		note := "This file could not be read. Reload the page and try again."
		if isMemoryNotFound(err) {
			note = "This file is no longer in the bundle. Reload the page to see the current files."
		}
		s.renderSkillFilePreview(c, skillFilePreviewNotice(filePath, note, "lucide--file-x"))
		return nil
	}
	defer func() { _ = body.Close() }()

	data, err := io.ReadAll(io.LimitReader(body, skillFilePreviewMaxBytes+1))
	if err != nil {
		s.renderSkillFilePreview(c, skillFilePreviewNotice(filePath,
			"This file could not be read. Reload the page and try again.", "lucide--file-x"))
		return nil
	}
	truncated := len(data) > skillFilePreviewMaxBytes
	if truncated {
		data = data[:skillFilePreviewMaxBytes]
	}

	if !skillFileIsText(data) {
		s.renderSkillFilePreview(c, skillFilePreviewNotice(filePath,
			"This file is binary — download it to open it.", "lucide--file-lock"))
		return nil
	}
	text := string(trimPartialRune(data))
	s.renderSkillFilePreview(c, skillFilePreviewText(filePath, text, len(data), truncated))
	return nil
}

// renderSkillFilePreview renders the preview region through renderPartial, so
// the fragment's own href/hx-* attributes keep the request's scope base.
func (s *Server) renderSkillFilePreview(c echo.Context, body templ.Component) {
	renderPartial(c.Response(), c.Request(), skillFilePreviewRegion(body))
}

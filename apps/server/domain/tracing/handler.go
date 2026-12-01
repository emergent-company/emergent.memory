package tracing

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// errTracingDisabled is returned by every Tempo-backed route when the
// deployment has no tracing backend configured. It carries its own code because
// it is the one 503 an operator can fix in configuration; a Tempo outage is also
// a 503 (service_unavailable) but means the opposite thing, and clients such as
// `memory traces` key on the code to tell them apart.
var errTracingDisabled = apperror.New(http.StatusServiceUnavailable, "tracing_disabled", "tracing not enabled")

// Handler proxies Tempo query API requests so clients never talk to Tempo directly.
type Handler struct {
	tempoBaseURL string
	client       *http.Client
	// db is used for the superadmin_full resolution on the instance-wide
	// aggregate path (no project context). Nil when the module is wired without
	// a database (e.g. some test servers), in which case the aggregate path
	// fails closed.
	db bun.IDB
}

// NewHandler creates a tracing handler. When tracing is disabled the handler
// still registers routes but returns 503 for all requests.
func NewHandler(cfg *config.Config, db bun.IDB) *Handler {
	tempoBase := ""
	if cfg.Otel.Enabled() {
		// Derive the internal Tempo query URL from the exporter endpoint:
		// replace the ingest port (4318) with the query port (3200), and use
		// the service hostname (tempo) that is reachable inside the Docker network.
		tempoBase = cfg.Otel.InternalTempoQueryURL()
	}
	return &Handler{
		tempoBaseURL: tempoBase,
		client:       &http.Client{},
		db:           db,
	}
}

// Search proxies GET /api/search to Tempo with all query params forwarded.
// Corresponds to Tempo's trace search API.
//
// The effective project is resolved server-side (RequireProjectTokenScope +
// RequireProjectMember on the group already validated membership) and the query
// is FORCED to that project: a client-supplied project_id or TraceQL q can never
// widen the result set beyond the caller's own project (issue #994 mechanism
// 1/5). With no project context, the instance-wide aggregate is refused unless
// the caller holds superadmin_full.
//
// @Summary      Search traces
// @Description  Proxies Tempo's trace search API, scoped to the caller's project. Returns 503 when tracing is not enabled.
// @Tags         tracing
// @Accept       json
// @Produce      json
// @Security     bearerAuth
// @Param        limit         query string false "Maximum number of traces to return"
// @Param        service_name  query string false "Filter by service name"
// @Param        tags          query string false "Filter by tags (key=value, comma-separated)"
// @Param        min_duration  query string false "Minimum trace duration (e.g. '100ms', '1s')"
// @Param        start         query string false "Start time for the search window (RFC3339)"
// @Param        end           query string false "End time for the search window (RFC3339)"
// @Param        q             query string false "TraceQL query (project predicate is enforced server-side)"
// @Success      200 {object} map[string]any "Trace search results (Tempo passthrough)"
// @Failure      401 {object} map[string]any "Unauthorized"
// @Failure      403 {object} map[string]any "Insufficient permissions"
// @Failure      503 {object} map[string]any "Tracing not enabled"
// @Router       /api/traces [get]
// @Router       /api/traces/search [get]
func (h *Handler) Search(c *echo.Context) error {
	if h.tempoBaseURL == "" {
		return errTracingDisabled
	}

	user := auth.MustGetUser(c)
	params := c.QueryParams()

	projectID := user.ProjectID
	if projectID == "" {
		// No project context → instance-wide aggregate. superadmin_full only
		// (a scope is not sufficient; see issue #994 mechanism 1/5).
		isSuperadmin, err := auth.IsSuperadminFull(c.Request().Context(), h.db)
		if err != nil {
			return apperror.NewInternal("failed to resolve superadmin status", err)
		}
		if !isSuperadmin {
			return apperror.NewForbidden("project context required; superadmin privilege required for instance-wide trace search")
		}
		// Superadmin: aggregate across all tenants, honouring any explicit TraceQL.
		return h.proxy(c, "/api/search", params)
	}

	// Project-scoped: force the project predicate into the query. The client's
	// q (if any) is ANDed against the server's project filter, and any
	// client-supplied project_id is discarded — it is not an authority. A q that
	// cannot be safely composed (unbalanced parens/braces, an escaped AND term)
	// is rejected rather than allowed to weaken the project constraint.
	scoped, err := scopeTraceQL(params.Get("q"), projectID)
	if err != nil {
		return apperror.NewBadRequest("invalid trace query")
	}
	params.Set("q", scoped)
	params.Del("project_id")
	return h.proxy(c, "/api/search", params)
}

// GetTrace proxies GET /api/traces/:id to Tempo.
//
// Tempo's trace-by-id endpoint accepts no TraceQL filter, so ownership is
// verified server-side: a project-scoped caller may only read a trace whose
// memory.project.id / emergent.project.id matches the caller's authorized
// project. A foreign or unknown project is masked as 404 (no existence oracle,
// issue #994 mechanism 5). With no project context, the instance-wide read is
// refused unless the caller holds superadmin_full.
//
// @Summary      Get trace by ID
// @Description  Proxies Tempo's trace retrieval API, verifying the trace belongs to the caller's project. Returns 503 when tracing is not enabled.
// @Tags         tracing
// @Accept       json
// @Produce      json
// @Security     bearerAuth
// @Param        id path string true "Trace ID"
// @Param        format        query string false "Response format: 'structured' returns a normalized span list instead of raw OTLP"
// @Success      200 {object} map[string]any "Full span tree (Tempo passthrough)"
// @Failure      401 {object} map[string]any "Unauthorized"
// @Failure      403 {object} map[string]any "Insufficient permissions"
// @Failure      404 {object} map[string]any "Trace not found"
// @Failure      503 {object} map[string]any "Tracing not enabled"
// @Router       /api/traces/{id} [get]
func (h *Handler) GetTrace(c *echo.Context) error {
	if h.tempoBaseURL == "" {
		return errTracingDisabled
	}

	user := auth.MustGetUser(c)
	traceID := c.Param("id")

	projectID := user.ProjectID
	if projectID == "" {
		isSuperadmin, err := auth.IsSuperadminFull(c.Request().Context(), h.db)
		if err != nil {
			return apperror.NewInternal("failed to resolve superadmin status", err)
		}
		if !isSuperadmin {
			return apperror.NewForbidden("project context required; superadmin privilege required for instance-wide trace access")
		}
	}

	// Fetch the trace buffered so ownership can be verified before any span /
	// prompt / payload bytes are returned.
	path := "/api/traces/" + traceID
	resp, err := h.tempoGet(c, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// The error path reads a bounded prefix only: an upstream error body is a
	// diagnostic, not a payload, and must not be able to grow unbounded before
	// the mapping discards it.
	if resp.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*maxErrorBody))
		if readErr != nil {
			return apperror.NewServiceUnavailable("tracing backend error", readErr)
		}
		if resp.StatusCode == http.StatusNotFound {
			return apperror.NewNotFound("trace", traceID)
		}
		return tempoStatusError(resp.StatusCode, body)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read tempo response: %w", err)
	}

	if projectID != "" {
		traceProject := extractTraceProject(body)
		if traceProject == "" || traceProject != projectID {
			// Foreign or un-attributed trace: mask as 404 so a foreign trace id
			// cannot be distinguished from a nonexistent one.
			return apperror.NewNotFound("trace", traceID)
		}
	}

	if c.QueryParam("format") == "structured" {
		var otlpResp otlpTraceResponse
		if err := json.Unmarshal(body, &otlpResp); err != nil {
			return fmt.Errorf("decode tempo response: %w", err)
		}
		return c.JSON(http.StatusOK, toStructuredTrace(&otlpResp))
	}

	c.Response().Header().Set(echo.HeaderContentType, resp.Header.Get(echo.HeaderContentType))
	c.Response().WriteHeader(http.StatusOK)
	_, err = c.Response().Write(body)
	return err
}

// extractTraceProject parses an OTLP trace JSON payload and returns the owning
// project id (memory.project.id, falling back to emergent.project.id), or "" if
// the trace carries no project attribute.
func extractTraceProject(body []byte) string {
	var resp otlpTraceResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return ""
	}
	var spans []otlpSpan
	for _, b := range resp.Batches {
		for _, ss := range b.ScopeSpans {
			spans = append(spans, ss.Spans...)
		}
	}
	if p := firstAttrValue(spans, "memory.project.id"); p != "" {
		return p
	}
	return firstAttrValue(spans, "emergent.project.id")
}

// scopeTraceQL forces a TraceQL query to be scoped to the given project by
// ANDing a project predicate into the query's condition block. When q is empty
// it produces a project-only query.
//
// The caller's q is untrusted: a string-concatenated predicate is escapable
// (a caller can inject a `)` to close the wrapper and then `||` a foreign
// predicate). To make that impossible under any input, the forced project
// predicate is written as an ATOMIC parenthesized operand
// `( .memory.project.id = "P" || .emergent.project.id = "P" )` and ANDed with a
// separately parenthesized `( <caller conditions> )`. Because both operands are
// fully parenthesized and joined by a single top-level `&&`, the caller's own
// `||`/`!=`/parentheses are trapped inside the second operand and can never
// widen the result beyond the project. The only escape is an unbalanced `)`,
// which is rejected by wellFormedTraceQL (quote/escape-aware) before the query
// is built.
//
// It returns an error when q is malformed (unbalanced parentheses/braces, an
// unterminated string, a trailing segment that is not a `|` pipeline), so the
// handler can fail closed with 400 rather than compose a weakened query.
func scopeTraceQL(q, projectID string) (string, error) {
	project := fmt.Sprintf(`( .memory.project.id = "%s" || .emergent.project.id = "%s" )`, projectID, projectID)
	q = strings.TrimSpace(q)
	if q == "" {
		return "{ " + project + " }", nil
	}

	inner, rest, ok := splitTraceQL(q)
	if !ok {
		return "", errInvalidTraceQL
	}

	// Keep a single space between the condition block and any trailing pipeline.
	suffix := ""
	if rest != "" {
		suffix = " " + rest
	}

	inner = strings.TrimSpace(inner)
	if inner == "" {
		return "{ " + project + " }" + suffix, nil
	}
	return "{ " + project + " && ( " + inner + " ) }" + suffix, nil
}

// errInvalidTraceQL is returned when a caller-supplied TraceQL query cannot be
// safely composed with the project predicate. It is a package sentinel so the
// handler can fail closed without leaking the exact rejection reason.
var errInvalidTraceQL = errors.New("invalid trace query")

// splitTraceQL splits a caller-supplied TraceQL query into its condition block
// (the text inside the leading "{ ... }", or the whole string when no braces
// are present) and the trailing pipeline (after the "}"). It reports ok=false
// for any input that is not well-formed — unbalanced parentheses/braces, an
// unterminated string, a bare condition block containing a `|` pipeline, or a
// trailing segment that is neither empty nor a `|`-delimited pipeline. Callers
// must reject (fail closed) when ok is false.
func splitTraceQL(q string) (inner, rest string, ok bool) {
	if !wellFormedTraceQL(q) {
		return "", "", false
	}

	if q[0] != '{' {
		// Bare condition block: no braces, so a pipeline is not expressible.
		if strings.Contains(q, "|") {
			return "", "", false
		}
		return q, "", true
	}

	// Braced form: locate the matching '}' (quote/escape-aware).
	depth := 0
	inStr := false
	for i := 0; i < len(q); i++ {
		c := q[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				rest = q[i+1:]
				rest = strings.TrimSpace(rest)
				if rest != "" && (!strings.HasPrefix(rest, "|") || strings.Contains(rest, "||")) {
					return "", "", false
				}
				return q[1:i], rest, true
			}
		}
	}
	return "", "", false
}

// wellFormedTraceQL reports whether s has balanced parentheses and braces,
// respecting double-quoted string literals and backslash escapes, and contains
// no OR operator ("||") outside a string literal. It is the structural gate that
// prevents a caller from injecting a `)` or `}` to escape the project AND term,
// or an `||` to widen the result beyond the project. A single `|` (pipeline
// stage separator) is allowed; `&&` is allowed (it only narrows).
func wellFormedTraceQL(s string) bool {
	paren := 0
	brace := 0
	inStr := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '(':
			paren++
		case ')':
			paren--
			if paren < 0 {
				return false
			}
		case '{':
			brace++
		case '}':
			brace--
			if brace < 0 {
				return false
			}
		case '|':
			if i+1 < len(s) && s[i+1] == '|' {
				return false
			}
		}
	}
	return paren == 0 && brace == 0 && !inStr
}

// tempoStatusError converts a non-2xx Tempo response into the error this API
// reports for it. The statuses are split by who can act on them:
//
//   - 400/409/422 — the caller's own query is malformed or rejected: keep
//     Tempo's diagnostic (capped) under tempo_query_error so the user can fix
//     the TraceQL.
//   - 404 — the requested upstream resource is absent: this API's not_found.
//   - 401/403 — Tempo refused this server's credentials or tenant. The caller's
//     token is not at fault, so answering 401/403 would tell a user with a valid
//     credential to re-authenticate; it is a backend fault → 503.
//   - 408/429 — Tempo timed out or is shedding load: retryable → 503.
//   - 5xx and anything unrecognised — backend fault → 503. Tempo's body travels
//     as the internal cause (logged) instead of being relayed, so the trace
//     store's internals are never presented as this API's own answer.
func tempoStatusError(status int, body []byte) *apperror.Error {
	switch status {
	case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
		return apperror.New(status, "tempo_query_error", truncateErrorBody(body))
	case http.StatusNotFound:
		return apperror.New(http.StatusNotFound, "not_found", "Not found")
	case http.StatusUnauthorized, http.StatusForbidden,
		http.StatusRequestTimeout, http.StatusTooManyRequests:
		return apperror.NewServiceUnavailable("tracing backend rejected this server's request", upstreamCause(body))
	}
	return apperror.NewServiceUnavailable("tracing backend error", upstreamCause(body))
}

// upstreamCause wraps a capped upstream body so it can travel as an error's
// internal cause without ever being rendered to the client.
func upstreamCause(body []byte) error {
	return errors.New(truncateErrorBody(body))
}

// maxErrorBody is the largest upstream error body relayed to a client. Tempo's
// 4xx bodies are short query diagnostics; the cap keeps a misbehaving proxy from
// turning a trace query into a multi-megabyte error envelope.
const maxErrorBody = 512

// truncateErrorBody trims an upstream error body and bounds its length.
//
// The caller reads a bounded prefix of the body, so the byte slice can end in
// the middle of a multi-byte rune; that partial rune is dropped rather than
// rendered as U+FFFD, and the length cap then counts runes so the cap itself
// cannot split one.
func truncateErrorBody(body []byte) string {
	msg := strings.TrimSpace(string(body))
	msg = strings.ToValidUTF8(msg, "")
	if msg == "" {
		return "tracing backend rejected the query"
	}
	if r := []rune(msg); len(r) > maxErrorBody {
		return string(r[:maxErrorBody]) + "…"
	}
	return msg
}

// tempoGet performs a GET against Tempo and returns the raw response. It
// mirrors proxy's request-building and error handling. The caller must close
// the returned response body.
func (h *Handler) tempoGet(c *echo.Context, path string) (*http.Response, error) {
	target := h.tempoBaseURL + path

	req, err := http.NewRequestWithContext(c.Request().Context(), http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("build tempo request: %w", err)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		// The transport error names the Tempo URL and DNS/TLS state, so it is
		// carried as the internal cause (logged by HTTPErrorHandler on the 503)
		// rather than echoed to the client.
		return nil, apperror.NewServiceUnavailable("tracing backend unreachable", err)
	}
	return resp, nil
}

// proxy forwards the request to Tempo and streams the response back.
func (h *Handler) proxy(c *echo.Context, path string, params url.Values) error {
	target := path
	if len(params) > 0 {
		target += "?" + params.Encode()
	}

	resp, err := h.tempoGet(c, target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// A non-2xx answer is buffered (capped) and mapped through
	// tempoStatusError, so the client receives this API's code and a bounded
	// message rather than Tempo's status and an unbounded body. A 2xx result
	// still streams: a search payload is large and must not be buffered.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*maxErrorBody))
		if readErr != nil {
			return apperror.NewServiceUnavailable("tracing backend error", readErr)
		}
		return tempoStatusError(resp.StatusCode, body)
	}

	c.Response().Header().Set(echo.HeaderContentType, resp.Header.Get(echo.HeaderContentType))
	c.Response().WriteHeader(resp.StatusCode)
	_, err = io.Copy(c.Response(), resp.Body)
	return err
}

// Package echoresp exposes echo v5's concrete response wrapper.
//
// In echo v5, Context.Response() returns the http.ResponseWriter interface.
// The concrete *echo.Response — which carries Status, Committed, Size, Writer
// and Flush — is only reachable through echo.UnwrapResponse. Handlers that
// need those fields (SSE plumbing, response capture middleware, tests that
// inspect the raw recorder) go through this helper instead of repeating the
// unwrap dance.
package echoresp

import (
	"net/http"

	"github.com/labstack/echo/v5"
)

// Writer returns the http.ResponseWriter underneath c's echo response.
//
// Streaming code (SSE) needs the writer echo would hand to a plain
// http.Handler, not the *echo.Response wrapper: v4 code reached it through
// Response.Writer, and probing the raw writer is what makes a non-flushing
// test double fail the flush check instead of panicking inside
// *echo.Response.Flush.
func Writer(c *echo.Context) http.ResponseWriter {
	return Of(c).ResponseWriter
}

// Of returns the *echo.Response backing c.
//
// Echo always installs a *Response on the context. If a wrapper that does not
// implement Unwrap() http.ResponseWriter is in place, a fresh *Response is
// created around it so the caller still gets a usable value; status/committed
// tracking is then local to that wrapper, which is the best that can be done
// without the original.
func Of(c *echo.Context) *echo.Response {
	r, err := echo.UnwrapResponse(c.Response())
	if err != nil || r == nil {
		return echo.NewResponse(c.Response(), c.Logger())
	}
	return r
}

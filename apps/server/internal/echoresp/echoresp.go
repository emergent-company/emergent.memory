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
	"github.com/labstack/echo/v5"
)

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

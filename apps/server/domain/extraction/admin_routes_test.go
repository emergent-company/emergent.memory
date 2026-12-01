package extraction

import (
	"net/http"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// TestQuarantineAcceptRouteIsRegistered pins the path the quarantine admin
// surface calls to turn a stored payload into an object of its proposed type
// once the type is installed (#1587). A missing route leaves "accept" a 404.
func TestQuarantineAcceptRouteIsRegistered(t *testing.T) {
	e := echo.New()
	RegisterAdminRoutes(e, &AdminHandler{}, &auth.Middleware{})

	const want = "/api/admin/extraction-jobs/projects/:projectId/quarantine/accept"
	for _, r := range e.Router().Routes() {
		if r.Method == http.MethodPost && r.Path == want {
			return
		}
	}
	t.Fatalf("route %s not registered", want)
}

// TestParsingBulkRetryRouteIsSibling pins the public path the gateway calls.
// Parsing jobs are registered under /api/admin/parsing-jobs, not nested under
// /api/admin/extraction-jobs; a nesting mistake makes "Retry all conversions"
// a 404 in production while every unit test still builds.
func TestParsingBulkRetryRouteIsSibling(t *testing.T) {
	e := echo.New()
	RegisterAdminRoutes(e, &AdminHandler{}, &auth.Middleware{})

	const want = "/api/admin/parsing-jobs/projects/:projectId/bulk-retry"
	for _, r := range e.Router().Routes() {
		if r.Method == http.MethodPost && r.Path == want {
			return
		}
	}
	t.Fatalf("route %s not registered", want)
}

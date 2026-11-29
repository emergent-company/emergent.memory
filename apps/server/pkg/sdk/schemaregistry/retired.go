package schemaregistry

// The SDK mirror of the retired-row discovery read (issue #1328). It is kept
// next to RetireType because the two are one workflow: the archived spelling a
// retirement returns is also what this read hands back to an operator who did
// not capture it.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	sdkerrors "github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/errors"
)

// RetiredTypeEntry is one retired registry row as the discovery read reports it.
//
// ArchivedTypeName is the spelling the row holds and the address
// GetTypeVersionHistory accepts. The row's original name is not reported: it is
// not stored, only embedded in the archived spelling.
type RetiredTypeEntry struct {
	ID               string    `json:"id"`
	ArchivedTypeName string    `json:"archivedTypeName"`
	SupersededAt     time.Time `json:"supersededAt"`
}

// ListRetiredTypes returns a project's retired object types, newest retirement
// first. A non-empty search narrows the result to archived spellings containing
// that substring, case-insensitively; a row retired by RetireType embeds the
// name it was declared under, so passing the original name finds it.
// GET /api/schema-registry/projects/:projectId/retired-types
func (c *Client) ListRetiredTypes(ctx context.Context, projectID, search string) ([]RetiredTypeEntry, error) {
	u, err := url.Parse(c.base + "/api/schema-registry/projects/" + url.PathEscape(projectID) + "/retired-types")
	if err != nil {
		return nil, fmt.Errorf("failed to parse URL: %w", err)
	}
	if search != "" {
		q := u.Query()
		q.Set("search", search)
		u.RawQuery = q.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if err := c.setHeaders(req); err != nil {
		return nil, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, sdkerrors.ParseErrorResponse(resp)
	}

	var retired []RetiredTypeEntry
	if err := json.NewDecoder(resp.Body).Decode(&retired); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return retired, nil
}

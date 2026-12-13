package agents

import (
	"encoding/json"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// TriggerCheckMetadataDTO describes one registered trigger check: the type name
// a stored config names, and the JSON Schema its params are validated against.
// The schema is the same object write-time validation resolves, so a form built
// from it cannot describe params the server would reject.
type TriggerCheckMetadataDTO struct {
	Type         string          `json:"type"`
	ParamsSchema json.RawMessage `json:"paramsSchema"`
}

// TriggerMetadataDTO is the read-only view of the two open registries an
// unattended trigger is built from: the check types and the pending-work
// sources. It is metadata, not project state, so it needs no DB access.
type TriggerMetadataDTO struct {
	Checks      []TriggerCheckMetadataDTO `json:"checks"`
	WorkSources []string                  `json:"workSources"`
}

// BuildTriggerMetadata snapshots the process-wide trigger registries. Both
// lists are built from the registries themselves (RegisteredTriggerCheckNames /
// RegisteredWorkSourceNames), so a new RegisterTriggerCheck or RegisterWorkSource
// call is visible here without touching this function.
func BuildTriggerMetadata() (TriggerMetadataDTO, error) {
	checkNames := RegisteredTriggerCheckNames()
	checks := make([]TriggerCheckMetadataDTO, 0, len(checkNames))
	for _, name := range checkNames {
		check, ok := LookupTriggerCheck(name)
		if !ok {
			// Impossible while holding no lock between the two reads: a check is
			// never removed. Skip rather than emit an empty schema if it ever is.
			continue
		}
		raw, err := json.Marshal(check.ParamsSchema())
		if err != nil {
			return TriggerMetadataDTO{}, err
		}
		checks = append(checks, TriggerCheckMetadataDTO{Type: name, ParamsSchema: raw})
	}
	return TriggerMetadataDTO{
		Checks:      checks,
		WorkSources: RegisteredWorkSourceNames(),
	}, nil
}

// GetTriggerMetadata handles GET /api/projects/:projectId/agent-trigger-metadata
//
// @Summary      List trigger checks and pending-work sources
// @Description  Lists the registered trigger check types (with their params schemas) and pending-work source names an agent triggerCondition may name. Read-only; a new server-side registration appears here without a gateway change.
// @Tags         agents
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Success      200 {object} APIResponse[TriggerMetadataDTO] "Registered trigger metadata"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Router       /api/projects/{projectId}/agent-trigger-metadata [get]
// @Security     bearerAuth
func (h *Handler) GetTriggerMetadata(c *echo.Context) error {
	if c.Param("projectId") == "" {
		return apperror.NewBadRequest("projectId is required")
	}
	meta, err := BuildTriggerMetadata()
	if err != nil {
		return apperror.NewInternal("failed to encode trigger metadata", err)
	}
	return c.JSON(http.StatusOK, SuccessResponse(meta))
}

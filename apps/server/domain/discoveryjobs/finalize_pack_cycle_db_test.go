package discoveryjobs

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// TestFinalizeRefusesACyclicPack pins #1671: a create or create_rich* finalize
// installs the pack it just built, so it is a pack write and must pass the same
// type-tree gate every other pack install passes (design D7). A caller-supplied
// `parent` on included_types reaches the pack verbatim; before the gate ran on
// this path a self-parent or an A→B/B→A pair was written and assigned, and the
// compiled read then could not build a resolver — silently dropping the derived
// hierarchy for every type in the project until that pack was removed.
//
// A refused pack writes nothing: no kb.graph_schemas row, no kb.project_schemas
// assignment, and the job keeps no schema id, so a corrected retry is not blocked
// by a half-written install.
func TestFinalizeRefusesACyclicPack(t *testing.T) {
	cases := []struct {
		name string
		// refused is the type the validator names first; the cycle it reports is
		// always the one this declaration closes.
		refused string
		types   []IncludedType
	}{
		{
			name:    "self parent",
			refused: "Knot",
			types: []IncludedType{{
				TypeName:   "Knot",
				Parent:     "Knot",
				Properties: map[string]any{"name": map[string]any{"type": "string"}},
			}},
		},
		{
			name:    "two-type cycle",
			refused: "Axle",
			types: []IncludedType{
				{
					TypeName:   "Axle",
					Parent:     "Wheel",
					Properties: map[string]any{"length": map[string]any{"type": "number"}},
				},
				{
					TypeName:   "Wheel",
					Parent:     "Axle",
					Properties: map[string]any{"radius": map[string]any{"type": "number"}},
				},
			},
		},
	}

	modes := append([]string{"create"}, richModes...)
	for _, mode := range modes {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				h := newRichFinalizeHarness(t, "cycle_"+strings.ReplaceAll(mode, "_", "")+"_"+strings.ReplaceAll(tc.name, " ", "_"))
				job := h.completedJob(t)

				resp, err := h.svc.FinalizeDiscovery(h.authCtx, job, h.projectID, &FinalizeDiscoveryRequest{
					PackName:      "Cyclic " + mode,
					Mode:          mode,
					IncludedTypes: tc.types,
				})

				require.Error(t, err, "a cyclic pack must be refused, not installed")
				require.Nil(t, resp)
				refusal, ok := errors.AsType[*schemas.TypeTreeRefusal](err)
				require.True(t, ok, "error = %v, want *schemas.TypeTreeRefusal", err)
				require.Contains(t, refusal.Error(), "cycle",
					"the refusal must say the tree forms a cycle: %v", refusal)
				require.Contains(t, refusal.Error(), tc.refused,
					"the refusal must name the offending type: %v", refusal)

				// Nothing may be written: the proof, the pack insert and the
				// assignment share one transaction, so a refusal rolls all of them
				// back.
				packs, err := h.db.NewSelect().
					TableExpr("kb.graph_schemas").
					Where("project_id = ?", h.projectID).
					Count(h.ctx)
				require.NoError(t, err)
				require.Zero(t, packs, "a refused finalize must not write a pack row")
				assignments, err := h.db.NewSelect().
					TableExpr("kb.project_schemas").
					Where("project_id = ?", h.projectID).
					Count(h.ctx)
				require.NoError(t, err)
				require.Zero(t, assignments, "a refused finalize must not install the pack")

				stored, err := h.repo.GetByID(h.ctx, job)
				require.NoError(t, err)
				require.Nil(t, stored.SchemaID, "a refused finalize must not link a schema to the job")
			})
		}
	}
}

// completedJob creates the completed discovery job a finalize addresses. It is
// the job the refusal must not record a schema on.
func (h *richFinalizeHarness) completedJob(t *testing.T) uuid.UUID {
	t.Helper()
	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: uuid.MustParse(h.orgID),
		ProjectID:      h.projectID,
		Status:         StatusCompleted,
	}
	require.NoError(t, h.repo.Create(h.ctx, job))
	return job.ID
}

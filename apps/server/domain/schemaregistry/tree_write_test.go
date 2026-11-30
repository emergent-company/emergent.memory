package schemaregistry_test

// The create-time root refusal at the batch entry point (#1555).
//
// PrepareTypeBatch is the batch counterpart of CreateType: the create-schema MCP
// tool validates the pack definitions before it gets here, but the function is
// exported and is the registry's own batch writer, so a caller that reaches it
// directly must not be able to insert a root row either. The nil database is
// deliberate: the refusal is validation and runs before the transaction is
// opened, exactly like the spelling rule beside it.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

func TestPrepareTypeBatchRefusesReservedRoot(t *testing.T) {
	repo := schemaregistry.NewRepository(nil, shippedCatalogue(t))
	projectID := "11111111-1111-4111-8111-111111111111"

	cases := []struct {
		name   string
		writes []schemas.TypeNode
	}{
		{name: "alone", writes: []schemas.TypeNode{{Name: "Thing"}}},
		{name: "beside another type", writes: []schemas.TypeNode{{Name: "Note"}, {Name: "thing"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := repo.PrepareTypeBatch(context.Background(), nil, projectID, tc.writes)
			require.Error(t, err, "a batch declaring the reserved root must be refused")

			appErr, ok := errors.AsType[*apperror.Error](err)
			require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
			require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
			for _, want := range []string{"reserved root", "implicit", "declares nothing"} {
				require.Contains(t, appErr.Message, want)
			}
		})
	}
}

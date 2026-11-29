package schemaregistry_test

// The status-code half of task 3.6: the repository answers a type with live
// children with a conflict, and the handler passes it through unchanged (the
// children are named in the message). The unknown-type mapping is pinned here too,
// so the new error path cannot quietly turn a 404 into a 409.

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

func TestHandlerDeleteTypeMapsLiveChildrenTo409(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Handler Children")
	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))

	deleteErr := handler.DeleteType(newSchemaRegistryContext(t, http.MethodDelete, nil, projectID, "CreativeWork"))
	require.Error(t, deleteErr)

	appErr, ok := errors.AsType[*apperror.Error](deleteErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", deleteErr, deleteErr)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `"CreativeWork"`)
	require.Contains(t, appErr.Message, `"Movie"`, "the conflict tells the caller which child blocks it")
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"),
		"the handler returns the refusal without removing the row")
}

func TestHandlerDeleteTypeMapsUnknownTypeTo404(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Handler Unknown")

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))

	deleteErr := handler.DeleteType(newSchemaRegistryContext(t, http.MethodDelete, nil, projectID, "Nope"))
	require.Error(t, deleteErr)

	appErr, ok := errors.AsType[*apperror.Error](deleteErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", deleteErr, deleteErr)
	require.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
}

func TestHandlerDeleteTypeRemovesALeaf(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Handler Leaf")
	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))

	require.NoError(t, handler.DeleteType(newSchemaRegistryContext(t, http.MethodDelete, nil, projectID, "Movie")))
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Movie"))
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"),
		"the parent is untouched by a child's delete")
}

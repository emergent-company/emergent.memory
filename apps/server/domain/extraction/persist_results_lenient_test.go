package extraction

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// schemaViolationWriter wraps the recording writer and echoes the
// _schema_violations the graph service would have attached to a lenient write.
// persistResults must count them without treating the entity as failed (#1802).
type schemaViolationWriter struct {
	recordingGraphWriter
	violations []string
}

func (w *schemaViolationWriter) CreateOrUpdate(ctx context.Context, projectID uuid.UUID, req *graph.CreateGraphObjectRequest, actorID *uuid.UUID) (*graph.GraphObjectResponse, bool, error) {
	resp, created, err := w.recordingGraphWriter.CreateOrUpdate(ctx, projectID, req, actorID)
	if resp != nil {
		resp.Properties = map[string]any{graph.SchemaViolationsProperty: w.violations}
	}
	return resp, created, err
}

func (w *schemaViolationWriter) Create(ctx context.Context, projectID uuid.UUID, req *graph.CreateGraphObjectRequest, actorID *uuid.UUID) (*graph.GraphObjectResponse, error) {
	resp, err := w.recordingGraphWriter.Create(ctx, projectID, req, actorID)
	if resp != nil {
		resp.Properties = map[string]any{graph.SchemaViolationsProperty: w.violations}
	}
	return resp, err
}

// TestPersistResultsWritesLenientAndCountsSchemaViolations pins the extraction
// contract for #1802: the graph write asks for lenient property validation, the
// entity is counted as persisted even when the schema withheld a property, and
// the withheld constraints are reported on the run instead of as failed items.
func TestPersistResultsWritesLenientAndCountsSchemaViolations(t *testing.T) {
	projectID := uuid.NewString()
	job := &ObjectExtractionJob{ID: uuid.NewString(), ProjectID: projectID}
	writer := &schemaViolationWriter{violations: []string{
		"status: design; CAD drawings complete in Fusion is not one of the allowed values",
		"email: invalid email",
	}}
	w := &ObjectExtractionWorker{graphWriter: writer, log: quietLogger()}

	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "system_1",
		Name:   "Pivot container",
		Type:   "System",
		Properties: map[string]any{
			"status": "design; CAD drawings complete in Fusion",
			"email":  "egil.utheim@gmail.com / egil.utheim@outlook.com",
		},
	}}}

	result, err := w.persistResults(context.Background(), job, output, nil, 0, nil, nil, defaultExtractionPolicy())
	require.NoError(t, err)

	require.Len(t, writer.upserts, 1)
	require.True(t, writer.upserts[0].LenientProperties,
		"extraction writes must not let one bad property delete the entity")
	require.Equal(t, 1, result.ObjectsCreated)
	require.Equal(t, 1, result.SuccessfulItems)
	require.Equal(t, 0, result.FailedItems,
		"a withheld property is not a failed entity: it must not trip the supersede gate")
	require.Equal(t, 2, result.SchemaViolations)
	require.Equal(t, 2, result.DebugInfo["schema_violations"])
}

// TestPersistResultsNoNameWriteIsLenientToo covers the second graph write in
// persistResults: an entity without a name takes the plain Create path, which
// must carry the same internal flag.
func TestPersistResultsNoNameWriteIsLenientToo(t *testing.T) {
	projectID := uuid.NewString()
	job := &ObjectExtractionJob{ID: uuid.NewString(), ProjectID: projectID}
	writer := &recordingGraphWriter{}
	w := &ObjectExtractionWorker{graphWriter: writer, log: quietLogger()}

	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "system_1",
		Type:   "System",
	}}}

	_, err := w.persistResults(context.Background(), job, output, nil, 0, nil, nil, defaultExtractionPolicy())
	require.NoError(t, err)

	require.Len(t, writer.creates, 1)
	require.True(t, writer.creates[0].LenientProperties,
		"the no-name Create path must use the same best-effort property policy")
}

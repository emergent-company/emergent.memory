package extraction

// The persistence half of #1588: an object whose type is a project-authored
// registry type must be written, not counted as an unknown-type drop. The offered
// set is what persistResults filters against, so this pins the consequence of the
// provider union above in the same package.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
)

func TestPersistResultsWritesAnOfferedProjectAuthoredType(t *testing.T) {
	projectID := uuid.NewString()
	job := &ObjectExtractionJob{ID: uuid.NewString(), ProjectID: projectID}
	writer := &recordingGraphWriter{}
	w := &ObjectExtractionWorker{graphWriter: writer, log: quietLogger()}

	schemas := &ExtractionSchemas{ObjectSchemas: map[string]agents.ObjectSchema{
		"Contract": {Name: "Contract", Properties: map[string]agents.PropertyDef{
			"value": {Type: "number"},
		}},
	}}
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "contract_1",
		Name:   "Acme MSA",
		Type:   "Contract",
	}}}

	result, err := w.persistResults(context.Background(), job, output, nil, 0, nil, schemas, defaultExtractionPolicy())
	require.NoError(t, err)

	require.Equal(t, 0, result.DroppedObjects,
		"a project-authored type is in the offered set and must not be dropped")
	require.Empty(t, result.DroppedObjectTypes)
	require.Equal(t, 1, result.ObjectsCreated)
	require.Empty(t, writer.creates, "a named entity is upserted under its key, not inserted")
	require.Len(t, writer.upserts, 1, "the entity must reach the graph writer")
	require.Equal(t, "Contract", writer.upserts[0].Type)
}

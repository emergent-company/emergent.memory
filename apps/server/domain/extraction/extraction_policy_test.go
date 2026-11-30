package extraction

// These tests cover the run-scoped extraction policy (#1624): the fallback and
// strict-types switch are resolved once per run, before the batch loop, and
// persistResults applies the value it is handed. They need no database, so they
// pin the wiring the DB-backed persist_results tests cannot run in short mode.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
)

// TestResolveExtractionPolicyDefaultsWithoutProject pins the fail-safe: with no
// project repository (or an unreadable project) the run keeps the pre-policy
// behaviour — strict typing on, unknown types quarantined.
func TestResolveExtractionPolicyDefaultsWithoutProject(t *testing.T) {
	w := &ObjectExtractionWorker{log: quietLogger()}

	got := w.resolveExtractionPolicy(context.Background(), uuid.NewString())
	require.Equal(t, defaultExtractionPolicy(), got)
	require.True(t, got.StrictTypes)
	require.Equal(t, pipeline.UnknownTypeQuarantine, got.UnknownTypeFallback)
}

// TestPersistResultsAppliesTheRunPolicy is the #1624 regression at the
// persistence boundary: persistResults must apply the policy the run resolved,
// not read the project again per batch. The worker has no project repository at
// all here, so the old per-batch read would fall back to quarantine while the
// run's resolved policy is drop. Under the old code this batch would be
// quarantined; the resolved policy says discard it.
func TestPersistResultsAppliesTheRunPolicy(t *testing.T) {
	projectID := uuid.NewString()
	job := &ObjectExtractionJob{ID: uuid.NewString(), ProjectID: projectID}
	writer := &recordingGraphWriter{}
	w := &ObjectExtractionWorker{graphWriter: writer, log: quietLogger()}

	schemas := &ExtractionSchemas{ObjectSchemas: map[string]agents.ObjectSchema{
		"Person": {Name: "Person", Properties: map[string]agents.PropertyDef{"name": {Type: "string"}}},
	}}
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "p1", Name: "Ada", Type: fallbackFixtureType,
	}}}

	runPolicy := extractionPolicy{StrictTypes: true, UnknownTypeFallback: pipeline.UnknownTypeDrop}
	result, err := w.persistResults(context.Background(), job, output, nil, 0, nil, schemas, runPolicy)
	require.NoError(t, err)

	require.Empty(t, writer.creates, "a dropped unknown type must not reach the graph writer")
	require.Empty(t, writer.upserts, "a dropped unknown type must not reach the graph writer")
	require.Equal(t, 0, result.ObjectsCreated)
	require.Equal(t, 1, result.DroppedObjects)
	require.Equal(t, 0, result.Quarantined)
	require.Equal(t, []string{fallbackFixtureType}, result.DroppedObjectTypes)
}

// TestPersistResultsRunPolicyDisablesStrictTyping pins the other field the run
// resolves: strict_types=false means every extracted type is persisted, so an
// unknown type is neither dropped nor quarantined even though the fallback is
// drop.
func TestPersistResultsRunPolicyDisablesStrictTyping(t *testing.T) {
	projectID := uuid.NewString()
	job := &ObjectExtractionJob{ID: uuid.NewString(), ProjectID: projectID}
	writer := &recordingGraphWriter{}
	w := &ObjectExtractionWorker{graphWriter: writer, log: quietLogger()}

	schemas := &ExtractionSchemas{ObjectSchemas: map[string]agents.ObjectSchema{
		"Person": {Name: "Person"},
	}}
	output := &agents.ExtractionPipelineOutput{Entities: []agents.InternalEntity{{
		TempID: "p1", Name: "Ada", Type: fallbackFixtureType,
	}}}

	runPolicy := extractionPolicy{StrictTypes: false, UnknownTypeFallback: pipeline.UnknownTypeDrop}
	result, err := w.persistResults(context.Background(), job, output, nil, 0, nil, schemas, runPolicy)
	require.NoError(t, err)

	require.Len(t, writer.upserts, 1, "strict_types=false persists the type the schema does not offer")
	require.Equal(t, 1, result.ObjectsCreated)
	require.Equal(t, 0, result.DroppedObjects)
	require.Empty(t, result.DroppedObjectTypes)
}

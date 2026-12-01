package extraction

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestQuarantineAcceptRequestShape pins the pure half of the accept action
// (#1587): which rows can become an object, and how the stored payload maps to
// a graph create request. Property validation itself belongs to the graph
// service, which validates against the same effective schema.
func TestQuarantineAcceptRequestShape(t *testing.T) {
	installed := map[string]agents.ObjectSchema{
		"Personnel": {Name: "Personnel"},
	}

	t.Run("object payload becomes a keyed create request", func(t *testing.T) {
		row := &QuarantineEntry{
			ID:       uuid.NewString(),
			Kind:     "object",
			TypeName: "Personnel",
			Payload: map[string]any{
				"type":        "Personnel",
				"name":        "Ada Lovelace",
				"description": "first programmer",
				"properties":  map[string]any{"role": "CEO"},
			},
		}
		req, err := quarantineAcceptRequest(row, installed)
		require.NoError(t, err)
		require.Equal(t, "Personnel", req.Type)
		require.NotNil(t, req.Name)
		require.Equal(t, "Ada Lovelace", *req.Name)
		require.NotNil(t, req.Key, "an accepted payload is keyed by name so a repeat accept merges")
		require.Equal(t, "Ada Lovelace", *req.Key)
		require.Equal(t, "CEO", req.Properties["role"])
		require.Equal(t, "Ada Lovelace", req.Properties["name"])
		require.Equal(t, "first programmer", req.Properties["description"])
	})

	t.Run("missing name still creates an unkeyed object", func(t *testing.T) {
		row := &QuarantineEntry{
			Kind:     "object",
			TypeName: "Personnel",
			Payload:  map[string]any{"properties": map[string]any{"role": "CTO"}},
		}
		req, err := quarantineAcceptRequest(row, installed)
		require.NoError(t, err)
		require.Nil(t, req.Key)
		require.Nil(t, req.Name)
		require.Equal(t, "CTO", req.Properties["role"])
	})

	t.Run("payload type is the fallback when the row has none", func(t *testing.T) {
		row := &QuarantineEntry{
			Kind:    "object",
			Payload: map[string]any{"type": "Personnel", "name": "Ada"},
		}
		req, err := quarantineAcceptRequest(row, installed)
		require.NoError(t, err)
		require.Equal(t, "Personnel", req.Type)
	})

	t.Run("a relationship payload is refused", func(t *testing.T) {
		row := &QuarantineEntry{
			Kind:     "relationship",
			TypeName: "REPORTS_TO",
			Payload:  map[string]any{"source_ref": "a", "target_ref": "b"},
		}
		_, err := quarantineAcceptRequest(row, installed)
		require.ErrorContains(t, err, "only object payloads can be accepted")
	})

	t.Run("a type that is not installed is refused", func(t *testing.T) {
		row := &QuarantineEntry{Kind: "object", TypeName: "Vendor", Payload: map[string]any{"name": "Acme"}}
		_, err := quarantineAcceptRequest(row, installed)
		require.ErrorContains(t, err, `type "Vendor" is not installed`)
	})

	t.Run("a row the thing fallback already wrote is refused", func(t *testing.T) {
		objectID := uuid.NewString()
		row := &QuarantineEntry{
			Kind:     "object",
			TypeName: "Personnel",
			ObjectID: &objectID,
			Payload:  map[string]any{"name": "Ada"},
		}
		_, err := quarantineAcceptRequest(row, installed)
		require.ErrorContains(t, err, "already written as a Thing object")
		require.ErrorContains(t, err, objectID)
		require.ErrorContains(t, err, "reclassify")
	})

	t.Run("a row with no type at all is refused", func(t *testing.T) {
		row := &QuarantineEntry{Kind: "object", Payload: map[string]any{"name": "Ada"}}
		_, err := quarantineAcceptRequest(row, installed)
		require.ErrorContains(t, err, "no proposed type")
	})
}

// TestAcceptQuarantineRequiresWiring pins that a service built without the graph
// writer and schema source refuses the action instead of writing an object of a
// type it cannot verify is installed.
func TestAcceptQuarantineRequiresWiring(t *testing.T) {
	svc := NewObjectExtractionJobsService(nil, quietLogger(), nil)

	_, err := svc.AcceptQuarantine(context.Background(), uuid.NewString(), []string{uuid.NewString()}, nil)
	require.ErrorIs(t, err, errQuarantineAcceptUnavailable)

	// An empty batch is a no-op and needs no wiring.
	res, err := svc.AcceptQuarantine(context.Background(), uuid.NewString(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, 0, res.Accepted)
	require.Equal(t, 0, res.Failed)
}

// TestAcceptQuarantineWritesObjectAndClosesRow exercises the SQL half of the
// accept action against a real database: the payload is written through the
// writer, the row moves to "accepted", records the object id, and rows that
// cannot be accepted (type still missing, relationship payload, unknown id)
// stay open and are reported.
func TestAcceptQuarantineWritesObjectAndClosesRow(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)

	svc := NewObjectExtractionJobsService(db, quietLogger(), DefaultObjectExtractionConfig())

	jobID := uuid.NewString()
	docID := uuid.NewString()
	// A row the `thing` fallback already wrote carries the object it produced.
	// Its type is installed here, so the only reason to refuse it is that
	// accepting would duplicate the object that already holds the payload.
	fallbackObjectID := uuid.NewString()
	n, err := svc.QuarantineDropped(ctx, projectID, &docID, &jobID, []QuarantineItem{
		{Kind: "object", TypeName: "Personnel", Payload: map[string]any{
			"type": "Personnel", "name": "Ada", "properties": map[string]any{"role": "CEO"},
		}},
		{Kind: "object", TypeName: "Vendor", Payload: map[string]any{"name": "Acme"}},
		{Kind: "relationship", TypeName: "REPORTS_TO", Payload: map[string]any{"source_ref": "a", "target_ref": "b"}},
		{Kind: "object", TypeName: "Widget", ObjectID: &fallbackObjectID, Payload: map[string]any{"name": "Ours"}},
	})
	require.NoError(t, err)
	require.Equal(t, 4, n)

	writer := &fakeQuarantineWriter{objectID: uuid.New()}
	svc.WithQuarantineAccept(writer, fakeQuarantineSchemas{installed: map[string]agents.ObjectSchema{
		"Personnel": {Name: "Personnel"},
		"Widget":    {Name: "Widget"},
	}})

	rows, err := svc.ListQuarantine(ctx, projectID, "open", 100)
	require.NoError(t, err)
	require.Len(t, rows, 4)
	var personnelRow, vendorRow, relRow, fallbackRow string
	for _, row := range rows {
		switch row.TypeName {
		case "Personnel":
			personnelRow = row.ID
		case "Vendor":
			vendorRow = row.ID
		case "Widget":
			fallbackRow = row.ID
		default:
			relRow = row.ID
		}
	}
	require.NotEmpty(t, personnelRow)
	require.NotEmpty(t, vendorRow)
	require.NotEmpty(t, relRow)
	require.NotEmpty(t, fallbackRow)

	missingID := uuid.NewString()
	result, err := svc.AcceptQuarantine(ctx, projectID, []string{personnelRow, vendorRow, relRow, fallbackRow, missingID}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, result.Accepted)
	require.Equal(t, 4, result.Failed)
	require.Len(t, result.Items, 5)

	byID := map[string]QuarantineAcceptItem{}
	for _, item := range result.Items {
		byID[item.ID] = item
	}
	require.Equal(t, QuarantineAcceptAccepted, byID[personnelRow].Status)
	require.Equal(t, writer.objectID.String(), byID[personnelRow].ObjectID)
	require.True(t, byID[personnelRow].Created)
	require.Equal(t, QuarantineAcceptFailed, byID[vendorRow].Status)
	require.Contains(t, byID[vendorRow].Error, "not installed")
	require.Equal(t, QuarantineAcceptFailed, byID[relRow].Status)
	require.Contains(t, byID[relRow].Error, "only object payloads")
	require.Equal(t, QuarantineAcceptFailed, byID[fallbackRow].Status)
	require.Contains(t, byID[fallbackRow].Error, "already written as a Thing object")
	require.Contains(t, byID[fallbackRow].Error, fallbackObjectID)
	require.Equal(t, QuarantineAcceptFailed, byID[missingID].Status)

	// The writer saw exactly the one acceptable payload.
	require.Len(t, writer.created, 1)
	require.Equal(t, "Personnel", writer.created[0].Type)
	require.Equal(t, "Ada", *writer.created[0].Key)
	require.NotNil(t, writer.created[0].ExtractionJobID, "lineage from the quarantine row is kept")

	// Open rows are the three that could not be accepted; the accepted one is
	// visible under "all" with its resolved object id. The fallback row stays
	// open too: refusing it is not a resolution.
	open, err := svc.ListQuarantine(ctx, projectID, "open", 100)
	require.NoError(t, err)
	require.Len(t, open, 3)

	all, err := svc.ListQuarantine(ctx, projectID, "all", 100)
	require.NoError(t, err)
	require.Len(t, all, 4)
	var accepted *QuarantineEntry
	for i := range all {
		if all[i].ID == personnelRow {
			accepted = &all[i]
		}
	}
	require.NotNil(t, accepted)
	require.Equal(t, QuarantineStatusAccepted, accepted.Status)
	require.NotNil(t, accepted.ResolvedAt)
	require.NotNil(t, accepted.ResolvedObjectID)
	require.Equal(t, writer.objectID.String(), *accepted.ResolvedObjectID)

	// Re-accepting the same row is reported as resolved, not accepted twice.
	again, err := svc.AcceptQuarantine(ctx, projectID, []string{personnelRow}, nil)
	require.NoError(t, err)
	require.Equal(t, 0, again.Accepted)
	require.Equal(t, 1, again.Failed)
	require.Len(t, writer.created, 1, "a closed row writes nothing")
}

// fakeQuarantineWriter records what the accept path asked the graph to write.
type fakeQuarantineWriter struct {
	created  []*graph.CreateGraphObjectRequest
	objectID uuid.UUID
	merged   bool
}

func (f *fakeQuarantineWriter) Create(_ context.Context, _ uuid.UUID, req *graph.CreateGraphObjectRequest, _ *uuid.UUID) (*graph.GraphObjectResponse, error) {
	f.created = append(f.created, req)
	return &graph.GraphObjectResponse{ID: f.objectID}, nil
}

func (f *fakeQuarantineWriter) CreateOrUpdate(_ context.Context, _ uuid.UUID, req *graph.CreateGraphObjectRequest, _ *uuid.UUID) (*graph.GraphObjectResponse, bool, error) {
	f.created = append(f.created, req)
	return &graph.GraphObjectResponse{ID: f.objectID}, !f.merged, nil
}

// fakeQuarantineSchemas reports a fixed effective schema.
type fakeQuarantineSchemas struct {
	installed map[string]agents.ObjectSchema
}

func (f fakeQuarantineSchemas) GetProjectSchemas(context.Context, string) (*ExtractionSchemas, error) {
	return &ExtractionSchemas{ObjectSchemas: f.installed}, nil
}

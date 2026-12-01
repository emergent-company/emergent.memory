package extraction

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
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

	t.Run("missing name is keyed by the quarantine row", func(t *testing.T) {
		row := &QuarantineEntry{
			ID:       uuid.NewString(),
			Kind:     "object",
			TypeName: "Personnel",
			Payload:  map[string]any{"properties": map[string]any{"role": "CTO"}},
		}
		req, err := quarantineAcceptRequest(row, installed)
		require.NoError(t, err)
		require.Nil(t, req.Name)
		require.NotNil(t, req.Key, "an unnamed payload is keyed by its row so a retry merges")
		require.Equal(t, quarantineAcceptObjectKey(row.ID), *req.Key)
		require.Equal(t, "CTO", req.Properties["role"])
	})

	t.Run("missing name and row id is the only unkeyed case", func(t *testing.T) {
		// A row read from the database always has an id; the unkeyed branch
		// exists only so a pure-shape request without one cannot panic.
		row := &QuarantineEntry{
			Kind:     "object",
			TypeName: "Personnel",
			Payload:  map[string]any{"properties": map[string]any{"role": "CTO"}},
		}
		req, err := quarantineAcceptRequest(row, installed)
		require.NoError(t, err)
		require.Nil(t, req.Key)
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

// TestQuarantineAcceptObjectKey pins the derived identity of an unnamed
// accepted payload: deterministic per row (so a retry or a concurrent accept
// upserts instead of writing a second object) and shaped as a machine key so
// the display layer never renders it as the object's title (#1684).
func TestQuarantineAcceptObjectKey(t *testing.T) {
	rowID := uuid.NewString()
	key := quarantineAcceptObjectKey(rowID)
	require.Equal(t, key, quarantineAcceptObjectKey(rowID), "the same row must always derive the same key")
	require.NotEqual(t, key, quarantineAcceptObjectKey(uuid.NewString()), "two rows must not share a key")
	require.True(t, strings.HasPrefix(key, "quarantine-accept-"))
	// The machine-key shape the display layer and migration 00311 treat as an
	// identity rather than a title.
	require.Regexp(t, `^[a-z0-9_-]+-[0-9a-f]{12}$`, key)
}

// TestQuarantineAcceptWriteError pins the split between a payload refusal,
// which a project member can act on and must see, and an internal failure,
// which stays in the server log (#1684).
func TestQuarantineAcceptWriteError(t *testing.T) {
	t.Run("a validation refusal is reported with its reason", func(t *testing.T) {
		err := apperror.ErrBadRequest.WithMessage("property validation failed: missing required field: role")
		got := quarantineAcceptWriteError("Personnel", err)
		require.Contains(t, got, `type "Personnel"`)
		require.Contains(t, got, "property validation failed: missing required field: role")
		require.NotContains(t, got, "server log")
	})

	t.Run("an internal failure points at the log", func(t *testing.T) {
		err := apperror.NewInternal("create object", errors.New("driver: connection reset"))
		got := quarantineAcceptWriteError("Personnel", err)
		require.Contains(t, got, `type "Personnel"`)
		require.Contains(t, got, "see the server log")
		require.NotContains(t, got, "connection reset", "an internal detail must not reach the admin surface")
	})

	t.Run("an unclassified error points at the log", func(t *testing.T) {
		got := quarantineAcceptWriteError("Personnel", errors.New("boom"))
		require.Contains(t, got, "see the server log")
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
		// An unnamed payload: its accept is keyed by the quarantine row, so a
		// retry after a failed row update merges instead of duplicating (#1684).
		{Kind: "object", TypeName: "Contract", Payload: map[string]any{"properties": map[string]any{"term": "12 months"}}},
		{Kind: "object", TypeName: "Vendor", Payload: map[string]any{"name": "Acme"}},
		{Kind: "relationship", TypeName: "REPORTS_TO", Payload: map[string]any{"source_ref": "a", "target_ref": "b"}},
		{Kind: "object", TypeName: "Widget", ObjectID: &fallbackObjectID, Payload: map[string]any{"name": "Ours"}},
	})
	require.NoError(t, err)
	require.Equal(t, 5, n)

	writer := &fakeQuarantineWriter{objectID: uuid.New()}
	svc.WithQuarantineAccept(writer, fakeQuarantineSchemas{installed: map[string]agents.ObjectSchema{
		"Personnel": {Name: "Personnel"},
		"Contract":  {Name: "Contract"},
		"Widget":    {Name: "Widget"},
	}})

	rows, err := svc.ListQuarantine(ctx, projectID, "open", 100)
	require.NoError(t, err)
	require.Len(t, rows, 5)
	var personnelRow, contractRow, vendorRow, relRow, fallbackRow string
	for _, row := range rows {
		switch row.TypeName {
		case "Personnel":
			personnelRow = row.ID
		case "Contract":
			contractRow = row.ID
		case "Vendor":
			vendorRow = row.ID
		case "Widget":
			fallbackRow = row.ID
		default:
			relRow = row.ID
		}
	}
	require.NotEmpty(t, personnelRow)
	require.NotEmpty(t, contractRow)
	require.NotEmpty(t, vendorRow)
	require.NotEmpty(t, relRow)
	require.NotEmpty(t, fallbackRow)

	missingID := uuid.NewString()
	result, err := svc.AcceptQuarantine(ctx, projectID, []string{personnelRow, contractRow, vendorRow, relRow, fallbackRow, missingID}, nil)
	require.NoError(t, err)
	require.Equal(t, 2, result.Accepted)
	require.Equal(t, 4, result.Failed)
	require.Len(t, result.Items, 6)

	byID := map[string]QuarantineAcceptItem{}
	for _, item := range result.Items {
		byID[item.ID] = item
	}
	require.Equal(t, QuarantineAcceptAccepted, byID[personnelRow].Status)
	require.Equal(t, writer.objectID.String(), byID[personnelRow].ObjectID)
	require.True(t, byID[personnelRow].Created)
	require.Equal(t, QuarantineAcceptAccepted, byID[contractRow].Status)
	require.Equal(t, QuarantineAcceptFailed, byID[vendorRow].Status)
	require.Contains(t, byID[vendorRow].Error, "not installed")
	require.Equal(t, QuarantineAcceptFailed, byID[relRow].Status)
	require.Contains(t, byID[relRow].Error, "only object payloads")
	require.Equal(t, QuarantineAcceptFailed, byID[fallbackRow].Status)
	require.Contains(t, byID[fallbackRow].Error, "already written as a Thing object")
	require.Contains(t, byID[fallbackRow].Error, fallbackObjectID)
	require.Equal(t, QuarantineAcceptFailed, byID[missingID].Status)

	// The writer saw exactly the two acceptable payloads, each under its own
	// identity: the named one keyed by name, the unnamed one by its row.
	require.Len(t, writer.created, 2)
	var personnelReq, contractReq *graph.CreateGraphObjectRequest
	for _, req := range writer.created {
		switch req.Type {
		case "Personnel":
			personnelReq = req
		case "Contract":
			contractReq = req
		}
	}
	require.NotNil(t, personnelReq)
	require.Equal(t, "Ada", *personnelReq.Key)
	require.NotNil(t, personnelReq.ExtractionJobID, "lineage from the quarantine row is kept")
	require.NotNil(t, contractReq)
	require.Nil(t, contractReq.Name)
	require.NotNil(t, contractReq.Key, "an unnamed accept must be keyed so a retry merges")
	require.Equal(t, quarantineAcceptObjectKey(contractRow), *contractReq.Key)

	// Open rows are the three that could not be accepted; the accepted ones are
	// visible under "all" with their resolved object id. The fallback row stays
	// open too: refusing it is not a resolution.
	open, err := svc.ListQuarantine(ctx, projectID, "open", 100)
	require.NoError(t, err)
	require.Len(t, open, 3)

	all, err := svc.ListQuarantine(ctx, projectID, "all", 100)
	require.NoError(t, err)
	require.Len(t, all, 5)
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
	require.Len(t, writer.created, 2, "a closed row writes nothing")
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

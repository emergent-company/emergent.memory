package extraction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Quarantine row states. A row is born "open"; a reviewer then either dismisses
// it (nothing is written) or accepts it (the stored payload is written to the
// graph as an object of the row's proposed type).
const (
	QuarantineStatusOpen      = "open"
	QuarantineStatusAccepted  = "accepted"
	QuarantineStatusDismissed = "dismissed"
)

// QuarantineAcceptStatus values reported per row by AcceptQuarantine.
const (
	QuarantineAcceptAccepted = "accepted"
	QuarantineAcceptFailed   = "failed"
)

// errQuarantineAcceptUnavailable is returned by AcceptQuarantine when the
// service was built without the graph writer or the effective-schema source.
// Accepting a payload writes a graph object of a type the project must have
// installed, so without those two reads the action cannot be performed safely;
// refusing is the correct answer rather than writing an unverifiable object.
var errQuarantineAcceptUnavailable = errors.New("quarantine accept is not configured on this service")

// QuarantineObjectWriter is the subset of the graph service the accept path
// needs. *graph.Service satisfies it: both writes validate the payload against
// the project's effective schema for the type (required properties, coercion)
// and record a version row, so an accepted payload is not a bare INSERT.
type QuarantineObjectWriter interface {
	Create(ctx context.Context, projectID uuid.UUID, req *graph.CreateGraphObjectRequest, actorID *uuid.UUID) (*graph.GraphObjectResponse, error)
	CreateOrUpdate(ctx context.Context, projectID uuid.UUID, req *graph.CreateGraphObjectRequest, actorID *uuid.UUID) (*graph.GraphObjectResponse, bool, error)
}

// QuarantineSchemaSource reports the project's effective (offered) object
// schemas — the same read strict typing filtered the payload against when the
// row was written. *MemorySchemaProvider satisfies it.
type QuarantineSchemaSource interface {
	GetProjectSchemas(ctx context.Context, projectID string) (*ExtractionSchemas, error)
}

// QuarantineReasonUnknownType is the reason recorded on a row whose payload was
// rejected because its type is outside the effective schema. The `thing`
// fallback records the same reason on the row it links to the root-typed object
// it wrote, and the `_unclassified` marker on that object carries it too, so one
// vocabulary names the rejection on both surfaces.
const QuarantineReasonUnknownType = "unknown_type"

// QuarantineItem is one dropped extraction result: an object or relationship
// whose type is not in the installed schema (strict typing). It is recorded so
// a reviewer can see what a run leaked instead of losing it silently.
type QuarantineItem struct {
	Kind     string         `json:"kind"`      // "object" | "relationship"
	TypeName string         `json:"type_name"` // the (unknown) type
	Payload  map[string]any `json:"payload"`   // the raw entity/relationship
	Reason   string         `json:"reason"`    // "unknown_type"
	// ObjectID is the graph object the payload was persisted as, set only by the
	// `thing` fallback: the row keeps the proposed type for review while pointing
	// at the root-typed object that now carries the content. Nil for a payload
	// that was not written (quarantine, drop, a refused fallback write, or a
	// fallback write the graph writer failed).
	ObjectID *string `json:"object_id,omitempty"`
}

// QuarantineEntry is a stored quarantine row returned to the admin surface.
type QuarantineEntry struct {
	ID         string         `json:"id"`
	ProjectID  string         `json:"project_id"`
	DocumentID *string        `json:"document_id,omitempty"`
	JobID      *string        `json:"job_id,omitempty"`
	Kind       string         `json:"kind"`
	TypeName   string         `json:"type_name"`
	Payload    map[string]any `json:"payload"`
	Reason     string         `json:"reason"`
	Status     string         `json:"status"`
	// ObjectID is the graph object a retained payload was persisted as (the
	// `thing` fallback). Null for a payload that was not written.
	ObjectID  *string   `json:"object_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// ResolvedObjectID is the object this row produced when a reviewer accepted
	// it. Null for a row that is still open or was dismissed.
	ResolvedObjectID *string    `json:"resolved_object_id,omitempty"`
	ResolvedAt       *time.Time `json:"resolved_at,omitempty"`
}

// QuarantineAcceptItem is the outcome of accepting one named quarantine row.
type QuarantineAcceptItem struct {
	ID       string `json:"id"`
	Status   string `json:"status"` // "accepted" | "failed"
	TypeName string `json:"type_name,omitempty"`
	ObjectID string `json:"object_id,omitempty"`
	// Created is true when the accept wrote a new graph object and false when
	// it merged into an existing object with the same (type, key).
	Created bool   `json:"created,omitempty"`
	Error   string `json:"error,omitempty"`
}

// AcceptQuarantineResult is the outcome of one AcceptQuarantine call. Rows are
// independent: one row whose type is still not installed does not stop the
// others from being accepted, and it stays open for a later retry.
type AcceptQuarantineResult struct {
	Accepted int                    `json:"accepted"`
	Failed   int                    `json:"failed"`
	Items    []QuarantineAcceptItem `json:"items"`
}

// ListQuarantine returns open quarantine rows for a project, newest first, up
// to limit. status filters by row status ("" or "open" are equivalent; the
// admin surface reads open rows).
func (s *ObjectExtractionJobsService) ListQuarantine(ctx context.Context, projectID string, status string, limit int) ([]QuarantineEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	q := s.db.NewSelect().
		Table("kb.extraction_quarantine").
		Where("project_id = ?", projectID).
		Order("created_at DESC").
		Limit(limit)
	if status != "" && status != "all" {
		q = q.Where("status = ?", status)
	}
	var rows []QuarantineEntry
	if err := q.Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("list quarantine: %w", err)
	}
	return rows, nil
}

// DismissQuarantine marks the given quarantine rows resolved for a project so a
// reviewer can clear items they have looked at. It resolves only rows that are
// still open, and returns how many it changed.
func (s *ObjectExtractionJobsService) DismissQuarantine(ctx context.Context, projectID string, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	res, err := s.db.NewUpdate().
		Table("kb.extraction_quarantine").
		Set("status = ?", QuarantineStatusDismissed).
		Set("resolved_at = now()").
		Where("project_id = ?", projectID).
		Where("id IN (?)", bun.In(ids)).
		Where("status = 'open'").
		Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("dismiss quarantine: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("dismiss quarantine rows: %w", err)
	}
	return int(n), nil
}

// AcceptQuarantine turns open quarantine rows into graph objects of their
// proposed type and marks them accepted (#1587). This is the action a reviewer
// needs once a discovery run has installed the type the payload was proposed
// as: without it the only ends are "open forever" or "dismiss and re-extract".
//
// Each row is accepted independently:
//
//   - only "object" payloads can be accepted. A relationship payload names its
//     endpoints by the extraction run's temp ids, which no longer resolve
//     outside that run, so it is refused rather than guessed at;
//   - the row's proposed type must be in the project's effective (offered)
//     schema. If it is not, the row stays open and the item reports why;
//   - the payload becomes a CreateGraphObjectRequest keyed by name, or — for a
//     payload with no name — by the quarantine row it came from (see
//     quarantineAcceptObjectKey), so a repeat accept merges into the object the
//     first one wrote instead of duplicating it. The graph service validates
//     the properties against the type's effective schema (required properties
//     included) before writing a version row;
//   - an accepted row records the created object id, so the accepted state
//     points at what it produced.
//
// The object write and the row update are not one transaction: the graph write
// commits first and the row is closed after it. A failure between them leaves
// the row open, which is safe — re-accepting is idempotent by (type, key),
// whether the payload was keyed by its name or by its row.
func (s *ObjectExtractionJobsService) AcceptQuarantine(ctx context.Context, projectID string, ids []string, actorID *uuid.UUID) (*AcceptQuarantineResult, error) {
	if len(ids) == 0 {
		return &AcceptQuarantineResult{Items: []QuarantineAcceptItem{}}, nil
	}
	if s.quarantineWriter == nil || s.quarantineSchemas == nil {
		return nil, errQuarantineAcceptUnavailable
	}
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, fmt.Errorf("project_id must be a valid UUID: %w", err)
	}
	schemas, err := s.quarantineSchemas.GetProjectSchemas(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("load effective schema: %w", err)
	}
	installed := map[string]agents.ObjectSchema{}
	if schemas != nil && schemas.ObjectSchemas != nil {
		installed = schemas.ObjectSchemas
	}

	rows, err := s.openQuarantineRows(ctx, projectID, ids)
	if err != nil {
		return nil, err
	}

	result := &AcceptQuarantineResult{Items: make([]QuarantineAcceptItem, 0, len(ids))}
	seen := make(map[string]bool, len(rows))
	for i := range rows {
		row := &rows[i]
		seen[row.ID] = true
		item := s.acceptQuarantineRow(ctx, projectUUID, row, installed, actorID)
		result.Items = append(result.Items, item)
		if item.Status == QuarantineAcceptAccepted {
			result.Accepted++
		} else {
			result.Failed++
		}
	}
	// A row that is not open (already accepted/dismissed) or belongs to another
	// project is reported rather than silently dropped from the result.
	for _, id := range ids {
		if seen[id] {
			continue
		}
		result.Items = append(result.Items, QuarantineAcceptItem{
			ID:     id,
			Status: QuarantineAcceptFailed,
			Error:  "quarantine row not found or not open",
		})
		result.Failed++
	}
	return result, nil
}

// openQuarantineRows loads the named open rows of a project.
func (s *ObjectExtractionJobsService) openQuarantineRows(ctx context.Context, projectID string, ids []string) ([]QuarantineEntry, error) {
	var rows []QuarantineEntry
	err := s.db.NewSelect().
		Table("kb.extraction_quarantine").
		Where("project_id = ?", projectID).
		Where("id IN (?)", bun.In(ids)).
		Where("status = ?", QuarantineStatusOpen).
		Order("created_at ASC").
		Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("load quarantine rows: %w", err)
	}
	return rows, nil
}

// acceptQuarantineRow writes one row's payload as a graph object of its
// proposed type and closes the row. Failures are reported, never returned:
// one bad row must not stop its siblings from being accepted.
func (s *ObjectExtractionJobsService) acceptQuarantineRow(
	ctx context.Context,
	projectUUID uuid.UUID,
	row *QuarantineEntry,
	installed map[string]agents.ObjectSchema,
	actorID *uuid.UUID,
) QuarantineAcceptItem {
	item := QuarantineAcceptItem{ID: row.ID, TypeName: row.TypeName}

	req, err := quarantineAcceptRequest(row, installed)
	if err != nil {
		item.Status = QuarantineAcceptFailed
		item.Error = err.Error()
		return item
	}

	// The accepted object is still derived from the run that produced the
	// payload: keep that lineage on the version row instead of losing it with
	// the quarantine entry.
	writeCtx := ctx
	inputs := make([]graph.SynthesisInput, 0, 2)
	if row.DocumentID != nil {
		if id, parseErr := uuid.Parse(*row.DocumentID); parseErr == nil {
			inputs = append(inputs, graph.SynthesisInput{Kind: graph.LineageInputDocument, ID: id})
		}
	}
	if row.JobID != nil {
		if id, parseErr := uuid.Parse(*row.JobID); parseErr == nil {
			inputs = append(inputs, graph.SynthesisInput{Kind: graph.LineageInputExtractionJob, ID: id})
			req.ExtractionJobID = &id
		}
	}
	if len(inputs) > 0 {
		writeCtx = graph.WithSynthesisInputs(writeCtx, inputs...)
	}

	var objectID uuid.UUID
	var created bool
	if req.Key != nil && *req.Key != "" {
		resp, wasCreated, writeErr := s.quarantineWriter.CreateOrUpdate(writeCtx, projectUUID, req, actorID)
		if writeErr != nil {
			s.log.Warn("quarantine accept: graph write failed",
				slog.String("quarantine_id", row.ID),
				slog.String("type", row.TypeName),
				logger.Error(writeErr))
			item.Status = QuarantineAcceptFailed
			item.Error = quarantineAcceptWriteError(row.TypeName, writeErr)
			return item
		}
		objectID, created = resp.ID, wasCreated
	} else {
		resp, writeErr := s.quarantineWriter.Create(writeCtx, projectUUID, req, actorID)
		if writeErr != nil {
			s.log.Warn("quarantine accept: graph write failed",
				slog.String("quarantine_id", row.ID),
				slog.String("type", row.TypeName),
				logger.Error(writeErr))
			item.Status = QuarantineAcceptFailed
			item.Error = quarantineAcceptWriteError(row.TypeName, writeErr)
			return item
		}
		objectID, created = resp.ID, true
	}

	res, err := s.db.NewUpdate().
		Table("kb.extraction_quarantine").
		Set("status = ?", QuarantineStatusAccepted).
		Set("resolved_at = now()").
		Set("resolved_object_id = ?::uuid", objectID.String()).
		Where("project_id = ?", projectUUID).
		Where("id = ?", row.ID).
		Where("status = ?", QuarantineStatusOpen).
		Exec(ctx)
	if err != nil {
		s.log.Warn("quarantine accept: closing the row failed",
			slog.String("quarantine_id", row.ID),
			slog.String("object_id", objectID.String()),
			logger.Error(err))
		item.Status = QuarantineAcceptFailed
		item.Error = "the object was written but the quarantine row could not be closed; retrying updates that object instead of duplicating it"
		// The object exists even though the row did not close, so report it: the
		// reviewer can find it, and the retry merges into it by (type, key).
		item.ObjectID = objectID.String()
		return item
	}
	if n, rowsErr := res.RowsAffected(); rowsErr == nil && n == 0 {
		// A concurrent dismiss/accept closed the row first. The object write is
		// idempotent by (type, key), so no duplicate was created.
		item.Status = QuarantineAcceptFailed
		item.Error = "quarantine row was resolved by another request"
		return item
	}

	item.Status = QuarantineAcceptAccepted
	item.ObjectID = objectID.String()
	item.Created = created
	return item
}

// quarantineAcceptRequest turns a stored object payload into the graph create
// request the accept path writes. It is the pure half of AcceptQuarantine: it
// decides whether the row can be accepted at all (kind, proposed type, type
// installed) and shapes the payload; property validation belongs to the graph
// service, which validates against the same effective schema.
func quarantineAcceptRequest(row *QuarantineEntry, installed map[string]agents.ObjectSchema) (*graph.CreateGraphObjectRequest, error) {
	if row.Kind != "object" {
		return nil, fmt.Errorf("quarantine row holds a %s payload; only object payloads can be accepted", row.Kind)
	}
	// A row written by the `thing` fallback already names the object that holds
	// its content: the payload was persisted as a root-typed object with an
	// `_unclassified` marker instead of being retained. Writing it again as its
	// proposed type would leave two objects with the same content, and the id is
	// not the identity a retype can trust either (it points at a staging row once
	// the run's branch is merged). Moving such an object to its proposed type is
	// its own action, so this one refuses rather than duplicating it.
	if row.ObjectID != nil && *row.ObjectID != "" {
		return nil, fmt.Errorf(
			"this payload was already written as a %s object (%s) by the unknown-type fallback; reclassify that object instead of accepting the row, which would create a duplicate",
			catalog.RootTypeName, *row.ObjectID,
		)
	}
	typeName := strings.TrimSpace(row.TypeName)
	if typeName == "" {
		typeName = strings.TrimSpace(payloadString(row.Payload["type"]))
	}
	if typeName == "" {
		return nil, errors.New("quarantine row has no proposed type")
	}
	if _, ok := installed[typeName]; !ok {
		return nil, fmt.Errorf("type %q is not installed for this project; install it, then accept the payload", typeName)
	}

	properties := map[string]any{}
	if raw, ok := row.Payload["properties"].(map[string]any); ok {
		for k, v := range raw {
			properties[k] = v
		}
	}
	name := strings.TrimSpace(payloadString(row.Payload["name"]))
	if name != "" {
		// Extraction keeps the object title in properties as well as in the
		// name column; mirror that so an accepted object is indistinguishable
		// from one the worker would have written.
		properties["name"] = name
	}
	if description := payloadString(row.Payload["description"]); description != "" {
		properties["description"] = description
	}

	req := &graph.CreateGraphObjectRequest{Type: typeName, Properties: properties}
	if name != "" {
		req.Name = &name
		// Keying on the name lets a repeat accept merge into the object the
		// first accept wrote, the same identity the extraction worker uses.
		req.Key = &name
	} else if rowID := strings.TrimSpace(row.ID); rowID != "" {
		key := quarantineAcceptObjectKey(rowID)
		req.Key = &key
	}
	return req, nil
}

// quarantineAcceptObjectKey is the (type, key) identity an accepted payload
// with no name is written under. An unnamed payload has no natural identity,
// and the graph write and the row update are not one transaction, so without a
// key a retry after a failed row update would write a second object — and two
// concurrent accepts of the same row would too. The quarantine row is the only
// identity stable across those attempts, so the key derives from it.
//
// The trailing 12 hex characters match the machine-key shape the display layer
// treats as an identity rather than a title (see apps/web-ui/gateway
// machineObjectKey), so this key never renders as the object's name.
func quarantineAcceptObjectKey(rowID string) string {
	hex := strings.ReplaceAll(strings.TrimSpace(rowID), "-", "")
	if len(hex) > 12 {
		hex = hex[len(hex)-12:]
	}
	return "quarantine-accept-" + hex
}

// quarantineAcceptWriteError renders a graph-write failure for the admin
// surface. A 4xx app error is a refusal of the payload itself — an object that
// does not satisfy the type's effective schema (a missing required property, an
// uncoercible value), a board-key or status rule — and its message is exactly
// the reason a reviewer has to fix, so it is reported verbatim. Everything else
// (driver, transaction, internal) is not actionable from that surface and stays
// in the server log.
func quarantineAcceptWriteError(typeName string, err error) string {
	prefix := "the object could not be written as type " + strconv.Quote(typeName)
	if appErr, ok := errors.AsType[*apperror.Error](err); ok &&
		appErr.HTTPStatus >= 400 && appErr.HTTPStatus < 500 && appErr.Message != "" {
		return prefix + ": " + appErr.Message
	}
	return prefix + "; see the server log"
}

// payloadString returns a string payload field, or "" for any other shape.
func payloadString(v any) string {
	s, _ := v.(string)
	return s
}

// QuarantineDropped persists dropped extraction results to
// kb.extraction_quarantine. documentID/jobID are optional provenance (nil when
// unknown, e.g. a chunk-sourced job). It returns the number of rows written.
// A failure writes nothing: it is a single batched insert so the quarantine
// cannot be half-populated, and the worker treats it as best-effort.
func (s *ObjectExtractionJobsService) QuarantineDropped(
	ctx context.Context,
	projectID string,
	documentID, jobID *string,
	items []QuarantineItem,
) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	for i := range items {
		if items[i].Reason == "" {
			items[i].Reason = QuarantineReasonUnknownType
		}
	}

	// One INSERT per item inside a single transaction is the simplest correct
	// batched write; the payload is marshalled per row so a malformed entity
	// cannot fail its siblings at the driver level.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin quarantine tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	written := 0
	for _, item := range items {
		payload, err := json.Marshal(item.Payload)
		if err != nil {
			s.log.Warn("quarantine: dropping unmarshalable payload",
				slog.String("type", item.TypeName), logger.Error(err))
			continue
		}
		_, err = tx.NewRaw(`
			INSERT INTO kb.extraction_quarantine
				(project_id, document_id, job_id, kind, type_name, payload, reason, object_id)
			VALUES (?, ?, ?, ?, ?, ?::jsonb, ?, ?)`,
			projectID, documentID, jobID, item.Kind, item.TypeName, string(payload), item.Reason, item.ObjectID,
		).Exec(ctx)
		if err != nil {
			return written, fmt.Errorf("insert quarantine row: %w", err)
		}
		written++
	}
	if err := tx.Commit(); err != nil {
		return written, fmt.Errorf("commit quarantine tx: %w", err)
	}
	return written, nil
}

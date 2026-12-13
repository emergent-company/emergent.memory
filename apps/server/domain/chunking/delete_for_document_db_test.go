package chunking

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestDeleteForDocumentRemovesOnlyThatDocumentsChunks pins the image-only
// re-parse path: when a document version has no text, the worker drops the
// chunks it had, because RecreateChunks refuses empty content and would
// otherwise leave chunks describing text the document no longer contains.
func TestDeleteForDocumentRemovesOnlyThatDocumentsChunks(t *testing.T) {
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "chunking_delete_for_document")
	defer tdb.Close()
	db := tdb.GetDB()

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	problemDocID := uuid.NewString()
	otherDocID := uuid.NewString()

	_, err := db.NewRaw(`INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?, 'Chunk Org', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?, 'Chunk Project', ?, now(), now())`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)
	for _, id := range []string{problemDocID, otherDocID} {
		_, err = db.NewRaw(`INSERT INTO kb.documents (id, project_id, filename, created_at, updated_at)
			VALUES (?, ?, 'doc.txt', now(), now())`, id, projectID).Exec(ctx)
		require.NoError(t, err)
	}
	for _, chunk := range []struct{ docID, text string }{
		{problemDocID, "old text one"},
		{problemDocID, "old text two"},
		{otherDocID, "unrelated text"},
	} {
		_, err = db.NewRaw(`INSERT INTO kb.chunks (id, document_id, chunk_index, text, created_at, updated_at)
			VALUES (?, ?, (SELECT COUNT(*) FROM kb.chunks WHERE document_id = ?), ?, now(), now())`,
			uuid.NewString(), chunk.docID, chunk.docID, chunk.text).Exec(ctx)
		require.NoError(t, err)
	}

	svc := &Service{db: db, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	n, err := svc.DeleteForDocument(ctx, projectID, problemDocID)
	require.NoError(t, err)
	require.Equal(t, 2, n)

	var remaining int
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.chunks WHERE document_id = ?`, problemDocID).Scan(ctx, &remaining))
	require.Zero(t, remaining, "the image-only document must keep no stale chunks")

	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.chunks WHERE document_id = ?`, otherDocID).Scan(ctx, &remaining))
	require.Equal(t, 1, remaining, "another document's chunks must be untouched")

	// Deleting again is a no-op, not an error: a retried parse runs it again.
	n, err = svc.DeleteForDocument(ctx, projectID, problemDocID)
	require.NoError(t, err)
	require.Zero(t, n)

	// A caller that passes another project's document id deletes nothing.
	otherProjectID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?, 'Other Org', now(), now())`, otherProjectID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?, 'Other Project', ?, now(), now())`, otherProjectID, otherProjectID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`INSERT INTO kb.chunks (id, document_id, chunk_index, text, created_at, updated_at)
		VALUES (?, ?, (SELECT COUNT(*) FROM kb.chunks WHERE document_id = ?), 'foreign text', now(), now())`, uuid.NewString(), otherDocID, otherDocID).Exec(ctx)
	require.NoError(t, err)
	n, err = svc.DeleteForDocument(ctx, otherProjectID, otherDocID)
	require.NoError(t, err)
	require.Zero(t, n, "a project must not delete another project's chunks")
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.chunks WHERE document_id = ?`, otherDocID).Scan(ctx, &remaining))
	require.Equal(t, 2, remaining, "the foreign project's delete must not touch these chunks")
}

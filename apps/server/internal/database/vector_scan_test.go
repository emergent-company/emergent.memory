package database

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// fakeVectorScanConn records the statements the session-tuning helper issues and
// can be told to fail them.
type fakeVectorScanConn struct {
	execs []string
	err   error
}

func (f *fakeVectorScanConn) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, sql)
	return pgconn.CommandTag{}, f.err
}

// TestEnableIterativeVectorScan_StrictOrderOnNewConnection pins the #1410 fix:
// every pooled connection must turn on pgvector's iterative scan with strict
// ordering, so a project-filtered ANN query keeps scanning until enough rows
// pass the filter instead of stopping at the first ef_search candidates.
func TestEnableIterativeVectorScan_StrictOrderOnNewConnection(t *testing.T) {
	conn := &fakeVectorScanConn{}

	enableIterativeVectorScan(context.Background(), conn, testLogger())

	if len(conn.execs) != 1 {
		t.Fatalf("exec calls = %d, want 1", len(conn.execs))
	}
	got := conn.execs[0]
	if !strings.Contains(got, "hnsw.iterative_scan") || !strings.Contains(got, "strict_order") {
		t.Fatalf("setting = %q, want hnsw.iterative_scan = strict_order", got)
	}
}

// TestEnableIterativeVectorScan_FailureDoesNotFailConnection guards the
// best-effort contract: an extension that does not know the setting (pgvector <
// 0.8) must not make pgxpool discard the connection — the failure is logged, not
// returned — while still being visible in the logs.
func TestEnableIterativeVectorScan_FailureDoesNotFailConnection(t *testing.T) {
	conn := &fakeVectorScanConn{err: errors.New(`unrecognized configuration parameter "hnsw.iterative_scan"`)}

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))

	enableIterativeVectorScan(context.Background(), conn, log) // must not panic

	if len(conn.execs) != 1 {
		t.Fatalf("exec calls = %d, want 1", len(conn.execs))
	}
	if !strings.Contains(logs.String(), "iterative scan") {
		t.Fatalf("warning not logged, got %q", logs.String())
	}
}

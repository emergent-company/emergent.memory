package database

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// hnswIterativeScanSetting configures pgvector's iterative index scan on every
// pooled connection.
//
// A pgvector HNSW scan returns at most `hnsw.ef_search` candidates (default 40)
// per traversal, and predicates written above the scan are applied afterwards.
// Every Memory vector search is project-scoped (and often namespace- or
// document-state-scoped), so on a shared corpus the scan can happen to visit
// chains owned by other projects and hand back zero or only a handful of rows
// even when the project holds thousands of matching chunks — the caller's LIMIT
// is never reached. Whether that happens is a planner-statistics accident, not
// a property of project size, so results can change silently after ANALYZE.
// Measured on a 35k-chunk corpus: 2 of 10 projects returned 0 rows for all 20
// queries, 4 returned the full 10, and disabling the index scan returned 10
// rows every time (issue #1410).
//
// pgvector 0.8 added `hnsw.iterative_scan`, which keeps scanning (raising
// ef_search) until the executor has enough tuples passing the filter or
// `hnsw.max_scan_tuples` (default 20000) is reached. `strict_order` retains
// distance ordering, so a query whose ORDER BY is the vector distance keeps the
// index scan under its LIMIT and stops pulling once enough project rows pass;
// `relaxed_order` may return candidates out of distance order, which forces the
// planner to sort and consume the whole scan window. The scan is still capped,
// so a project holding a vanishing fraction of a very large corpus can still
// come up short; raising hnsw.max_scan_tuples is an operator decision, not
// something this hook should impose globally.
//
// PostgreSQL accepts a dotted extension GUC as a custom placeholder before
// pgvector's library is loaded into the backend, so this runs safely in
// AfterConnect. Against pgvector < 0.8 the value merely stays an inert
// placeholder (no error), which preserves the previous behaviour.
const hnswIterativeScanSetting = "SET hnsw.iterative_scan = 'strict_order'"

// vectorScanConn is the subset of *pgx.Conn needed to tune a new connection.
type vectorScanConn interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// enableIterativeVectorScan installs pgvector's iterative scan on conn.
//
// It is best-effort. The tuning is a search-quality knob, not a requirement for
// using the connection: if the extension does not recognize the setting (or a
// future release rejects it) the server must still start and serve requests, so
// the failure is logged and swallowed rather than propagated to pgxpool, which
// would discard the connection and fail the acquisition.
func enableIterativeVectorScan(ctx context.Context, conn vectorScanConn, log *slog.Logger) {
	if _, err := conn.Exec(ctx, hnswIterativeScanSetting); err != nil {
		log.Warn("could not enable pgvector iterative scan; project-filtered vector search may return fewer rows than requested",
			logger.Error(err))
	}
}

package migrate

import (
	"database/sql"
	"fmt"
	"io"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// OpenDB opens dsn as a *sql.DB whose connections forward every PostgreSQL
// NOTICE and INFO to w.
//
// The pgx stdlib driver leaves OnNotice unset, and pgx drops a notice when no
// handler is installed. A migration that reports what it did through
// `RAISE NOTICE`/`RAISE INFO` — 00330 does, for every retired duplicate type —
// therefore printed nothing at all under `cmd/migrate` (issue #1664): the run
// looked like it had nothing to say. Routing the server's notices to stderr is
// what makes those lines an operator report instead of dead SQL.
func OpenDB(dsn string, w io.Writer) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	cfg.OnNotice = NoticeHandler(w)
	return stdlib.OpenDB(*cfg), nil
}

// NoticeHandler returns a pgconn notice handler that writes each notice to w.
//
// The handler is called from whatever goroutine owns the connection, and a
// pool may serve concurrent statements, so the writes are serialised: two
// notices must not interleave into one unreadable line. Severity is printed as
// PostgreSQL's own label (NOTICE, INFO, WARNING, …) so an operator can tell the
// migration's report lines apart from a driver-level warning.
func NoticeHandler(w io.Writer) pgconn.NoticeHandler {
	var mu sync.Mutex
	return func(_ *pgconn.PgConn, n *pgconn.Notice) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = io.WriteString(w, noticeLine(n))
	}
}

// noticeLine renders one notice as the lines an operator reads: the severity
// and message, then DETAIL and HINT when the server supplied them.
func noticeLine(n *pgconn.Notice) string {
	if n == nil {
		return ""
	}
	line := fmt.Sprintf("%s: %s\n", noticeSeverity(n), n.Message)
	if n.Detail != "" {
		line += fmt.Sprintf("DETAIL: %s\n", n.Detail)
	}
	if n.Hint != "" {
		line += fmt.Sprintf("HINT: %s\n", n.Hint)
	}
	return line
}

// noticeSeverity prefers the unlocalised severity: Severity is translated to
// the server's lc_messages locale, and a migration log line is matched by grep.
func noticeSeverity(n *pgconn.Notice) string {
	if n.SeverityUnlocalized != "" {
		return n.SeverityUnlocalized
	}
	if n.Severity != "" {
		return n.Severity
	}
	return "NOTICE"
}

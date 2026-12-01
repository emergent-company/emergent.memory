package migrate

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// lockedBuffer records what the notice handler writes. The handler may be
// called from a connection-owning goroutine, so reads and writes go through a
// mutex rather than relying on the test's single goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestOpenDBForwardsNotices is the regression guard for issue #1664 against a
// real server: OpenDB must install a notice handler, so a migration's
// `RAISE NOTICE`/`RAISE INFO` report lines reach the operator instead of being
// dropped by pgx. The statements are exactly the shapes 00330 raises: one
// NOTICE carrying per-row detail and one INFO summary.
func TestOpenDBForwardsNotices(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "migrate_notice")
	t.Cleanup(tdb.Close)

	var out lockedBuffer
	db, err := OpenDB(tdb.Config.Database.DSN(), &out)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		DO $$
		BEGIN
			RAISE NOTICE '00330: retired duplicate type % as % in project %', 'Gadget', 'Gadget~superseded-aaaaaaaa', '22222222-2222-4222-8222-222222222222';
			RAISE INFO '00330: retired % duplicate type row(s)', 1;
		END
		$$;
	`); err != nil {
		t.Fatalf("raise notices: %v", err)
	}

	got := out.String()
	for _, want := range []string{
		"NOTICE: 00330: retired duplicate type Gadget as Gadget~superseded-aaaaaaaa in project 22222222-2222-4222-8222-222222222222",
		"INFO: 00330: retired 1 duplicate type row(s)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("notice output %q does not contain %q", got, want)
		}
	}
}

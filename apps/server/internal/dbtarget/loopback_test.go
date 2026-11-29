package dbtarget

import "testing"

// TestIsLoopbackDSN pins the guard that makes a mutating run against a laptop
// database deliberate. It fails closed: every form it cannot interpret is local,
// because a keyword/value DSN, a socket host or an unparseable URL all point at
// some database and a refusal a flag can override is recoverable.
func TestIsLoopbackDSN(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		want bool
	}{
		{"localhost", "postgres://emergent:pw@localhost:5432/emergent?sslmode=disable", true},
		{"localhost uppercase", "postgres://emergent:pw@LOCALHOST:5432/emergent", true},
		{"localhost trailing dot", "postgres://emergent:pw@localhost.:5432/emergent", true},
		{"ipv4 loopback", "postgres://emergent:pw@127.0.0.1:5432/emergent?sslmode=disable", true},
		{"ipv4 loopback alternate", "postgres://emergent:pw@127.1.2.3:5432/emergent", true},
		{"ipv6 loopback", "postgres://emergent:pw@[::1]:5432/emergent", true},
		{"wildcard bind", "postgres://emergent:pw@0.0.0.0:5432/emergent", true},
		{"no host is a unix socket", "postgres:///emergent", true},
		{"keyword dsn, localhost", "host=localhost dbname=emergent user=emergent", true},
		{"keyword dsn, quoted loopback", "host='127.0.0.1' user=emergent", true},
		{"keyword dsn, unix socket", "host=/var/run/postgresql dbname=emergent", true},
		{"keyword dsn, no host key", "dbname=emergent user=emergent", true},
		{"multi-host with a loopback member", "postgres://emergent:pw@db:5432,localhost:5432/emergent", true},
		{"container name", "postgres://emergent:pw@db:5432/emergent", false},
		{"remote host", "postgres://emergent:pw@db.example.com:5432/emergent", false},
		{"multi-host, all remote", "postgres://emergent:pw@db1:5432,db2:5432/emergent", false},
		{"keyword dsn, remote", "host=db.example.com dbname=emergent", false},
		{"empty dsn", "", true},
		{"unparseable url", "postgres://[::1:5432/emergent", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsLoopbackDSN(tc.dsn); got != tc.want {
				t.Fatalf("IsLoopbackDSN(%q) = %v, want %v", tc.dsn, got, tc.want)
			}
		})
	}
}

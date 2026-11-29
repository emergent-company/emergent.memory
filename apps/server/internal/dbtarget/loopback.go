package dbtarget

import (
	"net"
	"net/url"
	"strings"
)

// IsLoopbackDSN reports whether dsn targets this machine, so a mutating command
// run against a laptop database needs a deliberate flag.
//
// It differs from Target.IsLoopback because it inspects the *connection string*
// rather than a resolved Host field: it understands pgx's URL form (including a
// multi-host authority) and the libpq keyword/value form.
//
// It fails closed: a DSN it cannot interpret is treated as local. The guard is the
// only thing making a destructive local run deliberate, so "unknown" must not read
// as "remote" — a keyword/value DSN, a unix-socket host or an unparseable URL all
// point at *some* database, and refusing one a flag can override is recoverable
// while a silent run against the wrong database is not.
func IsLoopbackDSN(dsn string) bool {
	hosts, ok := dsnHosts(dsn)
	if !ok {
		return true
	}
	for _, host := range hosts {
		if isLocalHost(host) || strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") {
			return true
		}
	}
	return false
}

// dsnHosts returns the host(s) a DSN names. pgx accepts a URL (including a
// multi-host authority) and the libpq keyword/value form; ok is false when no host
// can be determined, which the caller treats as local.
func dsnHosts(dsn string) ([]string, bool) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, false
	}
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return nil, false
		}
		// Hostname() strips brackets from an IPv6 literal; a comma-separated
		// multi-host authority comes back in Host, so take it from there.
		authority := u.Host
		if i := strings.LastIndex(authority, "@"); i >= 0 {
			authority = authority[i+1:]
		}
		var hosts []string
		for _, part := range strings.Split(authority, ",") {
			part = strings.TrimSpace(part)
			// Drop a port: the last colon that is not inside brackets.
			if strings.HasPrefix(part, "[") {
				if end := strings.Index(part, "]"); end >= 0 {
					hosts = append(hosts, strings.ToLower(strings.Trim(part[:end+1], "[]")))
				}
				continue
			}
			if i := strings.LastIndex(part, ":"); i >= 0 && strings.Count(part, ":") == 1 {
				part = part[:i]
			}
			hosts = append(hosts, strings.ToLower(part))
		}
		if len(hosts) == 0 {
			return nil, true
		}
		return hosts, true
	}
	// libpq keyword/value form, e.g. `host=/var/run/postgresql user=emergent`.
	for _, field := range splitLibpqFields(dsn) {
		key, value, found := strings.Cut(field, "=")
		if found && strings.EqualFold(strings.TrimSpace(key), "host") {
			return []string{strings.ToLower(strings.Trim(strings.TrimSpace(value), "'\""))}, true
		}
	}
	return nil, false
}

// splitLibpqFields splits a keyword/value DSN on unquoted whitespace.
func splitLibpqFields(dsn string) []string {
	var (
		fields  []string
		current strings.Builder
		quote   rune
	)
	for _, r := range dsn {
		switch {
		case quote != 0:
			current.WriteRune(r)
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
			current.WriteRune(r)
		case r == ' ' || r == '\t' || r == '\n':
			if current.Len() > 0 {
				fields = append(fields, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(r)
		}
	}
	if current.Len() > 0 {
		fields = append(fields, current.String())
	}
	return fields
}

// isLocalHost reports whether host names this machine (or "no particular
// interface", which is equally local). An empty host is a unix socket.
func isLocalHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.Trim(h, "[]")
	h = strings.TrimSuffix(h, ".")
	switch h {
	case "", "localhost", "localhost.localdomain", "0.0.0.0", "::", "::1":
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}

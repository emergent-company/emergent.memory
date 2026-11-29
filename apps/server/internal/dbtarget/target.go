// Package dbtarget resolves the PostgreSQL target from the environment for the
// operator commands that dial it directly.
//
// emergent-migrate and emergent-schemaregistry run in the same container with the
// same environment, and the repair command is expected to run right after the
// migration fails, so they must agree on where that is. Keeping the resolution in
// one place makes that agreement structural: a precedence change or a new variable
// cannot silently send one command somewhere the other does not go.
//
// Precedence (both commands, and anything else that calls Resolve):
//
//   - DATABASE_URL, when set, is a complete override;
//   - otherwise host is the first non-empty of DB_HOST, POSTGRES_HOST,
//     MEMORY_PG_HOST, port of DB_PORT, POSTGRES_PORT, MEMORY_PG_PORT, user of
//     POSTGRES_USER, MEMORY_PG_USER, database of POSTGRES_DATABASE, POSTGRES_DB,
//     MEMORY_PG_DB, and sslmode of DB_SSL_MODE, POSTGRES_SSL_MODE.
//
// Missing values fall back to built-in defaults, including the historical
// localhost:5432 footgun. Callers must fail closed on that implicit loopback
// target: Decide does it for mutating migrate commands, and the schemaregistry
// command guards its own mutating run with IsLoopbackDSN.
package dbtarget

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// Target describes the resolved PostgreSQL target for an operator command.
//
// Resolution understands both the tool's historical DB_HOST/DB_PORT names and
// the POSTGRES_HOST/POSTGRES_PORT names used by the rest of the stack (compose
// services, .env, the container entrypoint), plus MEMORY_PG_* as a lowest
// precedence alias. The resolved target is always logged before connecting so
// the operator can see exactly where a command will run.
type Target struct {
	Host     string
	Port     string
	User     string
	Database string
	SSLMode  string
	// ApplicationName is reported to Postgres as application_name so connections
	// are identifiable in pg_stat_activity. Each command supplies its own default
	// and DB_APPLICATION_NAME overrides it.
	ApplicationName string
	// Password is kept only to build the DSN. It is never included in LogLine.
	Password string

	// hostSource names the env pair (or the built-in default) that supplied the
	// host, e.g. "DB_HOST/DB_PORT", "POSTGRES_HOST/POSTGRES_PORT",
	// "MEMORY_PG_HOST/MEMORY_PG_PORT", "DATABASE_URL" or "built-in default".
	hostSource string
	// explicitHost is true when the host came from an environment variable
	// rather than the built-in localhost default.
	explicitHost bool
	// conflictEnv records a host env var that is set, non-loopback, and points
	// somewhere other than the resolved host (e.g. "POSTGRES_HOST=db"). A
	// non-empty value means the resolution is ambiguous.
	conflictEnv string
}

// IsLoopback reports whether Host is a loopback / local-only address.
func (t Target) IsLoopback() bool {
	h := strings.ToLower(strings.TrimSpace(t.Host))
	h = strings.Trim(h, "[]")
	switch h {
	case "localhost", "127.0.0.1", "::1", "0.0.0.0":
		return true
	default:
		return false
	}
}

// ConflictWarning describes an ambiguous loopback resolution: a host variable
// points somewhere else, or no host was configured at all. Both are the shapes
// that silently run an operator command against a laptop database. It returns ""
// when the resolution is unambiguous (including every non-loopback target).
func (t Target) ConflictWarning() string {
	if !t.IsLoopback() {
		return ""
	}
	if t.conflictEnv != "" {
		return fmt.Sprintf("%s points somewhere other than the resolved loopback host %s; pass -allow-localhost only if the local database is the intended target",
			t.conflictEnv, t.Host)
	}
	if !t.explicitHost {
		return fmt.Sprintf("no database host was configured, so the target defaults to %s; set POSTGRES_HOST (or DB_HOST/DATABASE_URL)", t.Host)
	}
	return ""
}

// LogLine renders the resolved target for operator-visible startup logging.
// It must never include the password.
func (t Target) LogLine() string {
	return fmt.Sprintf("target: host=%s port=%s user=%s database=%s sslmode=%s (host source: %s)",
		t.Host, t.Port, t.User, t.Database, t.SSLMode, t.hostSource)
}

// DSN builds a libpq connection string from the resolved components. It is
// assembled with net/url so that IPv6 hosts are bracketed ([::1]:5432) and
// URI-reserved characters in the user or password are escaped rather than
// producing a malformed connection string.
func (t Target) DSN() string {
	query := url.Values{"sslmode": {t.SSLMode}}
	if t.ApplicationName != "" {
		query.Set("application_name", t.ApplicationName)
	}
	u := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(t.User, t.Password),
		Host:     net.JoinHostPort(t.Host, t.Port),
		Path:     "/" + t.Database,
		RawQuery: query.Encode(),
	}
	return u.String()
}

// ConnectionURL returns the URL the command should dial.
//
// When DATABASE_URL is set it is used verbatim (preserving any parameters the
// resolver does not model, e.g. search_path), with application_name ensured on
// it — an empty or absent application_name gets the resolved value, an explicit
// one already in the URL wins. When DATABASE_URL is empty the DSN built from the
// resolved components is used. This keeps application_name on BOTH resolution
// paths, which a plain target.DSN() would miss: a caller that used the raw
// DATABASE_URL when set would silently drop the command's application_name.
func (t Target) ConnectionURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return t.DSN(), nil
	}
	if t.ApplicationName == "" {
		return raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid DATABASE_URL: %w", err)
	}
	q := u.Query()
	if strings.TrimSpace(q.Get("application_name")) != "" {
		return raw, nil
	}
	q.Set("application_name", t.ApplicationName)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Decide is the outcome of the fail-closed check on a resolved target.
type Decision struct {
	Refuse bool
	Reason string // populated when Refuse is true
	Warn   string // populated when the run is allowed but suspicious
}

// Resolve resolves the target from the environment.
//
// defaultApplicationName is the command's own application_name (e.g.
// "memory-migrate" or "memory-schemaregistry"); DB_APPLICATION_NAME overrides it.
// A DATABASE_URL that already names an application_name keeps that value.
func Resolve(getenv func(string) string, defaultApplicationName string) (Target, error) {
	if raw := strings.TrimSpace(getenv("DATABASE_URL")); raw != "" {
		t, err := parseDatabaseURL(raw)
		if err != nil {
			return Target{}, err
		}
		if t.ApplicationName == "" {
			t.ApplicationName = applicationName(getenv, defaultApplicationName)
		}
		t.conflictEnv = detectConflict(getenv, t.Host)
		return t, nil
	}

	host := firstNonEmpty(getenv, "DB_HOST", "POSTGRES_HOST", "MEMORY_PG_HOST")
	hostSource := "built-in default"
	switch {
	case host == "":
		host = "localhost"
	case strings.TrimSpace(getenv("DB_HOST")) != "":
		hostSource = "DB_HOST/DB_PORT"
	case strings.TrimSpace(getenv("POSTGRES_HOST")) != "":
		hostSource = "POSTGRES_HOST/POSTGRES_PORT"
	default:
		hostSource = "MEMORY_PG_HOST/MEMORY_PG_PORT"
	}

	port := firstNonEmpty(getenv, "DB_PORT", "POSTGRES_PORT", "MEMORY_PG_PORT")
	if port == "" {
		port = "5432"
	}
	user := firstNonEmpty(getenv, "POSTGRES_USER", "MEMORY_PG_USER")
	if user == "" {
		user = "emergent"
	}
	database := firstNonEmpty(getenv, "POSTGRES_DATABASE", "POSTGRES_DB", "MEMORY_PG_DB")
	if database == "" {
		database = "emergent"
	}
	sslMode := firstNonEmpty(getenv, "DB_SSL_MODE", "POSTGRES_SSL_MODE")
	if sslMode == "" {
		sslMode = "disable"
	}

	pass := getenv("POSTGRES_PASSWORD")

	// Build the fully-resolved (except credentials) target even when the
	// password is missing, so the caller can still print the target line and
	// apply the fail-closed rule before reporting the credential error.
	t := Target{
		Host:            host,
		Port:            port,
		User:            user,
		Database:        database,
		SSLMode:         sslMode,
		ApplicationName: applicationName(getenv, defaultApplicationName),
		Password:        pass,
		hostSource:      hostSource,
		explicitHost:    hostSource != "built-in default",
		conflictEnv:     detectConflict(getenv, host),
	}
	if pass == "" {
		return t, fmt.Errorf("POSTGRES_PASSWORD or DATABASE_URL must be set")
	}
	return t, nil
}

// parseDatabaseURL parses a full connection string into a Target.
func parseDatabaseURL(raw string) (Target, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return Target{}, fmt.Errorf("invalid DATABASE_URL: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return Target{}, fmt.Errorf("invalid DATABASE_URL: missing scheme or host")
	}

	port := u.Port()
	if port == "" {
		port = "5432"
	}
	// u.User is nil when the URL carries no userinfo (e.g.
	// postgres://host:5432/db); treat that as an empty user/password instead of
	// dereferencing it.
	var user, pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	database := strings.TrimPrefix(u.Path, "/")
	if database == "" {
		database = "emergent"
	}
	sslMode := u.Query().Get("sslmode")
	if sslMode == "" {
		sslMode = "disable"
	}
	appName := u.Query().Get("application_name")

	return Target{
		Host:            u.Hostname(),
		Port:            port,
		User:            user,
		Database:        database,
		SSLMode:         sslMode,
		ApplicationName: appName,
		Password:        pass,
		hostSource:      "DATABASE_URL",
		explicitHost:    true,
	}, nil
}

// applicationName resolves the application_name connections report to Postgres.
// DB_APPLICATION_NAME overrides the caller's default; each command passes a name
// that distinguishes it from the server pool in pg_stat_activity.
func applicationName(getenv func(string) string, defaultName string) string {
	if v := strings.TrimSpace(getenv("DB_APPLICATION_NAME")); v != "" {
		return v
	}
	return defaultName
}

// detectConflict returns "NAME=value" for the first host env var that is set,
// non-loopback, and does not match resolvedHost. Conflicts are only meaningful
// when the resolved host is loopback: a non-loopback target is unambiguous and
// is the documented winner of the precedence order. Loopback values never count
// as conflicts with each other because they all name localhost.
func detectConflict(getenv func(string) string, resolvedHost string) string {
	if !(Target{Host: resolvedHost}).IsLoopback() {
		return ""
	}
	for _, name := range []string{"DB_HOST", "POSTGRES_HOST", "MEMORY_PG_HOST"} {
		value := strings.TrimSpace(getenv(name))
		if value == "" {
			continue
		}
		if (Target{Host: value}).IsLoopback() {
			continue
		}
		if !strings.EqualFold(value, resolvedHost) {
			return name + "=" + value
		}
	}
	return ""
}

// Decide implements the fail-closed policy for mutating migrate commands.
//
// Mutating commands (up, up-to, down, mark-applied) refuse to run against a
// loopback target unless the target was requested explicitly and unambiguously,
// or the operator passed -allow-localhost. Read-only commands are always
// allowed so the target can still be inspected.
func Decide(t Target, mutating bool, allowLocalhost bool) Decision {
	if !mutating || !t.IsLoopback() {
		return Decision{}
	}
	if allowLocalhost {
		return Decision{Warn: fmt.Sprintf(
			"targeting loopback address %s:%s (-allow-localhost)", t.Host, t.Port)}
	}
	if t.conflictEnv != "" {
		return Decision{Refuse: true, Reason: fmt.Sprintf(
			"refusing to run against loopback target %s:%s while %s points elsewhere; set the target explicitly or pass -allow-localhost to override",
			t.Host, t.Port, t.conflictEnv)}
	}
	if !t.explicitHost {
		return Decision{Refuse: true, Reason: fmt.Sprintf(
			"refusing to run: no database host was configured, so the target would default to loopback %s:%s; set DB_HOST/POSTGRES_HOST/DATABASE_URL or pass -allow-localhost to override",
			t.Host, t.Port)}
	}
	return Decision{Warn: fmt.Sprintf(
		"target is loopback (%s:%s) and was set explicitly; verify this is intended", t.Host, t.Port)}
}

// IsMutatingCommand reports whether a migrate command writes to the target
// database.
func IsMutatingCommand(command string) bool {
	switch command {
	case "up", "up-to", "down", "mark-applied":
		return true
	default:
		return false
	}
}

// firstNonEmpty returns the first non-empty value among keys, in order.
func firstNonEmpty(getenv func(string) string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(getenv(key)); value != "" {
			return value
		}
	}
	return ""
}

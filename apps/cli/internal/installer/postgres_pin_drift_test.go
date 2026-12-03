package installer

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The Postgres pin is duplicated by hand, like the compose topology in
// healthcheck_drift_test.go: the two constants here, the static copies the CLI
// never rewrites for an existing install, and the two CI workflows that start a
// database (`server.yml`'s DB-backed job and the required `ci` job's schema
// guard). Deliberately no count in this sentence: a number here went stale the
// first time a copy was added, which is the drift this test exists to catch.
// A half-bump fails badly rather
// than loudly:
//
//   - an 18 runtime image with a 17 upgrade image upgrades the cluster to 17
//     while the server expects 18;
//   - a static copy left on pg17 keeps installs made from the compose files on
//     the old major, where no upgrade is ever triggered for them;
//   - an 18 image without PGDATA refuses to start against a volume mounted at
//     the legacy path, and a fresh install would initialise outside the volume —
//     the data would live in the container layer and vanish with it.
//
// Environment is any because the sources mix the mapping form (db) with the
// list form other services use; only the db service is inspected.
type composeDBService struct {
	Image       string   `yaml:"image"`
	Environment any      `yaml:"environment"`
	Volumes     []string `yaml:"volumes"`
}

// envValue reads one variable from either accepted compose environment shape.
func envValue(environment any, key string) string {
	switch env := environment.(type) {
	case map[string]any:
		if value, ok := env[key]; ok {
			return value.(string)
		}
	case []any:
		for _, entry := range env {
			if pair, ok := entry.(string); ok {
				if name, value, found := strings.Cut(pair, "="); found && name == key {
					return value
				}
			}
		}
	}
	return ""
}

func TestSelfHostedPostgresPinDrift(t *testing.T) {
	root := repoRootWithDeploy(t)
	sources := []composeSource{
		{"CLI template (GetDockerComposeTemplate)", GetDockerComposeTemplate()},
		{"deploy/self-hosted/docker-compose.yml", readFileString(t, filepath.Join(root, "deploy", "self-hosted", "docker-compose.yml"))},
		{"deploy/self-hosted/docker-compose.local.yml", readFileString(t, filepath.Join(root, "deploy", "self-hosted", "docker-compose.local.yml"))},
		{"deploy/self-hosted/install-online.sh heredoc", composeHeredocFromInstallScript(t, root)},
	}

	const pgData = "/var/lib/postgresql/data"

	for _, src := range sources {
		var doc struct {
			Services map[string]composeDBService `yaml:"services"`
		}
		if err := yaml.Unmarshal([]byte(src.body), &doc); err != nil {
			t.Fatalf("%s: parse compose document: %v", src.name, err)
		}
		db, ok := doc.Services["db"]
		if !ok {
			t.Fatalf("%s: no db service — the source is not the expected compose document", src.name)
		}

		if db.Image != PostgresImage {
			t.Errorf("%s: db.image = %q, want %q (bump the static copies together with PostgresImage)", src.name, db.Image, PostgresImage)
		}
		if got := envValue(db.Environment, "PGDATA"); got != pgData {
			t.Errorf("%s: db.environment.PGDATA = %q, want %q: the pg18 entrypoint refuses to start when the volume is mounted at the legacy path without it, and a fresh install would initialise outside the volume", src.name, got, pgData)
		}
		mounted := false
		for _, volume := range db.Volumes {
			if strings.HasSuffix(volume, ":"+pgData) {
				mounted = true
				break
			}
		}
		if !mounted {
			t.Errorf("%s: no volume mount ends in %q, so PGDATA names a directory that is not persisted", src.name, pgData)
		}
	}
}

// TestPostgresPinsAgreeOnMajorAndDistro keeps the runtime image, the in-place
// upgrade image and the major-version constant moving together.
func TestPostgresPinsAgreeOnMajorAndDistro(t *testing.T) {
	runtimeMatch := regexp.MustCompile(`:pg(\d+)-`).FindStringSubmatch(PostgresImage)
	if runtimeMatch == nil {
		t.Fatalf("PostgresImage = %q does not look like <repo>:pg<major>-<distro>", PostgresImage)
	}
	runtimeMajor, err := strconv.Atoi(runtimeMatch[1])
	if err != nil {
		t.Fatalf("parse major from PostgresImage %q: %v", PostgresImage, err)
	}
	if runtimeMajor != PostgresMajorVersion {
		t.Errorf("PostgresImage is major %d but PostgresMajorVersion is %d: the upgrade flow decides from the constant, so a half-bump either skips a needed upgrade or upgrades past what the image runs", runtimeMajor, PostgresMajorVersion)
	}

	upgradeMatch := regexp.MustCompile(`:(\d+)-`).FindStringSubmatch(pgUpgradeImage)
	if upgradeMatch == nil {
		t.Fatalf("pgUpgradeImage = %q does not look like <repo>:<major>-<distro>", pgUpgradeImage)
	}
	upgradeMajor, err := strconv.Atoi(upgradeMatch[1])
	if err != nil {
		t.Fatalf("parse major from pgUpgradeImage %q: %v", pgUpgradeImage, err)
	}
	if upgradeMajor != PostgresMajorVersion {
		t.Errorf("pgUpgradeImage is major %d but PostgresMajorVersion is %d", upgradeMajor, PostgresMajorVersion)
	}

	// pg_upgrade rebuilds every index with the upgrade image's libc. If the two
	// images disagree on the distro, the cluster ends up ordered by a collation
	// the running server does not use, and its recorded collation version names
	// a libc neither of them has.
	distro := func(image string) string {
		if i := strings.LastIndex(image, "-"); i >= 0 {
			return image[i+1:]
		}
		return ""
	}
	if runtimeDistro, upgradeDistro := distro(PostgresImage), distro(pgUpgradeImage); runtimeDistro != upgradeDistro {
		t.Errorf("PostgresImage runs %q but pgUpgradeImage is built on %q: keep the distros equal so pg_upgrade rebuilds the indexes under the libc the server actually uses", runtimeDistro, upgradeDistro)
	}
}

// TestTestStacksPinTheShippedPostgresImage keeps the stacks the suites run on
// the image the product ships.
//
// This is the gap #2270 fell through: the self-hosted composes and the CLI
// template were pinned to 18 while e2e/docker-compose.yml and the integration DB
// in server.yml still pulled pg17, so the e2e and integration suites never ran
// the major every install and hosted environment runs. Nothing failed, because
// no test compared the test surfaces with the shipped one.
func TestTestStacksPinTheShippedPostgresImage(t *testing.T) {
	root := repoRootWithDeploy(t)

	// The API e2e stack. Its database service is named test-db, not db.
	var stack struct {
		Services map[string]composeDBService `yaml:"services"`
	}
	e2ePath := filepath.Join(root, "e2e", "docker-compose.yml")
	if err := yaml.Unmarshal([]byte(readFileString(t, e2ePath)), &stack); err != nil {
		t.Fatalf("parse %s: %v", e2ePath, err)
	}
	db, ok := stack.Services["test-db"]
	if !ok {
		t.Fatalf("%s: no test-db service, so the e2e database pin could not be checked", e2ePath)
	}
	if db.Image != PostgresImage {
		t.Errorf("%s: test-db.image = %q, want %q: the e2e suite must run the major the product ships, or a major-upgrade-only bug ships untested",
			e2ePath, db.Image, PostgresImage)
	}

	// The same PGDATA rule the shipping composes follow, applied only when the
	// stack actually mounts a data volume: the pg18 entrypoint initialises at
	// /var/lib/postgresql/18/docker, so a volume mounted at the legacy path
	// without PGDATA would stay empty and the cluster would live in the
	// container layer. test-db mounts only init.sql today, so this guards the
	// change that adds one rather than describing the stack as it is.
	for _, volume := range db.Volumes {
		// A single part is an anonymous volume: the container path on its own.
		// It is the shape most likely to be written by hand, so it is checked
		// rather than skipped.
		target := strings.Split(volume, ":")[0]
		if parts := strings.Split(volume, ":"); len(parts) > 1 {
			target = parts[1]
		}
		if !strings.HasPrefix(target, "/var/lib/postgresql") {
			continue
		}
		if pgdata := envValue(db.Environment, "PGDATA"); pgdata != target {
			t.Errorf("%s: test-db mounts %q but sets PGDATA to %q: the pg18 entrypoint would initialise outside the mount and the data would live in the container layer",
				e2ePath, target, pgdata)
		}
	}

	// The integration database CI starts: server.yml's DB-backed job. It must
	// run the shipped major -- a bump that updated only the self-hosted composes
	// would have the integration suite run a Postgres the product no longer
	// ships. (`ci.yml` no longer starts a database: #1725 moved the
	// schema-documentation guard to an on-demand `task schema:dbml`, so the
	// required `ci` job starts no container at all.)
	for _, workflow := range []string{"server.yml"} {
		workflowPath := filepath.Join(root, ".github", "workflows", workflow)
		images := regexp.MustCompile(`pgvector/pgvector:[A-Za-z0-9._-]+`).FindAllString(readFileString(t, workflowPath), -1)
		if len(images) == 0 {
			t.Fatalf("%s starts no pgvector image, so the integration DB pin could not be checked", workflowPath)
		}
		for _, image := range images {
			if image != PostgresImage {
				t.Errorf("%s starts %q, want %q: the integration suite must run the shipped major", workflowPath, image, PostgresImage)
			}
		}
	}
}

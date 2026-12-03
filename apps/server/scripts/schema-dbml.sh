#!/usr/bin/env bash
#
# Render the database schema as DBML (see cmd/schema-dbml).
#
# Ad hoc by design: the output is build output and is gitignored, the same way
# the OpenAPI spec is. Nothing in CI verifies it, because nothing needs to — a
# migration PR no longer has to regenerate a checked-in artefact.
#
# Usage:
#   scripts/schema-dbml.sh            # -> dist/schema.dbml
#   scripts/schema-dbml.sh --check    # exit 1 when dist/schema.dbml is stale
#
# The database it renders:
#   1. DATABASE_URL, if set
#   2. otherwise a throwaway pgvector container, migrated from the embedded
#      migrations
#
# Either way it is migrated to head before rendering, so the schema always
# matches the migrations in the working tree. cmd/migrate prints the resolved
# target before it runs anything.
#
# Env:
#   SCHEMA_DBML_OUT  output path (default: dist/schema.dbml)
#   SCHEMA_DBML_IMAGE  throwaway Postgres image (default: pgvector/pgvector:pg18-trixie)

set -euo pipefail

mode=render
case "${1:-}" in
  --check) mode=check ;;
  "") ;;
  *)
    echo "usage: $0 [--check]" >&2
    exit 2
    ;;
esac

out="${SCHEMA_DBML_OUT:-dist/schema.dbml}"
image="${SCHEMA_DBML_IMAGE:-pgvector/pgvector:pg18-trixie}"
container="schema-dbml-$$"
started_container=""

cleanup() {
  if [ -n "$started_container" ]; then
    docker rm -f "$started_container" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

dsn="${DATABASE_URL:-}"

# No implicit .env/POSTGRES_* inference: the repo's tracked .env points at a
# localhost database whose credentials belong to whoever started the stack, and
# a render command should not fail (or quietly migrate the wrong database)
# because of ambient configuration. To render your own database, set DATABASE_URL
# (e.g. `set -a; . .env; set +a; task schema:dbml`).
if [ -z "$dsn" ] && [ -n "${POSTGRES_HOST:-}" ]; then
  echo "schema-dbml: ignoring POSTGRES_* from the environment — set DATABASE_URL to render that database" >&2
fi

if [ -z "$dsn" ]; then
  echo "schema-dbml: no DATABASE_URL/POSTGRES_* set — starting a throwaway $image" >&2
  docker run -d --name "$container" \
    -e POSTGRES_USER=postgres \
    -e POSTGRES_PASSWORD=postgres \
    -e POSTGRES_DB=emergent \
    -p 127.0.0.1::5432 \
    "$image" >/dev/null
  started_container="$container"

  host_port=$(docker port "$container" 5432/tcp | head -1 | awk -F: '{print $NF}')
  if [ -z "$host_port" ]; then
    echo "schema-dbml: could not determine the Postgres host port" >&2
    docker logs "$container" || true
    exit 1
  fi
  for _ in $(seq 1 60); do
    docker exec "$container" pg_isready -U postgres >/dev/null 2>&1 && break
    sleep 2
  done
  if ! docker exec "$container" pg_isready -U postgres >/dev/null 2>&1; then
    echo "schema-dbml: Postgres did not become ready" >&2
    docker logs "$container" || true
    exit 1
  fi
  dsn="postgres://postgres:postgres@127.0.0.1:${host_port}/emergent?sslmode=disable"
fi

# Introspection reads a migrated catalog, so migrate first. DATABASE_URL is
# passed explicitly: downstream commands must render the database they just
# migrated, not one a stale POSTGRES_* resolves to.
DATABASE_URL="$dsn" go run ./cmd/migrate -c up -allow-localhost

if [ "$mode" = check ]; then
  go run ./cmd/schema-dbml -database-url "$dsn" -check -out "$out"
else
  mkdir -p "$(dirname "$out")"
  go run ./cmd/schema-dbml -database-url "$dsn" -out "$out"
  echo "wrote $out"
fi

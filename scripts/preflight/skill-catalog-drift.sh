#!/usr/bin/env bash
# Curated skill catalog drift check (issue #1689).
#
# apps/server/pkg/skillbundle/catalog/curated (index.json + one directory per
# row) is a reviewed snapshot: a curated row may only point at content that went
# through cmd/refresh-skill-catalog and a PR. This gate re-validates the
# committed snapshot against its own guardrails:
#
#   - every curated row records a permissive SPDX licence (missing licence is
#     refused, not listed),
#   - every ref is owner/repo@<40-hex commit>#path (a branch is not a pin),
#   - every row's digest matches the bytes it ships, so a hand-edited SKILL.md
#     or supporting file cannot ride along with the reviewed ref,
#   - the snapshot and curated/sources.txt name the same skills in the same
#     order, pinned to the same commits, and index.json lists every entry
#     directory exactly once (an unlisted file inside an entry directory, and a
#     stray directory, both fail rather than being committed and never shipped),
#   - every embedded built-in skill still parses under the shared bundle rules.
#
# The judgements live in catalog_test.go so they run in the nested module's
# `go test ./...` step too; this wrapper is what the required `ci` job's
# Preflight guards and lefthook's pre-commit run. It executes the whole catalog
# package, not a -run subset, so a renamed test cannot make it silently pass.
#
# Hermetic: reads only the checked-out tree, no network, no database.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

if ! command -v go >/dev/null 2>&1; then
  echo "skill-catalog-drift: go not found on PATH" >&2
  exit 1
fi

cd "$root/apps/server/pkg/skillbundle"
# GOWORK=off on purpose: the module is staged on its own in the image builds,
# so the gate must pass without the workspace union supplying dependencies.
if ! GOWORK=off go test -count=1 ./catalog/; then
  echo "skill-catalog-drift: curated or built-in catalog failed validation" >&2
  echo "  refresh a reviewed snapshot with: (cd apps/server && go run ./cmd/refresh-skill-catalog)" >&2
  exit 1
fi

echo "skill-catalog-drift: OK (catalog snapshot is pinned and licence-gated)"

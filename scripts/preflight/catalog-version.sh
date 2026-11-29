#!/usr/bin/env bash
# Fail when a branch changes the shipped schemaorg catalogue without reserving a
# version above the base branch's (issue #1419).
#
# WHY. The pack version is not a property of a branch -- it is the next unused
# number -- so two lanes that open on the same day each pick one by hand and both
# pick the same. That already happened: two catalogue lanes shipped 1.7.0 in
# parallel and neither could know the other's number, so the collision surfaced
# only in a rebase, three lanes later, with a squash message left permanently
# wrong. The hand-typed type count was worse: it could not tell a stale tree from
# a complete one. The count is now derived from the data files (see
# apps/server/domain/catalog/catalog_test.go), and this guard covers the number:
# a branch that changes the catalogue must carry a version ABOVE the base
# branch's, so a lane whose base moved past its version fails at its own CI
# instead of at someone else's merge.
#
# Rules, for apps/server/domain/catalog/data/:
#   1. The manifest version is MAJOR.MINOR.PATCH, all numeric.
#   2. If the branch changes any file under data/ (types, relationships, the
#      manifest itself), its version must be strictly greater than the base
#      branch's version.
# A branch that does not touch data/ is not required to bump anything (a rebase
# onto a newer base is the ordinary case).
#
# Offline is tolerated the same way as the sibling preflight scripts
# (migration-number.sh, base-check.sh): warn-and-skip when the base ref cannot be
# read and no cached ref exists.
#
# Usage: scripts/preflight/catalog-version.sh
#   PREFLIGHT_BASE (or GITHUB_BASE_REF) names the base branch; default dev.
set -euo pipefail

root="$(git rev-parse --show-toplevel)"
cd "$root"

base_branch="${PREFLIGHT_BASE:-${GITHUB_BASE_REF:-dev}}"
base="origin/$base_branch"
data_dir="apps/server/domain/catalog/data"
manifest="$data_dir/00-manifest.yaml"

# Refresh the base ref with an explicit refspec (#956): a tag named like the
# branch makes the bare-name fetch resolve the tag, leave origin/<branch> stale,
# and compare this branch against an old tip -- exactly the stale number this
# guard exists to catch.
if ! git fetch --quiet --no-tags origin \
     "+refs/heads/$base_branch:refs/remotes/origin/$base_branch" 2>/dev/null; then
  if git rev-parse --verify --quiet "$base" >/dev/null 2>&1; then
    echo "catalog-version: WARNING could not reach origin; using cached $base" >&2
  else
    echo "catalog-version: WARNING could not reach origin and no cached $base; skipping" >&2
    exit 0
  fi
fi

if ! git rev-parse --verify --quiet "$base" >/dev/null 2>&1; then
  echo "catalog-version: WARNING $base unavailable; skipping" >&2
  exit 0
fi

# version_of prints the top-level `version:` value of a manifest read from stdin.
version_of() {
  awk '
    /^version:[[:space:]]*/ {
      v = $0
      sub(/^version:[[:space:]]*/, "", v)
      sub(/[[:space:]]+$/, "", v)
      gsub(/["\047]/, "", v)
      print v
      exit
    }
  '
}

if [ ! -f "$manifest" ]; then
  echo "catalog-version: WARNING $manifest not found; skipping" >&2
  exit 0
fi

branch_version="$(version_of <"$manifest")"
base_manifest="$(git show "$base:$manifest" 2>/dev/null || true)"
if [ -z "$base_manifest" ]; then
  echo "catalog-version: WARNING $base has no $manifest; skipping" >&2
  exit 0
fi
base_version="$(printf '%s\n' "$base_manifest" | version_of)"

# Numeric MAJOR.MINOR.PATCH is what cmp_versions reads; refuse anything else
# rather than comparing nonsense.
semver_ok() {
  printf '%s' "$1" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'
}

status=0
if ! semver_ok "$branch_version"; then
  echo "catalog-version: FAIL $manifest version '${branch_version}' is not MAJOR.MINOR.PATCH (numeric)" >&2
  status=1
fi
if ! semver_ok "$base_version"; then
  echo "catalog-version: FAIL $base:$manifest version '${base_version}' is not MAJOR.MINOR.PATCH (numeric)" >&2
  status=1
fi
if [ "$status" -ne 0 ]; then
  exit 1
fi

# cmp_versions prints gt, lt or eq. Components beyond the third are not read;
# semver_ok already refused them.
cmp_versions() {
  awk -v a="$1" -v b="$2" 'BEGIN {
    na = split(a, x, "."); nb = split(b, y, ".")
    for (i = 1; i <= 3; i++) {
      xi = (i <= na ? x[i] + 0 : 0)
      yi = (i <= nb ? y[i] + 0 : 0)
      if (xi > yi) { print "gt"; exit }
      if (xi < yi) { print "lt"; exit }
    }
    print "eq"
  }'
}

# next_patch is the number a lane should reserve (the base version with its patch
# component bumped). It is a suggestion, not a rule: minor/major bumps are
# allowed, only "strictly above base" is required.
next_patch() {
  awk -v v="$1" 'BEGIN {
    n = split(v, p, ".")
    printf "%d.%d.%d\n", p[1] + 0, p[2] + 0, p[3] + 1
  }'
}

# The branch's own change set: merge-base(base, HEAD)..HEAD, so a base that has
# advanced under the branch does not appear as a (negative) change. The manifest
# is inside data/, so any version edit also selects this check.
changed_files="$(git diff --name-only "$base...HEAD" -- "$data_dir" 2>/dev/null || true)"
changed="$(printf '%s\n' "$changed_files" | grep -c . || true)"

if [ "$changed" -eq 0 ]; then
  echo "catalog-version: OK ($branch_version; branch does not change catalogue data)"
  exit 0
fi

if [ "$(cmp_versions "$branch_version" "$base_version")" != "gt" ]; then
  echo "catalog-version: FAIL the branch changes $changed file(s) under $data_dir but its version is $branch_version, not above base ($base_branch) $base_version" >&2
  echo "catalog-version: FAIL reserve the next unused number, $(next_patch "$base_version"), in $manifest" >&2
  echo "catalog-version: FAIL and bump the version literal in apps/server/domain/catalog/catalog_test.go with it" >&2
  exit 1
fi

echo "catalog-version: OK ($branch_version > base $base_version; $changed catalogue file(s) changed)"

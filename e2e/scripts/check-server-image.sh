#!/usr/bin/env bash
# check-server-image.sh — refuse a compose e2e server image that was not built
# from this checkout (#1786).
#
# WHY. `task -d e2e server:start` (and therefore `test:compose`) starts the
# stack from ${MEMORY_SERVER_IMAGE}, defaulting to
# ghcr.io/emergent-company/memory-server:latest. The only publisher of that tag
# is .github/workflows/publish-self-hosted-images.yml, which runs on `push:
# tags: v*`, `workflow_dispatch` and a weekly cron. Its `latest` alias is gated
# on `is_default_branch`, which a tag push never satisfies, so in practice
# `latest` is the last release (or last manual dispatch), never `dev`. A
# host-run e2e of unreleased API surface then exercises old code: a route the
# checkout adds is absent from the router, answers 404, and the failure reads
# like the feature is broken rather than the image being stale. That is exactly
# how the skill-import API e2e was misread twice while landing #1730-#1780.
#
# The image records the commit it was built from in the OCI revision label
# (org.opencontainers.image.revision). The publish workflow sets it through
# docker/metadata-action; deploy/self-hosted/Dockerfile.server stamps it from
# its GIT_COMMIT build arg; and `task -d e2e server:build` passes the checkout's
# HEAD to both. So compare that label with HEAD and fail loudly, -- before the
# stack starts when the image is already local, and -- after it starts when
# compose had to pull it.
#
# Exit codes:
#   0  verified, or nothing to verify: no docker, no daemon, no git checkout,
#      an image not yet pulled, or an image with no revision label. Every one
#      of those prints a warning, because silence is the bug this fixes.
#   1  the image records a revision that is not this checkout's HEAD.
#      MEMORY_E2E_ALLOW_IMAGE_MISMATCH=1 downgrades that to a warning.
#   2  usage error.
#
# Path handling is pure bash on purpose. The hermetic suite runs this script
# with PATH pointed at an empty directory to prove that a host without docker
# is warned, not failed; calling `dirname` (or any other external command)
# before the docker probe turns that case into a crash on runners whose bash
# rejects `cd ""`. Keep the pre-probe prefix to builtins only.
#
# Usage: check-server-image.sh [--after-start]

set -euo pipefail

default_image=ghcr.io/emergent-company/memory-server:latest
image=${MEMORY_SERVER_IMAGE:-$default_image}

after_start=no
case "${1:-}" in
  "") ;;
  --after-start) after_start=yes ;;
  *)
    printf 'usage: %s [--after-start]\n' "${0##*/}" >&2
    exit 2
    ;;
esac

say() { printf '  %s\n' "$*"; }
warn() { printf '  WARNING: %s\n' "$*" >&2; }

# `server:build` is named in every remedy below because a warning without a
# one-command fix is how the stale image survives review.
remedy() {
  printf '%s\n' \
    '         build the server from this tree:      task -d e2e server:build' \
    '         then run against that build:          MEMORY_SERVER_IMAGE=memory-server:local task -d e2e test:compose' \
    '         or keep an older image on purpose:    MEMORY_E2E_ALLOW_IMAGE_MISMATCH=1' >&2
}

if ! command -v docker >/dev/null 2>&1; then
  warn "docker not found; cannot verify that ${image} was built from this checkout"
  exit 0
fi

# Only now may the script touch the filesystem's helper commands: with docker
# present the host is normal enough that `cd`/`git`/`docker` all exist.
script_dir=${BASH_SOURCE[0]%/*}
if [ "$script_dir" = "${BASH_SOURCE[0]}" ]; then
  script_dir=.
fi
here=$(cd "$script_dir" && pwd)
root=${MEMORY_E2E_REPO_ROOT:-$(cd "$here/../.." && pwd)}

if ! head_rev=$(git -C "$root" rev-parse HEAD 2>/dev/null); then
  warn "${root} is not a git checkout; cannot verify that ${image} was built from it"
  exit 0
fi

if ! docker info >/dev/null 2>&1; then
  warn "docker daemon unreachable; cannot verify that ${image} was built from this checkout"
  exit 0
fi

if ! docker image inspect "$image" >/dev/null 2>&1; then
  if [ "$after_start" = yes ]; then
    warn "server image ${image} is still not present locally after the stack started; its revision is unverified"
    exit 0
  fi
  say "server image ${image} is not present locally yet; it will be pulled when the stack starts"
  if [ "$image" = "$default_image" ]; then
    say "note: :latest tracks releases, not dev, so the pull will not contain unreleased API surface;"
    say "      the revision is verified again once the image is local (after the stack starts)"
  fi
  exit 0
fi

revision=$(docker image inspect \
  --format '{{ with index .Config.Labels "org.opencontainers.image.revision" }}{{ . }}{{ end }}' \
  "$image" 2>/dev/null || true)
case "$revision" in
  unknown) revision="" ;;
esac

if [ -z "$revision" ]; then
  warn "server image ${image} carries no org.opencontainers.image.revision label, so its revision cannot be verified"
  if [ "$image" = "$default_image" ]; then
    warn "the published :latest is a release snapshot, not dev; an e2e of unreleased API surface will test old code"
  else
    warn "a local build gets the label from --build-arg GIT_COMMIT=... (or --label org.opencontainers.image.revision=...)"
  fi
  remedy
  exit 0
fi

# A short 12-char label and the full 40-char HEAD name the same commit; accept
# a prefix match in either direction, but only once it is long enough to be a
# commit id rather than a coincidence.
same_revision() {
  local a=$1 b=$2
  [ ${#a} -ge 7 ] && [ ${#b} -ge 7 ] || return 1
  case "$a" in "$b"*) return 0 ;; esac
  case "$b" in "$a"*) return 0 ;; esac
  return 1
}

if same_revision "$revision" "$head_rev"; then
  say "server image ${image} was built from ${revision:0:12} (this checkout's HEAD)"
  if [ "$after_start" = no ]; then
    # HEAD matching is not the whole story: uncommitted changes under the
    # image's inputs are not in it either, and the same trap follows.
    dirty=$(git -C "$root" status --porcelain -- apps/server apps/cli deploy/self-hosted 2>/dev/null | head -3 || true)
    if [ -n "$dirty" ]; then
      warn "the image matches HEAD but these paths have uncommitted changes it does not contain:"
      printf '%s\n' "$dirty" | sed 's/^/    /' >&2
    fi
  fi
  exit 0
fi

printf '  ERROR: server image %s was built from %s, but this checkout is at %s\n' \
  "$image" "${revision:0:12}" "${head_rev:0:12}" >&2
printf '         host-run e2e would exercise the image code, not this tree: a route\n' >&2
printf '         this checkout adds answers 404 and reads like a feature bug (#1786).\n' >&2
if [ -n "${MEMORY_E2E_ALLOW_IMAGE_MISMATCH:-}" ]; then
  warn "continuing anyway because MEMORY_E2E_ALLOW_IMAGE_MISMATCH is set"
  exit 0
fi
remedy
exit 1

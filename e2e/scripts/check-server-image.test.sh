#!/usr/bin/env bash
# Hermetic regression suite for e2e/scripts/check-server-image.sh (#1786).
#
# WHY. The guard exists to keep one judgement honest: "was this compose e2e
# server image built from the checkout that is about to run the tests?". Get it
# permissive and the stale `memory-server:latest` release snapshot keeps being
# served silently -- the defect #1786 records, where a route the checkout added
# answered 404 and read like product breakage across two review rounds. Get it
# strict and every unlabelled image becomes a hard stop, including CI's own
# locally built one, so lanes learn to bypass the gate with the escape hatch.
#
# Every case runs the real script against a throwaway git repository and a stub
# `docker` on PATH (no daemon, no network, no images). The last cases keep the
# guard wired into `task -d e2e server:start` and scripts/preflight/all.sh: a
# guard nobody calls is a guard nobody runs.
#
# Usage:
#   e2e/scripts/check-server-image.test.sh
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
bash_bin=$(command -v bash)
script="$here/check-server-image.sh"
e2e_dir=$(cd "$here/.." && pwd)
repo_root=$(cd "$e2e_dir/.." && pwd)
all_sh="$repo_root/scripts/preflight/all.sh"

for cmd in git mktemp sed head grep; do
  command -v "$cmd" >/dev/null 2>&1 || {
    printf 'FAIL [server-image]: %s is required\n' "$cmd" >&2
    exit 2
  }
done

failures=0
checks=0
out=""
status=0
ok() {
  checks=$((checks + 1))
  printf 'ok   [server-image]: %s\n' "$1"
}
no() {
  checks=$((checks + 1))
  failures=$((failures + 1))
  printf 'FAIL [server-image]: %s\n' "$1" >&2
  if [ -n "${out:-}" ]; then
    printf '%s\n' "$out" | sed 's/^/    /' >&2
  fi
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# ── stub docker ────────────────────────────────────────────────────────────
# `image inspect` answers the presence probe and, with --format, prints the
# revision label the fake image carries. STUB_IMAGE_PRESENT=0 makes the image
# absent; the real daemon's error text is reproduced closely enough for the
# probe, which only reads the exit status.
mkdir -p "$tmp/bin" "$tmp/empty"
cat > "$tmp/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -u
case "${1:-}" in
  info) exit 0 ;;
  image)
    case "${2:-}" in
      inspect)
        if [ "${STUB_IMAGE_PRESENT:-1}" != 1 ]; then
          echo "Error response from daemon: No such image" >&2
          exit 1
        fi
        if [ "${3:-}" = "--format" ]; then
          printf '%s' "${STUB_LABEL_REV:-}"
        fi
        exit 0
        ;;
    esac
    ;;
esac
echo "stub docker: unexpected arguments: $*" >&2
exit 99
STUB
chmod +x "$tmp/bin/docker"

# ── fixture repository ─────────────────────────────────────────────────────
repo=""
head_rev=""
new_repo() {
  repo="$tmp/repo"
  rm -rf "$repo"
  mkdir -p "$repo/apps/server" "$repo/apps/cli" "$repo/deploy/self-hosted"
  git -C "$repo" init -q -b dev
  git -C "$repo" config user.email test@example.com
  git -C "$repo" config user.name test
  echo one > "$repo/apps/server/main.go"
  git -C "$repo" add -A >/dev/null
  git -C "$repo" commit -qm fixture
  head_rev=$(git -C "$repo" rev-parse HEAD)
}

case_image=""
case_label=""
case_present=1
case_allow=""
case_repo=""
run_check() { # run_check [script args...]
  status=0
  out=$(PATH="$tmp/bin:$PATH" \
    MEMORY_E2E_REPO_ROOT="${case_repo:-$repo}" \
    MEMORY_SERVER_IMAGE="$case_image" \
    STUB_LABEL_REV="$case_label" \
    STUB_IMAGE_PRESENT="$case_present" \
    MEMORY_E2E_ALLOW_IMAGE_MISMATCH="$case_allow" \
    bash "$script" "$@" 2>&1) || status=$?
}

expect_status() { # expect_status <want> <label>
  if [ "$status" = "$1" ]; then
    ok "$2"
  else
    no "$2 (exit $status, want $1)"
  fi
}

expect_out() { # expect_out <literal> <label>
  if printf '%s\n' "$out" | grep -Fq -- "$1"; then
    ok "$2"
  else
    no "$2 (missing: $1)"
  fi
}

expect_no_out() { # expect_no_out <literal> <label>
  if printf '%s\n' "$out" | grep -Fq -- "$1"; then
    no "$2 (unexpected: $1)"
  else
    ok "$2"
  fi
}

reset_case() {
  case_image=""
  case_label=""
  case_present=1
  case_allow=""
  case_repo=""
  new_repo
}

default_image=ghcr.io/emergent-company/memory-server:latest

# 1. The published image records the release commit, so the default image on a
#    dev checkout is a mismatch: refuse, and name the remedy.
reset_case
case_label=b3fbffacdeadbeefcafe0123456789abcdef0000
run_check
expect_status 1 "a default-image revision that is not HEAD is refused"
expect_out "$default_image" "the refusal names the image"
expect_out "was built from b3fbffacdead" "the refusal names the image's revision"
expect_out "task -d e2e server:build" "the refusal names the one-command remedy"
expect_out "MEMORY_E2E_ALLOW_IMAGE_MISMATCH=1" "the refusal names the escape hatch"

# 2. The same mismatch after the stack pulled the image is refused too: the
#    pre-start call could not have seen it.
reset_case
case_label=b3fbffacdeadbeefcafe0123456789abcdef0000
run_check --after-start
expect_status 1 "a mismatch found after the pull is refused"

# 3. HEAD built into the image: pass.
reset_case
case_label="$head_rev"
run_check
expect_status 0 "the image built from HEAD passes"
expect_out "was built from ${head_rev:0:12}" "the pass names the verified revision"

# 4. A short label that prefixes HEAD names the same commit: pass.
reset_case
case_label="${head_rev:0:12}"
run_check
expect_status 0 "a short revision label prefixing HEAD passes"

# 5. A short HEAD-side prefix of a full label also names the same commit.
#    (The publish workflow has shipped both lengths.)
reset_case
case_label="${head_rev}0000"
run_check
expect_status 0 "a label that HEAD prefixes passes"

# 6. An explicit escape hatch keeps an old image runnable, loudly.
reset_case
case_label=b3fbffacdeadbeefcafe0123456789abcdef0000
case_allow=1
run_check
expect_status 0 "MEMORY_E2E_ALLOW_IMAGE_MISMATCH downgrades the refusal"
expect_out "continuing anyway" "the downgraded run says it continued"

# 7. An image with no revision label cannot be verified -- warn, do not refuse:
#    CI builds its own image with a plain `docker build --tag`, and a hard stop
#    there would break every e2e job.
reset_case
case_label=""
run_check
expect_status 0 "an unlabelled image warns instead of refusing"
expect_out "org.opencontainers.image.revision" "the warning names the missing label"
expect_out "task -d e2e server:build" "the warning names the remedy"

# 8. An unlabelled *default* image adds the release-snapshot fact: :latest is
#    the last release, not dev.
reset_case
case_image="$default_image"
case_label=""
run_check
expect_status 0 "an unlabelled default image warns"
expect_out ":latest is a release snapshot, not dev" "the warning explains what :latest is"

# 9. Not yet pulled: the pre-start call says so and lets compose pull; the
#    post-start call is the one that can verify.
reset_case
case_present=0
run_check
expect_status 0 "an image absent before start is not a failure"
expect_out "not present locally yet" "the pre-start note says the pull is pending"

# 10. Still absent after the stack started should not happen; say so loudly
#     rather than passing silently.
reset_case
case_present=0
run_check --after-start
expect_status 0 "an image absent after start is a warning, not a refusal"
expect_out "still not present locally" "the post-start warning says it is unverified"

# 11. No docker at all: warn and continue, because the check cannot exist.
#     PATH is stripped to an empty directory on purpose. This is the docker-less
#     host shape (a laptop, a docs runner) and it must not require coreutils:
#     the guard reaches its `docker not found` warning before it resolves any
#     path, or a runner whose bash rejects `cd ""` crashes here instead of
#     warning (the preflight failure this case first shipped with).
reset_case
status=0
out=$(PATH="$tmp/empty" \
  MEMORY_E2E_REPO_ROOT="$repo" \
  MEMORY_SERVER_IMAGE="$default_image" \
  "$bash_bin" "$script" 2>&1) || status=$?
expect_status 0 "a host without docker is not failed"
expect_out "docker not found" "the host without docker is warned"
expect_no_out "command not found" "the docker-less path needs no external command"

# 11b. Usage still prints when PATH has no coreutils: argument handling is part
#      of the same builtins-only prefix, so a bad flag must not crash either.
status=0
out=$(PATH="$tmp/empty" \
  MEMORY_E2E_REPO_ROOT="$repo" \
  MEMORY_SERVER_IMAGE="$default_image" \
  "$bash_bin" "$script" --not-a-flag 2>&1) || status=$?
expect_status 2 "an unknown argument is a usage error without coreutils"
expect_out "usage: check-server-image.sh" "the usage line needs no external command"

# 12. No git checkout: warn and continue (a tarball export has no revision to
#     compare against).
reset_case
mkdir -p "$tmp/not-a-repo"
case_repo="$tmp/not-a-repo"
run_check
expect_status 0 "a non-git tree is not failed"
expect_out "is not a git checkout" "the non-git tree is warned"

# 13. HEAD matches but the tree carries uncommitted server changes the image
#     cannot contain: the same trap, warned while the image still runs.
reset_case
case_label="$head_rev"
echo two >> "$repo/apps/server/main.go"
run_check
expect_status 0 "a dirty image input tree still passes"
expect_out "uncommitted changes" "the dirty input tree is warned"

# 14. HEAD matching with a clean tree is silent about dirt.
reset_case
case_label="$head_rev"
run_check
if printf '%s\n' "$out" | grep -Fq "uncommitted changes"; then
  no "a clean tree is not warned about uncommitted changes"
else
  ok "a clean tree is not warned about uncommitted changes"
fi

# 15. Wiring: `server:start` must call the guard (twice: before the start and
#     after the pull), or the script is dead code.
taskfile="$e2e_dir/Taskfile.yml"
if grep -Fq "scripts/check-server-image.sh" "$taskfile"; then
  ok "the e2e Taskfile calls check-server-image.sh"
else
  no "the e2e Taskfile calls check-server-image.sh"
fi
if [ "$(grep -Fc "check-server-image.sh" "$taskfile")" -ge 2 ] \
   && grep -Fq -- "--after-start" "$taskfile"; then
  ok "server:start checks before the start and again after the pull"
else
  no "server:start checks before the start and again after the pull"
fi
if grep -Fq "server:build:" "$taskfile"; then
  ok "the remedy task server:build exists"
else
  no "the remedy task server:build exists"
fi

# 16. Wiring: the required `ci` job runs scripts/preflight/all.sh, and this
#     suite has to be in it or the guard's judgements are never exercised.
if grep -Fq "check-server-image.test.sh" "$all_sh"; then
  ok "preflight/all.sh runs this suite"
else
  no "preflight/all.sh runs this suite"
fi

if [ "$failures" -ne 0 ]; then
  printf 'FAIL [server-image]: %d of %d checks failed\n' "$failures" "$checks" >&2
  exit 1
fi
printf 'PASS [server-image]: %s checks\n' "$checks"

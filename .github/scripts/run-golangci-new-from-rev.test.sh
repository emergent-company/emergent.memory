#!/usr/bin/env bash
# Hermetic test for run-golangci-new-from-rev.sh.
#
# The shared helper decides whether a Go lint gate runs at all, and its
# fail-closed rules are the reason it was extracted (#1859): if an unfetchable
# or non-resolving base is ever treated as "nothing to check", a finding merges
# as baseline debt and the promotion discovers it. The three copies this
# replaced were each only exercised by a full workflow run, so a reworded `case`
# or a dropped `git rev-parse` was invisible until a lint job disagreed with a
# reviewer.
#
# This drives the helper against a scratch git repository with a stub
# `golangci-lint` on PATH: no network, no Go toolchain, no module to lint. It
# pins:
#   * PR mode fetches/uses `origin/<base>` and runs in the module directory,
#   * push mode uses `before`, including the null-SHA skip,
#   * an unresolvable base exits 1 without invoking the linter,
#   * a missing/absent argument and an empty PR base exit non-zero,
#   * the caller's BASE_REF/BEFORE overrides and the GitHub env fallbacks.
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/run-golangci-new-from-rev.sh
[ -x "$script" ] || {
  echo "FAIL: $script is not executable" >&2
  exit 1
}

scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# ── scratch repository ───────────────────────────────────────────────────────
# One commit on `main`, recorded as refs/remotes/origin/dev so PR mode has a
# base to resolve; a second commit is HEAD, the change under test.
repo=$scratch/repo
mkdir -p "$repo/apps/server" "$repo/apps/cli" "$scratch/bin"
git -C "$repo" init -q
git -C "$repo" config user.email test@example.com
git -C "$repo" config user.name test
printf 'package server\n' >"$repo/apps/server/main.go"
printf 'package cli\n' >"$repo/apps/cli/main.go"
git -C "$repo" add -A
git -C "$repo" commit -qm base
base_sha=$(git -C "$repo" rev-parse HEAD)
git -C "$repo" update-ref refs/remotes/origin/dev "$base_sha"
printf 'package server\n\nvar x = 1\n' >"$repo/apps/server/main.go"
git -C "$repo" commit -qam head

# Stub linter: records the working directory and arguments, exits 0.
stub_log=$scratch/stub.log
: >"$stub_log"
cat >"$scratch/bin/golangci-lint" <<'EOF'
#!/usr/bin/env bash
printf '%s|%s\n' "$PWD" "$*" >>"$STUB_LOG"
exit 0
EOF
chmod +x "$scratch/bin/golangci-lint"
export STUB_LOG=$stub_log
export PATH="$scratch/bin:$PATH"

# run <expected status> <stdout/stderr file> -- <env assignments...>
# Runs the helper from the scratch repo root with only the named environment.
run() {
  local want=$1 out=$2
  shift 3
  local status=0
  ( cd "$repo" && env -u GITHUB_EVENT_NAME -u GITHUB_BASE_REF -u EVENT_NAME \
      -u BASE_REF -u BEFORE "$@" "$script" "${MODULE_DIR:-apps/server}" ) \
    >"$out" 2>&1 || status=$?
  [ "$status" = "$want" ] || {
    echo "---- output ($out) ----" >&2
    cat "$out" >&2
    fail "expected exit $want, got $status"
  }
}

# ── PR mode: base from the GitHub env the workflows provide ──────────────────
run 0 "$scratch/pr.out" -- GITHUB_EVENT_NAME=pull_request GITHUB_BASE_REF=dev
wc -l <"$stub_log" | grep -qx 1 || fail "PR mode should invoke the linter once"
pwd_seen=$(cut -d'|' -f1 "$stub_log")
args_seen=$(cut -d'|' -f2- "$stub_log")
[ "$pwd_seen" = "$repo/apps/server" ] || fail "linter ran in '$pwd_seen', not the module dir"
case "$args_seen" in
  *"--new-from-rev=origin/dev"*) ;;
  *) fail "PR mode passed '$args_seen', expected --new-from-rev=origin/dev" ;;
esac
case "$args_seen" in
  *"--allow-parallel-runners"*) ;;
  *) fail "PR mode dropped --allow-parallel-runners: '$args_seen'" ;;
esac

# ── PR mode: explicit BASE_REF beats GITHUB_BASE_REF ─────────────────────────
: >"$stub_log"
run 0 "$scratch/pr-override.out" -- \
  GITHUB_EVENT_NAME=pull_request GITHUB_BASE_REF=nonsense BASE_REF=dev
case "$(cut -d'|' -f2- "$stub_log")" in
  *"--new-from-rev=origin/dev"*) ;;
  *) fail "BASE_REF override was ignored" ;;
esac

# ── push mode: `before` is the base ──────────────────────────────────────────
: >"$stub_log"
run 0 "$scratch/push.out" -- GITHUB_EVENT_NAME=push BEFORE="$base_sha"
case "$(cut -d'|' -f2- "$stub_log")" in
  *"--new-from-rev=$base_sha"*) ;;
  *) fail "push mode did not use BEFORE as --new-from-rev" ;;
esac

# ── push mode: null `before` skips without invoking the linter ───────────────
: >"$stub_log"
run 0 "$scratch/null.out" -- GITHUB_EVENT_NAME=push \
  BEFORE=0000000000000000000000000000000000000000
[ ! -s "$stub_log" ] || fail "null before must not invoke the linter"
grep -q "skipping the new-issues ratchet" "$scratch/null.out" \
  || fail "null before should warn that the ratchet was skipped"

# ── no base at all (workflow_dispatch/call) skips like null before ───────────
: >"$stub_log"
run 0 "$scratch/none.out" -- GITHUB_EVENT_NAME=workflow_dispatch
[ ! -s "$stub_log" ] || fail "an absent base must not invoke the linter"

# ── a base that does not resolve is fatal, not a skip ────────────────────────
: >"$stub_log"
run 1 "$scratch/unresolved.out" -- \
  GITHUB_EVENT_NAME=pull_request GITHUB_BASE_REF=does-not-exist
[ ! -s "$stub_log" ] || fail "an unresolvable base must not invoke the linter"
grep -q "does not resolve" "$scratch/unresolved.out" \
  || fail "an unresolvable base should name the failure"

# ── a PR with an empty base ref is a caller bug, not a skip ──────────────────
: >"$stub_log"
run 1 "$scratch/empty-base.out" -- GITHUB_EVENT_NAME=pull_request
[ ! -s "$stub_log" ] || fail "an empty PR base must not invoke the linter"

# ── argument validation ──────────────────────────────────────────────────────
status=0
( cd "$repo" && "$script" ) >"$scratch/no-arg.out" 2>&1 || status=$?
[ "$status" = 2 ] || fail "no module argument should exit 2, got $status"
status=0
MODULE_DIR=apps/does-not-exist run 2 "$scratch/no-dir.out" -- EVENT_NAME=push
grep -q "does not exist" "$scratch/no-dir.out" || fail "missing module dir should be named"

# ── the real workflow invocation shape (ci.yml) ──────────────────────────────
# Running from the repo root with the repo-relative module is how all three
# workflows call it; it must run the linter in the module directory.
: >"$stub_log"
MODULE_DIR=apps/cli run 0 "$scratch/cli.out" -- GITHUB_EVENT_NAME=pull_request GITHUB_BASE_REF=dev
[ "$(cut -d'|' -f1 "$stub_log")" = "$repo/apps/cli" ] \
  || fail "module-dir argument was not honoured for apps/cli"

echo "run-golangci-new-from-rev self-test ok"

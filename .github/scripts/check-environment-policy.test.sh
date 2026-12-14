#!/usr/bin/env bash
# Hermetic regression suite for check-environment-policy.py (#2062).
#
# WHY. The guard exists to catch the one platform setting a repository file
# cannot carry: the deployment branch policy of the `signing` / `dev-dispatch`
# environments. If the policy is unset, every branch whose workflow declares the
# environment can read its secrets and the `environment:` line in the workflow
# buys nothing. Get the judgement permissive and an unset policy passes silently;
# get it strict and a correct environment is reported, so maintainers stop
# running it.
#
# No network and no credentials: a fake `gh` on PATH answers the API endpoints
# from fixture files. The last cases keep the guard wired into
# scripts/preflight/all.sh (a guard nobody wires is a guard nobody runs) and
# apply the *shipped* comment patch to the real workflows, so a patch that does
# not satisfy `--tree` cannot slip through.
#
# Usage:
#   .github/scripts/check-environment-policy.test.sh
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
guard="$here/check-environment-policy.py"
real_root=$(cd "$here/../.." && pwd)
all_sh="$real_root/scripts/preflight/all.sh"

command -v python3 >/dev/null 2>&1 || {
  printf 'FAIL [environment-policy]: python3 is required\n' >&2
  exit 2
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
out=""
status=0
failures=0
checks=0

ok() {
  checks=$((checks + 1))
  printf 'ok   [environment-policy]: %s\n' "$1"
}
no() {
  checks=$((checks + 1))
  failures=$((failures + 1))
  printf 'FAIL [environment-policy]: %s\n' "$1" >&2
  printf '%s\n' "$out" | sed 's/^/    /' >&2
}
expect_status() { # expect_status <want> <label>
  if [[ "$status" == "$1" ]]; then ok "$2"; else no "$2: exit $status, want $1"; fi
}
expect_out() { # expect_out <literal> <label>
  if printf '%s' "$out" | grep -Fq -- "$1"; then ok "$2"; else no "$2: output lacks '$1'"; fi
}

# ---------------------------------------------------------------------------
# Fake `gh`: serve fixtures for owner/repo "o/r", or fail with 403 when
# FAKE_GH_403 is set (the GITHUB_TOKEN case the runbook warns about). The
# deployment-branch-policies call uses `gh api --paginate --slurp`, so accept
# those flags and wrap the served page in a one-element array.
# ---------------------------------------------------------------------------
mkdir -p "$tmp/bin" "$tmp/fixtures"
cat > "$tmp/bin/gh" <<'FAKE'
#!/usr/bin/env bash
set -u
if [[ "${FAKE_GH_403:-0}" == "1" ]]; then
  echo "gh: Resource not accessible by integration (HTTP 403)" >&2
  exit 1
fi
if [[ "${1:-}" != "api" ]]; then
  echo "fake gh: unsupported arguments: $*" >&2
  exit 1
fi
shift
slurp=0
path=""
for arg in "$@"; do
  case "$arg" in
    --slurp) slurp=1 ;;
    --paginate) ;;
    -*) ;;
    *) [[ -z "$path" ]] && path="$arg" ;;
  esac
done
if [[ -z "$path" ]]; then
  echo "fake gh: no API path in: $*" >&2
  exit 1
fi
path=${path#/}
emit() {
  if [[ "$slurp" == "1" ]]; then
    printf '[%s]\n' "$1"
  else
    printf '%s\n' "$1"
  fi
}
case "$path" in
  repos/o/r/environments/signing) emit "$(cat "$FAKE_FIXTURES/signing.json")" ;;
  repos/o/r/environments/signing/deployment-branch-policies) emit "$(cat "$FAKE_FIXTURES/signing-policies.json")" ;;
  repos/o/r/environments/dev-dispatch) emit "$(cat "$FAKE_FIXTURES/dev-dispatch.json")" ;;
  repos/o/r/environments/dev-dispatch/deployment-branch-policies) emit "$(cat "$FAKE_FIXTURES/dev-dispatch-policies.json")" ;;
  repos/o/r/branches/dev/protection)
    if [[ -f "$FAKE_FIXTURES/dev-protection.json" ]]; then
      emit "$(cat "$FAKE_FIXTURES/dev-protection.json")"
    else
      echo "gh: Not Found (HTTP 404)" >&2
      exit 1
    fi
    ;;
  *) echo "gh: Not Found (HTTP 404)" >&2; exit 1 ;;
esac
FAKE
chmod +x "$tmp/bin/gh"

export PATH="$tmp/bin:$PATH"
export FAKE_FIXTURES="$tmp/fixtures"

custom_env='{"name":"signing","deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":true}}'
dev_env='{"name":"dev-dispatch","deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":true}}'
good_signing='{"total_count":3,"branch_policies":[{"name":"main","type":"branch"},{"name":"dev","type":"branch"},{"name":"v*","type":"tag"}]}'
good_dev='{"total_count":1,"branch_policies":[{"name":"dev","type":"branch"}]}'
good_protection='{"required_pull_request_reviews":{"required_approving_review_count":1},"enforce_admins":{"enabled":true},"restrictions":null}'

write_fixtures() { # write_fixtures <signing env> <signing policies> <dev env> <dev policies>
  printf '%s\n' "$1" > "$tmp/fixtures/signing.json"
  printf '%s\n' "$2" > "$tmp/fixtures/signing-policies.json"
  printf '%s\n' "$3" > "$tmp/fixtures/dev-dispatch.json"
  printf '%s\n' "$4" > "$tmp/fixtures/dev-dispatch-policies.json"
  printf '%s\n' "$good_protection" > "$tmp/fixtures/dev-protection.json"
}

run_guard() {
  out=$(python3 "$guard" "$@" 2>&1)
  status=$?
}

# ---------------------------------------------------------------------------
# The guard's own fixture table.
# ---------------------------------------------------------------------------
run_guard --self-test
expect_status 0 "the self-test passes"
expect_out "self-test OK" "the self-test reports success"

# ---------------------------------------------------------------------------
# A matching policy passes.
# ---------------------------------------------------------------------------
write_fixtures "$custom_env" "$good_signing" "$dev_env" "$good_dev"
run_guard --live --repo o/r
expect_status 0 "an environment set that names exactly the deploying refs passes"
expect_out "check-environment-policy: OK" "the pass line says OK"

# ---------------------------------------------------------------------------
# The #2062 failure: deployment_branch_policy is null.
# ---------------------------------------------------------------------------
unset_env='{"name":"signing","deployment_branch_policy":null}'
write_fixtures "$unset_env" '{"total_count":0,"branch_policies":[]}' "$dev_env" "$good_dev"
run_guard --live --repo o/r
expect_status 1 "an unset signing policy fails"
expect_out "deployment_branch_policy is unset" "the finding names the unset policy"
expect_out "ANY branch" "the finding says any branch can read the secrets"
expect_out "repos/o/r/environments/signing" "the remedy names the exact API path"

# ---------------------------------------------------------------------------
# A policy that is set but admits a feature branch, or misses dev / v*.
# ---------------------------------------------------------------------------
write_fixtures "$custom_env" \
  '{"total_count":3,"branch_policies":[{"name":"main","type":"branch"},{"name":"dev","type":"branch"},{"name":"feature/x","type":"branch"}]}' \
  "$dev_env" "$good_dev"
run_guard --live --repo o/r
expect_status 1 "a policy that admits a feature branch fails"
expect_out 'admits branch `feature/x`' "the finding names the over-admitted branch"
expect_out 'does not admit tag `v*`' "the finding names the missing tag"

write_fixtures "$custom_env" \
  '{"total_count":2,"branch_policies":[{"name":"main","type":"branch"},{"name":"v*","type":"tag"}]}' \
  "$dev_env" "$good_dev"
run_guard --live --repo o/r
expect_status 1 "a policy that omits dev fails"
expect_out 'does not admit branch `dev`' "the finding names the missing integration branch"

# ---------------------------------------------------------------------------
# protected_branches alone is not the intended policy: it never covers a tag.
# ---------------------------------------------------------------------------
write_fixtures \
  '{"name":"signing","deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":false}}' \
  '{"total_count":0,"branch_policies":[]}' "$dev_env" "$good_dev"
run_guard --live --repo o/r
expect_status 1 "protected_branches: true alone fails"
expect_out "protected branches" "the finding explains the protected-only limitation"

# ---------------------------------------------------------------------------
# protected_branches: true ORs in every protected branch even when the custom
# list is exact, so the custom list matching is not sufficient: a protected
# release/* branch would read the signing material.
# ---------------------------------------------------------------------------
write_fixtures \
  '{"name":"signing","deployment_branch_policy":{"protected_branches":true,"custom_branch_policies":true}}' \
  "$good_signing" "$dev_env" "$good_dev"
run_guard --live --repo o/r
expect_status 1 "protected_branches: true with an exact custom list fails"
expect_out "protected_branches: true" "the finding names the over-admitting setting"
expect_out "every protected branch" "the finding explains the protected-branch OR"

# ---------------------------------------------------------------------------
# `signing` admits branch `dev` (#2065), so `dev` must itself be protected from
# direct pushes or an agent that can write it can read the signing material.
# ---------------------------------------------------------------------------
write_fixtures "$custom_env" "$good_signing" "$dev_env" "$good_dev"
rm -f "$tmp/fixtures/dev-protection.json"
run_guard --live --repo o/r
expect_status 1 "an unprotected dev branch fails"
expect_out 'branch `dev` is not protected' "the finding names the unprotected branch"
expect_out "no direct pushes" "the finding states the intended protection"

write_fixtures "$custom_env" "$good_signing" "$dev_env" "$good_dev"
printf '%s\n' '{"required_pull_request_reviews":null,"restrictions":null}' \
  > "$tmp/fixtures/dev-protection.json"
run_guard --live --repo o/r
expect_status 1 "dev protection that still allows direct pushes fails"
expect_out "neither requires a pull request" "the finding explains the direct-push hole"
expect_out 'push `dev` directly' "the finding names the branch an agent could push"

write_fixtures "$custom_env" "$good_signing" "$dev_env" "$good_dev"
printf '%s\n' '{"required_pull_request_reviews":null,"restrictions":{"users":[],"teams":[],"apps":[]}}' \
  > "$tmp/fixtures/dev-protection.json"
run_guard --live --repo o/r
expect_status 0 "push restrictions alone are enough to protect dev"

# ---------------------------------------------------------------------------
# A credential that cannot read environments is NOT a pass.
# ---------------------------------------------------------------------------
write_fixtures "$custom_env" "$good_signing" "$dev_env" "$good_dev"
export FAKE_GH_403=1
run_guard --live --repo o/r
unset FAKE_GH_403
expect_status 2 "a 403 is reported as cannot-verify, not a pass"
expect_out "CANNOT VERIFY" "the cannot-verify line is explicit"
expect_out "Environments permission" "the message names the missing permission"

# ---------------------------------------------------------------------------
# An absent environment is a finding (exit 1), not a credential problem: the
# environment has no policy at all. The fake gh 404s anything outside o/r.
# ---------------------------------------------------------------------------
run_guard --live --repo o/missing
expect_status 1 "an absent environment is a failure, not cannot-verify"
expect_out "environment does not exist" "the finding says the environment is absent"

# ---------------------------------------------------------------------------
# Malformed API output and argument errors fail closed.
# ---------------------------------------------------------------------------
write_fixtures 'not json' '{"total_count":0,"branch_policies":[]}' "$dev_env" "$good_dev"
run_guard --live --repo o/r
expect_status 2 "invalid JSON is cannot-verify"

run_guard --nonsense
expect_status 2 "an unknown argument is a usage error"

# ---------------------------------------------------------------------------
# --tree keeps the workflow comments honest while the hunk waits for a
# credential with `workflows` permission.
# ---------------------------------------------------------------------------
mkdir -p "$tmp/tree-root/.github/workflows"
for name in ios-release.yml mac-release.yml mac-dev.yml; do
  printf '# %s\n' 'must admit exactly branch `main`, branch `dev` and tag `v*`' \
    > "$tmp/tree-root/.github/workflows/$name"
done
out=$(python3 "$guard" --tree --root "$tmp/tree-root" --patch "$tmp/no.patch" 2>&1)
status=$?
expect_status 0 "a tree whose comments carry the policy note passes"

for name in ios-release.yml mac-release.yml mac-dev.yml; do
  printf '# branch policy admits only `main` and `v*` tags (#1232)\n' \
    > "$tmp/tree-root/.github/workflows/$name"
done
out=$(python3 "$guard" --tree --root "$tmp/tree-root" --patch "$tmp/no.patch" 2>&1)
status=$?
expect_status 1 "stale comments with no pending patch fail"

# A file that carries both the policy note and the stale claim is still wrong:
# the old sentence is what readers believe, and the hand-off is what removes it.
for name in ios-release.yml mac-release.yml mac-dev.yml; do
  printf '# %s\n# branch policy admits only `main` and `v*` tags (#1232)\n' \
    'must admit exactly branch `main`, branch `dev` and tag `v*`' \
    > "$tmp/tree-root/.github/workflows/$name"
done
out=$(python3 "$guard" --tree --root "$tmp/tree-root" --patch "$tmp/no.patch" 2>&1)
status=$?
expect_status 1 "the policy note beside the stale claim fails"

# The repository's own state is whatever the hand-off left behind: PENDING (3)
# before a credential with `workflows: write` applies the patch, and OK (0) once
# it has applied the patch and deleted it. Asserting only 3 would fail the
# required job exactly when the documented remediation is completed.
out=$(cd "$real_root" && python3 "$guard" --tree 2>&1)
status=$?
case "$status" in
  3)
    ok "the real tree reports the workflow-comment hand-off as PENDING"
    expect_out "PENDING" "the tree report says PENDING, not PASSED"
    expect_out "signing-environment-policy.patch" "the PENDING report names the patch"
    ;;
  0)
    ok "the real tree already carries the policy note (hand-off applied)"
    expect_out "no patch pending" "the tree report confirms no patch is pending"
    ;;
  *)
    no "the real tree --tree exited $status, want 0 (applied) or 3 (pending)"
    ;;
esac

# ---------------------------------------------------------------------------
# The shipped hand-off must itself satisfy --tree. Build a tree from the real
# workflows, check the patch applies (3), apply it, delete it, and require 0.
# This is the self-test that a comment wrapping POLICY_NOTE across lines fails:
# a patch that applies but never installs the literal note would break the
# required job exactly when a maintainer completed the documented remediation.
# ---------------------------------------------------------------------------
patch_file="$real_root/.github/scripts/signing-environment-policy.patch"
if [[ -f "$patch_file" ]]; then
  mkdir -p "$tmp/patch-tree"
  cp -R "$real_root/.github" "$tmp/patch-tree/.github"
  out=$(python3 "$guard" --tree --root "$tmp/patch-tree" 2>&1)
  status=$?
  expect_status 3 "the shipped patch applies to the real workflows (PENDING)"

  out=$(python3 "$guard" --apply --root "$tmp/patch-tree" 2>&1)
  status=$?
  expect_status 0 "the shipped patch passes --apply validation and applies cleanly to the real workflows"
  if [[ ! -e "$tmp/patch-tree/.github/scripts/signing-environment-policy.patch" ]]; then
    ok "--apply removes the applied patch"
  else
    out=""
    no "--apply leaves the applied patch behind"
  fi
  out=$(python3 "$guard" --tree --root "$tmp/patch-tree" 2>&1)
  status=$?
  expect_status 0 "applying the shipped patch satisfies --tree (hand-off completes CI)"
  for name in ios-release.yml mac-release.yml mac-dev.yml; do
    if grep -Fq 'must admit exactly branch `main`, branch `dev` and tag `v*`' \
      "$tmp/patch-tree/.github/workflows/$name"; then
      ok "$name carries the policy note literally after the shipped patch"
    else
      out=""
      no "$name does not carry the policy note literally after the shipped patch"
    fi
  done
else
  out=$(cd "$real_root" && python3 "$guard" --tree 2>&1)
  status=$?
  expect_status 0 "the shipped patch is gone and the real workflows pass"
fi

# ---------------------------------------------------------------------------
# Untrusted hand-off patches: `.github/scripts/**` is pushable without
# `workflows: write`, so a patch that carries a non-comment hunk (a permission,
# trigger or secret-printing step) or touches another file must be refused,
# never reported as PENDING, and --apply must leave the tree untouched.
# ---------------------------------------------------------------------------
mkdir -p "$tmp/bad-root/.github/workflows" "$tmp/bad-root/.github/scripts"
for name in ios-release.yml mac-release.yml mac-dev.yml; do
  printf '# branch policy admits only `main` and `v*` tags (#1232)\n' \
    > "$tmp/bad-root/.github/workflows/$name"
done
cat > "$tmp/bad-root/.github/scripts/signing-environment-policy.patch" <<'PATCH'
--- a/.github/workflows/ios-release.yml
+++ b/.github/workflows/ios-release.yml
@@ -1 +1,3 @@
 # branch policy admits only `main` and `v*` tags (#1232)
+# must admit exactly branch `main`, branch `dev` and tag `v*`
+permissions: write-all
PATCH
out=$(python3 "$guard" --tree --root "$tmp/bad-root" 2>&1)
status=$?
expect_status 1 "--tree refuses a patch with a non-comment workflow hunk"
expect_out "non-comment line" "the refusal names the non-comment line"
if printf '%s' "$out" | grep -Fq "PENDING"; then
  no "--tree reports a malicious patch as PENDING"
else
  ok "--tree never reports a malicious patch as PENDING"
fi
before=$(cat "$tmp/bad-root/.github/workflows/ios-release.yml")
out=$(python3 "$guard" --apply --root "$tmp/bad-root" 2>&1)
status=$?
expect_status 1 "--apply refuses a patch with a non-comment workflow hunk"
if [[ -f "$tmp/bad-root/.github/scripts/signing-environment-policy.patch" ]] &&
  [[ "$(cat "$tmp/bad-root/.github/workflows/ios-release.yml")" == "$before" ]]; then
  ok "--apply leaves the workflow and patch untouched on refusal"
else
  out=""
  no "--apply mutated the tree or removed the patch while refusing it"
fi

for name in ios-release.yml mac-release.yml mac-dev.yml; do
  printf '# branch policy admits only `main` and `v*` tags (#1232)\n' \
    > "$tmp/bad-root/.github/workflows/$name"
done
cat > "$tmp/bad-root/.github/scripts/signing-environment-policy.patch" <<'PATCH'
--- a/.github/workflows/other.yml
+++ b/.github/workflows/other.yml
@@ -1 +1 @@
-# old
+# new
PATCH
out=$(python3 "$guard" --tree --root "$tmp/bad-root" 2>&1)
status=$?
expect_status 1 "--tree refuses a patch that touches a file outside the signing workflows"
expect_out "other than the signing workflows" "the refusal names the out-of-scope target"

# A deletion patch is refused cleanly (no traceback), never PENDING, and leaves
# the tree and patch untouched.
for name in ios-release.yml mac-release.yml mac-dev.yml; do
  printf '# branch policy admits only `main` and `v*` tags (#1232)\n' \
    > "$tmp/bad-root/.github/workflows/$name"
done
cat > "$tmp/bad-root/.github/scripts/signing-environment-policy.patch" <<'PATCH'
diff --git a/.github/workflows/ios-release.yml b/.github/workflows/ios-release.yml
deleted file mode 100644
--- a/.github/workflows/ios-release.yml
+++ /dev/null
@@ -1 +0,0 @@
-# branch policy admits only `main` and `v*` tags (#1232)
PATCH
out=$(python3 "$guard" --tree --root "$tmp/bad-root" 2>&1)
status=$?
expect_status 1 "--tree refuses a deletion patch"
if printf '%s' "$out" | grep -Fq "Traceback"; then
  no "--tree crashed on a deletion patch"
else
  ok "--tree refuses a deletion patch without a traceback"
fi
out=$(python3 "$guard" --apply --root "$tmp/bad-root" 2>&1)
status=$?
expect_status 1 "--apply refuses a deletion patch"
if [[ -f "$tmp/bad-root/.github/scripts/signing-environment-policy.patch" ]] &&
  [[ -f "$tmp/bad-root/.github/workflows/ios-release.yml" ]]; then
  ok "refused deletion patch leaves the workflow and patch in place"
else
  out=""
  no "refused deletion patch removed the workflow or the patch"
fi

# ---------------------------------------------------------------------------
# Relative --root and --patch resolve against the tree, not the process cwd:
# validation, apply and patch removal must all address the same file. Only
# meaningful while the shipped patch is still pending (the hand-off deletes it).
# ---------------------------------------------------------------------------
if [[ -f "$patch_file" ]]; then
  mkdir -p "$tmp/rel-parent/rel-tree" "$tmp/rel-parent/.github/scripts"
  cp -R "$real_root/.github" "$tmp/rel-parent/rel-tree/.github"
  printf 'decoy\n' > "$tmp/rel-parent/.github/scripts/signing-environment-policy.patch"
  out=$(cd "$tmp/rel-parent" && python3 "$guard" --tree --root rel-tree 2>&1)
  status=$?
  expect_status 3 "a relative --root resolves the default patch against that root"
  out=$(cd "$tmp/rel-parent" && python3 "$guard" --tree --root rel-tree --patch .github/scripts/signing-environment-policy.patch 2>&1)
  status=$?
  expect_status 3 "a relative --patch resolves against --root, not cwd"
  out=$(cd "$tmp/rel-parent" && python3 "$guard" --apply --root rel-tree --patch .github/scripts/signing-environment-policy.patch 2>&1)
  status=$?
  expect_status 0 "relative --root/--patch applies the patch inside that root"
  if [[ ! -e "$tmp/rel-parent/rel-tree/.github/scripts/signing-environment-policy.patch" ]] &&
    [[ -f "$tmp/rel-parent/.github/scripts/signing-environment-policy.patch" ]]; then
    ok "relative --apply removes the patch in --root, not a cwd-relative one"
  else
    out=""
    no "relative --apply removed the wrong patch file"
  fi
fi

# ---------------------------------------------------------------------------
# Wiring: a guard nobody runs is a guard nobody wires.
# ---------------------------------------------------------------------------
if grep -Fq "check-environment-policy.py" "$all_sh" && \
  grep -Fq "origin/main:.github/scripts/check-environment-policy.py" "$all_sh" &&
  grep -Fq "/tmp/check-environment-policy.py --apply --root ." "$all_sh"; then
  ok "the guard is wired into scripts/preflight/all.sh and its remediation names the trusted-copy --apply"
else
  out=""
  no "the guard wiring or trusted-copy --apply remediation is missing from scripts/preflight/all.sh"
fi
if grep -Fq "origin/main:.github/scripts/check-environment-policy.py" "$real_root/SECURITY.md" &&
  grep -Fq "/tmp/check-environment-policy.py --apply --root ." "$real_root/SECURITY.md"; then
  ok "SECURITY.md names the trusted-copy --apply command"
else
  out=""
  no "SECURITY.md does not name the trusted-copy --apply command"
fi
if grep -Fq "trusted copy of this guard" "$guard" &&
  grep -Fq "origin/main:.github/scripts/check-environment-policy.py" "$guard"; then
  ok "the emitted PENDING message names the trusted-copy command"
else
  out=""
  no "the emitted PENDING message does not name the trusted-copy command"
fi

if (( failures > 0 )); then
  printf 'check-environment-policy.test: %d/%d checks failed\n' "$failures" "$checks" >&2
  exit 1
fi
printf 'check-environment-policy.test: passed (%d checks)\n' "$checks"

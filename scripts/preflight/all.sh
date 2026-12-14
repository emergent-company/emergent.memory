#!/usr/bin/env bash
# Run every preflight check; exit non-zero if any fails.
set -euo pipefail

dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(git rev-parse --show-toplevel)"
cd "$root"

status=0
# base-check.test.sh is the guard's own regression test (#956): a tag named
# like the branch makes a bare-name `git fetch origin <branch>` resolve the tag
# and exit 0, so base-check used to report a stale base as fresh. It is hermetic
# (a temporary bare origin, no network) and runs here so the required `ci` job
# exercises it without a workflow-file change.
# version-drift.test.sh covers version-drift.sh's release-attribution rule
# (#1026): the rule only runs in CI, so without this suite a subject the guard
# rejects -- what `task release` used to emit -- is discovered after the push.
# It also pins the release task's subject to one the guard accepts.
# design-system.test.sh covers design-system.sh (#1071): its fail-closed
# branch (tokens present, generator missing -- the state the brand.sh ->
# design-system.sh rename produced during #1069), its "nothing to check" pass,
# genuine drift, the clearSpace rule the token file publishes, and a page that
# points at an asset which moved. It needs no Go toolchain: every case exits
# before the wrapper's `go vet`.
# fetch-hygiene.sh is the static half of #1158 (follow-up to #956): it rejects
# `git fetch <remote> <bare-ref>`, where git resolves the name against
# refs/tags/<name> before refs/heads/<name> and this repo publishes
# refs/tags/dev, so the fetch reads the tag and leaves origin/dev stale. Its
# baseline lists the four workflow sites of #1158 that still need
# `workflows: write` to change; when one is fixed the gate fails and names the
# stale entry, so the list can only shrink. It lands here, and not in a
# workflow step, because the required `ci` job runs this file -- the same reason
# base-check.test.sh and the release-tag suites below do.
# release-tag.sh is the observer for #1047: a release PR merged by
# `app/github-actions` raises its push from GITHUB_TOKEN, GitHub starts no
# workflow runs for it, and auto-tag's push trigger never fires -- so the tag,
# and the whole release fan-out, never happen (v0.104.0 had to be tagged by
# hand). It reads VERSION from the release branch and fails when the matching
# tag is absent, which turns that silent miss into a red required check on the
# next PR. It needs no workflow file; release-tag.test.sh is its hermetic suite
# (a temporary bare origin, no network).
# fx-graph.sh is #1315: the required `ci` job never compiled or constructed
# apps/server, so #1287's fx dependency cycle merged green and `dev`'s server
# crash-looped for ~1h. The only check that catches a cycle is constructing the
# graph (fx.ValidateApp in cmd/server's TestFxGraphValidates); it used to run
# only in the `dev -> main` promotion suite, after dev was already down. It runs
# here so the required `ci` job enforces it on the PR that breaks it.
# fx-graph.test.sh is its hermetic suite (stub `go`, throwaway repo), so the
# guard cannot silently stop asserting -- `go test -run` matching nothing exits
# 0.
# registry-read-predicate.sh is #1348: task 2.11's source-scanning lint
# (TestDomainRegistryReadsCarryTheSupersededPredicate -- every domain read of
# kb.project_object_schema_registry carries the liveness predicate) needs no
# database, but it lived where only the `dev -> main` promotion ran it, so a
# feature PR could add an unfiltered read and merge green -- the #1257 class of
# read, a retired row offered as a live type. It runs here so the required `ci`
# job enforces it on the PR that breaks it, and it needs no workflow-file
# change. registry-read-predicate.test.sh is its hermetic suite (stub `go`,
# throwaway repo), so the guard cannot silently stop asserting either.
# pr-go-test.sh is #1860: `server / Unit Tests` has no `pull_request` trigger,
# so a branch that broke a unit test merged green and the failure surfaced at
# the `dev -> main` cut (a real assertion failure in the window that motivated
# the issue). The full suite is ~16 minutes on the seven-slot pool and stays a
# promotion cost; the guard runs `go test -short` on the apps/server packages
# the PR touches (plus the pinned cross-cutting invariant packages, whose tests
# read source outside their own package), which is seconds on a warm cache. It
# scopes itself from `origin/$GITHUB_BASE_REF`, which GitHub exports to every
# step, so it needs no workflow-file change either. On a push there is no PR to
# scope to and it skips: a push to `dev` still gets no unit-test run.
# pr-go-test.test.sh pins the selector's fail-closed branches (an unresolvable
# base must fail, not skip) with a throwaway repo and a stub `go`.
# catalog-version.sh is #1419: the schemaorg pack version is the next unused
# number, not a property of a branch, so two lanes opening on the same day both
# picked 1.7.0 -- each green on its own tree, wrong only against the branch it
# landed on. The guard requires a catalogue change to carry a version strictly
# above the base branch's, so the collision fails the lane's own CI instead of a
# later rebase. catalog-version.test.sh is its hermetic suite (throwaway bare
# origin, no network). Its type-count sibling needed no guard: the count is now
# derived from the data files in catalog_test.go.
# swiftlint-timeout-self-test.sh is #1779: `ios-lint` exited 70 (EX_SOFTWARE)
# when a SwiftLint rule exceeded its internal time limit on a contended runner,
# failing the required `promotion` gate on the identical tree that a duplicate
# run of the same SHA passed. scripts/lib/swiftlint-lint.sh retries exit 70 only
# when the output says `rule timed out`; a real violation or a signature-less
# internal error still fails. ios.yml is path-filtered and has no
# `pull_request` trigger, so the retry contract is pinned here, where the
# required `ci` job runs it.
# go-decl-collision.test.sh is go-decl-collision.sh's hermetic suite (throwaway
# git repositories; no network, no toolchain beyond git and awk), and it was the
# one preflight suite this file did not run (#1466). The guard's judgements --
# a per-receiver method, a build-constrained file, `init`/`_`, and (since #1465)
# an identical blob double-landed on both sides are all legal, while the same
# path with differing bytes is a redeclaration -- are exactly the ones that
# invert silently, and nothing in CI noticed when #1465 changed two of them. A
# suite that pins those judgements has to run with the guard, or the next edit
# to the exemption merges green and the collision the guard exists for returns.
for script in catalog-version.sh catalog-version.test.sh base-check.sh base-check.test.sh fetch-hygiene.sh fetch-hygiene.test.sh version-drift.test.sh release-tag.sh release-tag.test.sh migration-number.sh go-decl-collision.sh go-decl-collision.test.sh gofmt-tracked.sh cli-skill-pin.sh skill-catalog-drift.sh docs-stale-paths.sh skip-census.sh mcp-authz.sh modelref-split.sh runrole-guard.sh schemadrift-guard.sh gitleaks-waivers.sh gitleaks-env-files.sh connector-lint-self-test.sh swiftlint-timeout-self-test.sh ui-guard.sh design-system.test.sh design-system.sh gh-pages-budget.sh type-root-literal.sh fx-graph.test.sh fx-graph.sh registry-read-predicate.test.sh registry-read-predicate.sh pr-go-test.test.sh pr-go-test.sh; do
  echo "==> $script"
  if bash "$dir/$script"; then
    echo "==> $script PASSED"
  else
    echo "==> $script FAILED"
    status=1
  fi
done

# The server architectural-debt ratchet (#1120). server.yml owns the script,
# but that workflow is path-filtered and does not run on pushes to `dev`, so the
# baselines drifted there (cross-domain setters 3 -> 7, apperror Style A
# 1225 -> 1241) unseen until the next promotion -- while lefthook's pre-commit
# run of the same script failed every server-side commit in the meantime. It is
# a grep/awk pass with no build, no Postgres and no node, so it runs here with
# the other cheap guards and lands in the required `ci` job without a
# workflow-file change (the same route base-check.test.sh and the release-tag
# suites below take). `--self-test` proves the counters still inspect the tree
# before the gate trusts their zeros; the golangci-lint `--lint-counts` half
# stays in server.yml, which has that toolchain installed.
echo "==> apps/server/scripts/lint-ratchet.sh"
if bash "$root/apps/server/scripts/lint-ratchet.sh" --self-test \
   && bash "$root/apps/server/scripts/lint-ratchet.sh"; then
  echo "==> apps/server/scripts/lint-ratchet.sh PASSED"
else
  echo "==> apps/server/scripts/lint-ratchet.sh FAILED"
  status=1
fi

# The cli counterpart (#1859). cli.yml is path-filtered and does not run on
# pushes to `dev`, so a grep/awk debt count can drift there unseen until the
# promotion; the same route as the server ratchet above puts it in the required
# `ci` job without a workflow-file change. `--lint-counts` needs golangci-lint
# and stays in cli.yml and the ci Go-lint block.
echo "==> apps/cli/scripts/lint-ratchet.sh"
if bash "$root/apps/cli/scripts/lint-ratchet.sh" --self-test \
   && bash "$root/apps/cli/scripts/lint-ratchet.sh"; then
  echo "==> apps/cli/scripts/lint-ratchet.sh PASSED"
else
  echo "==> apps/cli/scripts/lint-ratchet.sh FAILED"
  status=1
fi

# The shared golangci-lint base-resolution helper (#1859): server.yml, cli.yml
# and ci.yml all call it, and its fail-closed rules decide whether a Go lint
# gate runs at all. The hermetic suite pins the PR/push/null-before/
# unresolvable-base cases against a scratch repo and a stub linter, so the rules
# that used to exist in three unexercised `run:` copies cannot regress silently.
echo "==> .github/scripts/run-golangci-new-from-rev.test.sh"
if bash "$root/.github/scripts/run-golangci-new-from-rev.test.sh"; then
  echo "==> .github/scripts/run-golangci-new-from-rev.test.sh PASSED"
else
  echo "==> .github/scripts/run-golangci-new-from-rev.test.sh FAILED"
  status=1
fi

# The wiring guard for the three Go lint gates (#1859): all three workflows must
# call the shared helper, cli.yml and ci.yml must run the cli ratchet, and ci's
# Setup Go must cache. The workflow hunks are blocked by the lane token's missing
# `workflows` permission, so each pending file is a shrinking-baseline entry
# (.github/scripts/check-go-lint-wiring.baseline) handed to a credential that can
# push .github/workflows/**; the guard enforces the contract as soon as a hunk is
# applied and fails on a stale entry, so the migration cannot be half-applied
# later. It runs here because the required `ci` job runs this file.
echo "==> .github/scripts/check-go-lint-wiring.sh"
if bash "$root/.github/scripts/check-go-lint-wiring.sh" --self-test \
   && bash "$root/.github/scripts/check-go-lint-wiring.sh"; then
  echo "==> .github/scripts/check-go-lint-wiring.sh PASSED"
else
  echo "==> .github/scripts/check-go-lint-wiring.sh FAILED"
  status=1
fi

# The release tag reconcile/dispatch decision tables (#1047): a release PR
# merged by `app/github-actions` raises its push from GITHUB_TOKEN, for which
# GitHub starts no workflow runs, so auto-tag's push trigger never fires and the
# tag (and the whole fan-out) never happens. Both suites drive the scripts the
# review gate and the scheduled watchdog call, with a fake `gh` on PATH: offline,
# no credentials. They run here so the required `ci` job exercises them without
# a workflow-file change.
#
# `review-gate.test.sh` is the third: it decides which comment arms, disarms or
# is ignored by `github-review-gate.yml` (#1385). That logic used to live in a
# `run:` block no test could reach, and the author filter in it was inverted for
# rejections -- product #1036 merged 2m12s after a trusted `CHANGES_REQUESTED`.
# `check-secret-environments.test.sh` is the last suite: the guard and its
# shrinking baseline land here, not in a workflow step, because the required
# `ci` job runs this file and the lane token cannot push .github/workflows/**
# (no `workflows` permission). It exercises the scanner, the baseline's stale
# and wrong-environment rules, and the guard's wiring below (#1232).
# `sandbox-runtime.test.sh` is #1678: the e2e `sandbox` job used to gate its
# runsc prerequisite and its "the gvisor subtest really ran" greps on the raw
# `sandbox_runtime` input, while the suite it gates accepts five spellings for
# two runtimes (empty/standard/runc, gvisor/runsc, case-insensitive, trimmed).
# A caller forwarding `runsc` therefore made the suite demand runsc while the
# job skipped every runsc assertion and died later inside a materialisation
# subtest (#1647's symptom). `.github/scripts/sandbox-runtime.sh` is now the one
# normalisation point; its hermetic suite pins the two canonical words, the
# fail-closed rejection of an unknown value, the vocabulary's agreement with
# both Go suites, and -- the regression that matters -- that the workflow gates
# only on the canonical value. The workflow half of that change is listed in
# .github/scripts/sandbox-runtime.baseline (the lane token has no `workflows`
# permission, so it could not be pushed here); the guard enforces the contract
# as soon as a human applies it, and fails on the stale baseline entry until
# they delete it. It runs here because the required `ci` job runs this file.
# `ensure-release.test.sh` is #1031's suite for the one helper that may create
# the shared `v*` Release object. The tag fan-out's five writers still
# blind-create (or poll for) that object, which is how v0.103.0 shipped without
# its memory-cli-* binaries: the create lost the race with `already_exists` and
# its retry retried the create. Their call-site change is baselined
# (.github/scripts/release-object-writers.baseline) for the same reason as the
# guards above -- no `workflows` permission -- so the suite runs here, drives
# the helper against a stub `gh`, and fails on a new blind creator or a stale
# baseline entry.
# promotion-gate.sh is #1815: the required `promotion` context must not go green
# before it has proved anything. `promotion.yml` skips every suite on a draft PR,
# and its aggregator failed only on `failure`/`cancelled` -- so a skipped suite
# passed the gate, and a draft `dev -> main` PR reported `promotion` green in ~2 s
# having run nothing. Between `gh pr ready` and the `ready_for_review` run
# registering on the same SHA every required context on the head is green, so a
# merge that reads that rollup can land a promotion with no DB tests, no
# Playwright, no e2e, no SDK and no iOS suite. The guard drives the workflow's
# own aggregator block over a truth table (draft => fail, skipped => fail,
# unreadable draft state => fail) and its suite pins the shapes it must reject.
# The workflow hunk is .github/scripts/promotion-gate.patch, baselined in
# promotion-gate.baseline for the same reason sandbox-runtime is: the lane's
# GitHub App token has no `workflows` permission (#1900 applies it). The guard
# exits 3 while the defect is baselined, and 3 is NOT a pass: this block reports
# BASELINED, never PASSED, and the OK summary below does not claim the promotion
# draft gate. Printing PASSED for a still-fail-open required gate is the exact
# "green list that is not proof" this file exists to prevent.
promotion_gate_baselined=0
echo "==> .github/scripts/promotion-gate.sh"
set +e
bash "$root/.github/scripts/promotion-gate.sh"
promotion_gate_status=$?
set -e
case "$promotion_gate_status" in
  0)
    echo "==> .github/scripts/promotion-gate.sh PASSED"
    ;;
  3)
    echo "==> .github/scripts/promotion-gate.sh BASELINED -- NOT a pass: the required promotion gate is still fail-open on a draft PR (#1815); the workflow hunk needs a token with workflows: write (tracked in #1900)"
    promotion_gate_baselined=1
    ;;
  *)
    echo "==> .github/scripts/promotion-gate.sh FAILED"
    status=1
    ;;
esac

# promotion-dev-suite.py is #1902: the heavy suites `promotion.yml` calls
# (server DB, Playwright, iOS simulator, e2e, SDKs) ran only on a `dev -> main`
# PR, so a test that cannot pass merged to `dev` green and was discovered at the
# cut -- eight failures, four root causes and four fix PRs in one measured
# promotion window. The same window's `web-ui` job ran every suite with
# `continue-on-error`, so a failed suite listed as `success` in the job's step
# list. The guard requires both halves: a scheduled dispatch of `promotion.yml`
# at ref `dev`, and no softened step in the `web-ui` job. Its workflow hunk is
# `.github/scripts/promotion-dev-suite.patch`; the lane token has no `workflows`
# permission, so the two sites are baseline entries (a visible TODO, never a
# pass) until a credential that can push `.github/workflows/**` applies it.
# Like promotion-gate below, exit 3 is BASELINED and does NOT count as a pass.
promotion_dev_suite_baselined=0
echo "==> .github/scripts/promotion-dev-suite.py"
set +e
python3 "$root/.github/scripts/promotion-dev-suite.py"
promotion_dev_suite_status=$?
set -e
case "$promotion_dev_suite_status" in
  0)
    echo "==> .github/scripts/promotion-dev-suite.py PASSED"
    ;;
  3)
    echo "==> .github/scripts/promotion-dev-suite.py BASELINED -- NOT a pass: the promotion-only suites still run only at the cut, and a failing web-ui suite can still list as success (#1902); apply .github/scripts/promotion-dev-suite.patch from a lane with workflows: write"
    promotion_dev_suite_baselined=1
    ;;
  *)
    echo "==> .github/scripts/promotion-dev-suite.py FAILED"
    status=1
    ;;
esac
# ios-release-xcode-path.sh is #2098: .github/workflows/ios-release.yml
# documented the workflow_dispatch `xcode_path` override with
# /Applications/Xcode_27.1.app -- a bundle the Mac build host does not have, and
# no longer the accepted toolchain (27.2 is accepted as of 2026-12-11), so a
# copied example fails `select-xcode` for a bundle that does not exist. The
# workflow hunk is .github/scripts/ios-release-xcode-path.patch because this
# lane's token has no `workflows` permission, so the guard exits 3 while the
# patch is waiting; 3 is NOT a pass, and this block reports PENDING, never
# PASSED. The hand-off is executable, not a to-do nothing runs (#2106): the
# guard's --apply applies the patch and removes it in one step, and its
# --self-test applies the shipped patch to the shipped workflow and proves the
# resulting tree passes the guard, so an actor with `workflows: write` has
# nothing left but the commit and push. Once it lands, the guard enforces the
# wording -- the versioned example cannot come back -- and fails while an
# applied patch is still present, so the hand-off cannot be left behind.
ios_release_xcode_path_pending=0
echo "==> .github/scripts/ios-release-xcode-path.sh --self-test"
if bash "$root/.github/scripts/ios-release-xcode-path.sh" --self-test; then
  echo "==> .github/scripts/ios-release-xcode-path.sh --self-test PASSED"
else
  echo "==> .github/scripts/ios-release-xcode-path.sh --self-test FAILED"
  status=1
fi
echo "==> .github/scripts/ios-release-xcode-path.sh"
set +e
bash "$root/.github/scripts/ios-release-xcode-path.sh"
ios_release_xcode_path_status=$?
set -e
case "$ios_release_xcode_path_status" in
  0)
    echo "==> .github/scripts/ios-release-xcode-path.sh PASSED"
    ;;
  3)
    echo "==> .github/scripts/ios-release-xcode-path.sh PENDING -- NOT a pass: .github/workflows/ios-release.yml still documents the stale Xcode 27.1 example; from a lane with workflows: write run a trusted script copy from the protected main branch (never the branch-controlled .github/scripts copy): git show origin/main:.github/scripts/ios-release-xcode-path.sh > /tmp/ios-release-xcode-path.sh && bash /tmp/ios-release-xcode-path.sh --apply --root ., commit the edited workflow and the deleted patch in one commit (#2098)"
    ios_release_xcode_path_pending=1
    ;;
  *)
    echo "==> .github/scripts/ios-release-xcode-path.sh FAILED"
    status=1
    ;;
esac

# cli-release-windows.sh is #2033: the release matrix cross-compiled linux and
# darwin only, while the build step already handled `.exe` and the README plus
# both install scripts download memory-cli-windows-<arch>.zip. The workflow hunk
# is .github/scripts/cli-release-windows.patch because this lane's token has no
# `workflows` permission; exit 3 is PENDING, never a pass. Once applied, the
# guard enforces the matrix and fails while the patch is left behind.
cli_release_windows_pending=0
echo "==> .github/scripts/cli-release-windows.sh"
set +e
bash "$root/.github/scripts/cli-release-windows.sh"
cli_release_windows_status=$?
set -e
case "$cli_release_windows_status" in
  0)
    echo "==> .github/scripts/cli-release-windows.sh PASSED"
    ;;
  3)
    echo "==> .github/scripts/cli-release-windows.sh PENDING -- NOT a pass: .github/workflows/cli-release.yml still has no Windows matrix; apply .github/scripts/cli-release-windows.patch from a lane with workflows: write (#2033)"
    cli_release_windows_pending=1
    ;;
  *)
    echo "==> .github/scripts/cli-release-windows.sh FAILED"
    status=1
    ;;
esac

for suite in reconcile-release-tag.test.sh dispatch-release-tag.test.sh review-gate.test.sh check-secret-environments.test.sh ensure-release.test.sh sandbox-runtime.test.sh promotion-gate.test.sh promotion-dev-suite.test.sh; do
  echo "==> .github/scripts/$suite"
  if bash "$root/.github/scripts/$suite"; then
    echo "==> .github/scripts/$suite PASSED"
  else
    echo "==> .github/scripts/$suite FAILED"
    status=1
  fi
done

# Signing and App credentials live in the `signing` / `dev-dispatch`
# environments instead of repo-level secrets (#1232): a repository secret is
# readable by any workflow run a pushed branch can add (`on: pull_request` +
# `run: … ${{ secrets.X }}`) with no approval, while an environment secret
# requires the job to declare the environment and the environment's deployment
# branch policy refuses agent-pushed refs. This guard keeps the tree half -- a
# job that reads one of those secrets must declare the environment that owns it
# -- and every such job now does; the shrinking baseline
# (check-secret-environments.baseline) is empty and may be absent. A finding
# fails; a stale baseline entry fails too, so a regression cannot be baselined
# silently. It runs here because this file is what the required `ci` job
# executes, so the guard needs no workflow-file change (the route
# fetch-hygiene.sh takes for the same permission gap).
echo "==> .github/scripts/check-secret-environments.py"
if python3 "$root/.github/scripts/check-secret-environments.py" --self-test \
   && python3 "$root/.github/scripts/check-secret-environments.py"; then
  echo "==> .github/scripts/check-secret-environments.py PASSED"
else
  echo "==> .github/scripts/check-secret-environments.py FAILED"
  status=1
fi

# check-environment-policy.py is #2062: check-secret-environments.py keeps the
# tree half of #1232 (a job reading a signing/App secret must declare the
# environment that owns it), but the platform half is a repository setting. The
# `signing` environment's deployment_branch_policy was found UNSET, so any
# branch's workflow could declare it and read the App Store Connect key and
# distribution certificate -- the comment in ios-release.yml claimed a `main`/
# `v*` policy that GitHub was not enforcing. The guard's hermetic suite pins the
# judgement (unset, protected-only, missing ref, extra ref, unprotected `dev`,
# and the shipped comment patch) and is what runs here: the live check needs a
# repository admin token, because GITHUB_TOKEN has no Environments permission,
# so it stays a runbook step documented in
# SECURITY.md rather than a red required check. The suite is wired here because
# this file is what the required `ci` job executes, so the guard needs no
# workflow-file change (the lane token has no `workflows` permission).
echo "==> .github/scripts/check-environment-policy.test.sh"
if bash "$root/.github/scripts/check-environment-policy.test.sh"; then
  echo "==> .github/scripts/check-environment-policy.test.sh PASSED"
else
  echo "==> .github/scripts/check-environment-policy.test.sh FAILED"
  status=1
fi

# The --tree half of the same guard: the signing workflows' comments must state
# the policy the live check enforces. This lane's token has no `workflows`
# permission, so the comment hunk is .github/scripts/signing-environment-policy.patch
# and exit 3 is a PENDING hand-off, never a pass. The patch is untrusted input
# to the credentialed lane: --tree and --apply reject any hunk beyond comment
# lines in the signing workflows. PENDING is intentionally non-blocking in this
# job until the privileged hand-off runs: this lane cannot change
# `.github/workflows/**`, and failing every PR for that would pressure
# maintainers to drop the check. Every other exit code fails the job.
environment_policy_pending=0
echo "==> .github/scripts/check-environment-policy.py --tree"
set +e
python3 "$root/.github/scripts/check-environment-policy.py" --tree
environment_policy_status=$?
set -e
case "$environment_policy_status" in
  0)
    echo "==> .github/scripts/check-environment-policy.py --tree PASSED"
    ;;
  3)
    echo "==> .github/scripts/check-environment-policy.py --tree PENDING -- NOT a pass: the signing workflow comments still claim the old policy; from a lane with workflows: write run a trusted guard copy from the protected main branch (never the branch-controlled .github/scripts copy): git show origin/main:.github/scripts/check-environment-policy.py > /tmp/check-environment-policy.py && python3 /tmp/check-environment-policy.py --apply --root . (#2062)"
    environment_policy_pending=1
    ;;
  *)
    echo "==> .github/scripts/check-environment-policy.py --tree FAILED"
    status=1
    ;;
esac

# The connector dev channel must not resolve a tag named like a branch (#956).
# install.test.sh stubs curl/tar, so it runs offline.
echo "==> apps/connector.linux/install.test.sh"
if bash "$root/apps/connector.linux/install.test.sh"; then
  echo "==> apps/connector.linux/install.test.sh PASSED"
else
  echo "==> apps/connector.linux/install.test.sh FAILED"
  status=1
fi

# e2e/scripts/check-server-image.sh is #1786: the compose e2e stack defaults to
# ghcr.io/emergent-company/memory-server:latest, which only ever names a
# release (`latest` is aliased only on the default branch, which a tag push is
# not), so host-run e2e of unreleased API surface silently ran old code -- a
# route the checkout added answered 404 and read as product breakage across two
# review rounds. The guard compares the image's OCI revision label with HEAD at
# `server:start`; its hermetic suite (stub docker, throwaway git repositories)
# pins the decisions that would otherwise invert -- a proven mismatch is
# refused unless the documented escape hatch is set, an unlabelled image only
# warns because CI builds its own that way, and a dirty image-input tree is
# warned about -- and keeps the guard wired into the e2e Taskfile and this
# file. It runs here because the required `ci` job runs this file.
echo "==> e2e/scripts/check-server-image.test.sh"
if bash "$root/e2e/scripts/check-server-image.test.sh"; then
  echo "==> e2e/scripts/check-server-image.test.sh PASSED"
else
  echo "==> e2e/scripts/check-server-image.test.sh FAILED"
  status=1
fi

if [ "$status" -ne 0 ]; then
  echo "preflight: FAILED"
  exit 1
fi

if [ "$promotion_gate_baselined" -eq 1 ] || [ "$promotion_dev_suite_baselined" -eq 1 ]; then
  echo "preflight: OK (base, base-check tests, version-drift tests, migration numbering, cross-branch Go declaration collisions and their regression suite, gofmt, CLI skill pin, stale docs, skip census, mcp authz, modelref split, runrole guard, schemadrift, gitleaks waivers, gitleaks env files, connector lint self-test, ui guardrails, brand gate tests, brand tokens, gh-pages budget self-tests, server architectural-debt ratchet, cli architectural-debt ratchet, golangci new-from-rev helper and its wiring guard, connector install channel, release tag reconcile/dispatch, release tag drift, fetch hygiene, secret environments, release object writers, sandbox runtime vocabulary, fx graph build/validation, registry-read liveness, package-scoped PR server unit tests, compose e2e server image guard)"
  if [ "$promotion_gate_baselined" -eq 1 ]; then
    echo "preflight: WARN: promotion-gate.sh is BASELINED, so this run did NOT verify the required promotion gate -- the workflow hunk needs workflows: write (#1900)"
  fi
  if [ "$promotion_dev_suite_baselined" -eq 1 ]; then
    echo "preflight: WARN: promotion-dev-suite.py is BASELINED, so this run did NOT verify the promotion dev dry run or the softened-step visibility -- the workflow hunk needs workflows: write (#1902)"
  fi
else
  echo "preflight: OK (base, base-check tests, version-drift tests, migration numbering, cross-branch Go declaration collisions and their regression suite, gofmt, CLI skill pin, stale docs, skip census, mcp authz, modelref split, runrole guard, schemadrift, gitleaks waivers, gitleaks env files, connector lint self-test, ui guardrails, brand gate tests, brand tokens, gh-pages budget self-tests, server architectural-debt ratchet, cli architectural-debt ratchet, golangci new-from-rev helper and its wiring guard, connector install channel, release tag reconcile/dispatch, release tag drift, fetch hygiene, secret environments, release object writers, sandbox runtime vocabulary, fx graph build/validation, registry-read liveness, package-scoped PR server unit tests, promotion draft gate, promotion dev dry run)"
fi

if [ "$environment_policy_pending" -eq 1 ]; then
  echo "preflight: WARN: check-environment-policy.py --tree is PENDING (intentionally non-blocking until the privileged hand-off runs), so this run did NOT fix the signing workflow comments -- .github/workflows/{ios-release,mac-release,mac-dev}.yml still claim the old \`main\`/\`v*\` policy; from a lane with workflows: write run a trusted guard copy from the protected main branch (never the branch-controlled .github/scripts copy): git show origin/main:.github/scripts/check-environment-policy.py > /tmp/check-environment-policy.py && python3 /tmp/check-environment-policy.py --apply --root . (#2062)"
fi

if [ "$ios_release_xcode_path_pending" -eq 1 ]; then
  echo "preflight: WARN: ios-release-xcode-path.sh is PENDING, so this run did NOT fix the ios-release xcode_path example -- .github/workflows/ios-release.yml still names Xcode 27.1; from a lane with workflows: write run a trusted script copy from the protected main branch (never the branch-controlled .github/scripts copy): git show origin/main:.github/scripts/ios-release-xcode-path.sh > /tmp/ios-release-xcode-path.sh && bash /tmp/ios-release-xcode-path.sh --apply --root ., commit, and push (#2098)"
fi

if [ "$cli_release_windows_pending" -eq 1 ]; then
  echo "preflight: WARN: cli-release-windows.sh is PENDING, so this run did NOT add the Windows CLI builds -- .github/workflows/cli-release.yml still has no windows/amd64 or windows/arm64 matrix; apply .github/scripts/cli-release-windows.patch from a lane with workflows: write (#2033)"
fi

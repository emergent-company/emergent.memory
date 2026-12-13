#!/usr/bin/env bash
# Hermetic self-test for the shared SwiftLint timeout-retry runner (#1779).
#
# SwiftLint exits 70 (EX_SOFTWARE) when one of its own rules exceeds its internal
# time limit. On a contended runner that is a flake: the same tree went green on
# one `ios-lint` run and red on a duplicate run of the same SHA during the
# v0.110.0 promotion (PR #1760), and `ios-lint` is required in the `promotion`
# gate — so a rule timeout failed a release with no actionable finding.
#
# scripts/lib/swiftlint-lint.sh retries exit 70 ONLY when the output carries the
# `rule timed out` signature, never a real violation and never a signature-less
# internal error; both lint scripts call it. Those judgements invert silently,
# so the suite pins every branch with a stub binary that needs no SwiftLint.
#
# Wired through scripts/preflight/all.sh, which the required `ci` job runs:
# ios.yml is path-filtered and has no `pull_request` trigger, so without this
# route the retry contract could regress without any PR turning red.
set -euo pipefail

root="$(git rev-parse --show-toplevel)"
cd "$root"

exec bash scripts/lib/swiftlint-lint.test.sh

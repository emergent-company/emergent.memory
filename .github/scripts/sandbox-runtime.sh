#!/usr/bin/env bash
# Canonicalise the sandbox runtime the Docker E2E suite should exercise (#1678).
#
# The suite parses MEMORY_SANDBOX_RUNTIME with
# apps/server/domain/sandbox's sandboxRuntimeMode -- five spellings for two
# runtimes, case-insensitively and whitespace-trimmed -- and rejects anything
# else:
#
#   "" | standard | runc   -> standard (runc)
#   gvisor | runsc         -> gvisor
#   anything else          -> error, never a silent default
#
# The e2e workflow's `sandbox` job gates its runsc prerequisite and its "the
# gvisor subtest really ran" greps on one runtime. Comparing those gates with
# the raw input made a second vocabulary: a caller forwarding `runsc` -- the
# spelling the suite's own error message uses -- would make the suite demand
# runsc while the job skipped every runsc assertion, and the run would die
# inside a materialisation subtest instead of at the friendly one-liner
# (#1647's symptom). This script is the single normalisation point: the
# workflow's `sandbox` job runs it once, publishes `standard` or `gvisor`, and
# every gate downstream compares that two-word output. (That wiring is the one
# hunk a coding-agent lane cannot push -- see sandbox-runtime.baseline.)
#
# Usage:
#   sandbox-runtime.sh [RAW]    # RAW defaults to $MEMORY_SANDBOX_RUNTIME
#   sandbox-runtime.sh --list   # the accepted vocabulary, one word per line
#
# Prints `standard` or `gvisor` on stdout. An unrecognised value prints an
# explanation to stderr and exits 2, so a typo fails the job instead of
# silently running -- and asserting -- the wrong runtime.
set -euo pipefail

if [ "${1-}" = "--list" ]; then
  printf '%s\n' standard runc gvisor runsc
  exit 0
fi

raw="${1-${MEMORY_SANDBOX_RUNTIME-}}"
# Lowercase and trim, the same normalisation the Go helper applies, so
# " GVISOR " is the same request as "gvisor".
canonical=$(printf '%s' "$raw" | tr '[:upper:]' '[:lower:]' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')

case "$canonical" in
  '' | standard | runc) printf 'standard\n' ;;
  gvisor | runsc) printf 'gvisor\n' ;;
  *)
    printf 'sandbox runtime %q is not one of: empty, "standard", "runc", "gvisor", "runsc"\n' "$raw" >&2
    exit 2
    ;;
esac

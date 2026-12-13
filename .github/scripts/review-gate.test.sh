#!/usr/bin/env bash
# Hermetic regression suite for review-gate.sh (#1385).
#
# WHY: this script decides whether a comment arms, disarms or is ignored, and
# every mistake is silent in the wrong direction. The one that happened in
# production is the rejection path: product #1036 merged 2m12s after a trusted
# `CHANGES_REQUESTED` on the same head, because the gate ignored every comment
# that was not authored by the review bot. The opposite mistake -- arming on a
# human's marker -- skips the wrapper's check list and marker gate.
#
# `bash -n` and a YAML parse catch none of that, so the suite stubs `gh` on PATH
# and asserts the exact commands run, or that none ran:
#
#   * a bot MERGE arms, dispatches the guard and starts the release path;
#   * a bot rejection disarms and re-dispatches the guard;
#   * a *trusted human* rejection disarms -- the fix itself (#1385);
#   * a MEMBER is trusted only through the id allowlist;
#   * a human MERGE marker never arms;
#   * a Bot is never trusted, even with its id in the allowlist;
#   * an *unlisted* App (`[bot]` login or `user.type: Bot`) is never a trusted
#     human either -- it is advisory, so it neither arms nor disarms (#1219);
#   * a stale marker or an unmarked comment does nothing;
#   * a *pinned* promotion (`chore/promote-* -> main`, single-parent tip) arms as
#     a merge commit, and a hotfix (`fix/* -> main`) still squashes (#1984);
#   * an unreadable or empty head parent count fails closed to `--squash` -- the
#     method must never drift to a merge commit because a read broke -- and a
#     non-numeric count arms nothing at all (#1477).
#
# `DISPATCH_RELEASE` points at a recording stub, so the release helper is not
# exercised here (it has its own suite, `dispatch-release-tag.test.sh`).
#
# Offline, deterministic, no credentials.
#
# Usage:
#   .github/scripts/review-gate.test.sh
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
script="$here/review-gate.sh"
if [[ ! -f $script ]]; then
  printf 'FAIL [review-gate]: script not found at %s\n' "$script" >&2
  exit 1
fi

REPO=emergent-company/emergent.memory
PR=1036
HEAD=ef8ab99b8aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
STALE=0123456789abcdef0123456789abcdef01234567
BOT='memory-review-memory-coding-7eaf[bot]'
ALLOW=1051101,4037961,188950

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
bin="$tmp/bin"
state="$tmp/state"
mkdir -p "$bin" "$state"

cat >"$bin/gh" <<'STUB'
#!/usr/bin/env bash
# Deterministic `gh` stand-in: records every call, answers the head read.
set -euo pipefail
: "${GH_STUB_STATE:?}"
printf '%s\n' "$*" >>"${GH_STUB_STATE}/calls"
if [[ "${1:-} ${2:-}" == "pr view" && "$*" == *"--json headRefOid"* ]]; then
  printf '%s\n' "${GH_STUB_HEAD:?}"
fi
# The PR's shape, which decides the merge method (#1473).
if [[ "${1:-} ${2:-}" == "pr view" && "$*" == *"--json baseRefName"* ]]; then
  printf '%s\n' "${GH_STUB_BASE:-dev}"
fi
if [[ "${1:-} ${2:-}" == "pr view" && "$*" == *"--json headRefName"* ]]; then
  printf '%s\n' "${GH_STUB_HEAD_REF:-feat/thing}"
fi
# Parent count of the head commit: >1 means the tip is a merge commit (#1473).
# `GH_STUB_PARENTS_EXIT` makes the read fail and `GH_STUB_PARENTS=` makes it
# answer nothing; both are the unshaped-head path the gate must fail *closed*
# to `--squash` on, never drift to a merge commit (#1477).
if [[ "${1:-}" == api && "${2:-}" == repos/*/commits/* ]]; then
  parents_exit=${GH_STUB_PARENTS_EXIT:-0}
  if [[ "$parents_exit" != 0 ]]; then
    exit "$parents_exit"
  fi
  printf '%s\n' "${GH_STUB_PARENTS-1}"
fi
# The bot-identity lookup review-gate.sh uses when AUTHOR_TYPE is not passed.
if [[ "${1:-}" == api && "${2:-}" == users/* ]]; then
  printf '%s\n' "${GH_STUB_USER_TYPE:-User}"
fi
exit 0
STUB

cat >"$bin/release-stub" <<'STUB'
#!/usr/bin/env bash
# Records the release dispatch the gate asks for.
printf 'release %s\n' "$*" >>"${GH_STUB_STATE}/calls"
STUB
chmod +x "$bin/gh" "$bin/release-stub"

fail=0
n=0
ok() { n=$((n + 1)); printf 'ok [review-gate]: %s\n' "$1"; }
bad() {
  n=$((n + 1))
  printf 'FAIL [review-gate]: %s\n' "$1" >&2
  sed 's/^/    call: /' "${state}/calls" >&2 || true
  fail=1
}

status=0
run_case() { # <author> <assoc> <id> <body> [ENV=value...]
  local author=$1 assoc=$2 id=$3 body=$4
  shift 4
  : >"${state}/calls"
  status=0
  env -u BOT_LOGINS -u BOT_LOGIN_LEGACY -u TRUSTED_IDS -u AUTHOR_TYPE \
    PATH="${bin}:${PATH}" \
    GH_STUB_STATE="${state}" GH_STUB_HEAD="${HEAD}" \
    GH_STUB_BASE="${GH_STUB_BASE:-dev}" \
    GH_STUB_HEAD_REF="${GH_STUB_HEAD_REF:-feat/thing}" \
    GH_STUB_PARENTS="${GH_STUB_PARENTS:-1}" \
    REPO="${REPO}" PR="${PR}" AUTHOR="${author}" AUTHOR_ASSOC="${assoc}" \
    AUTHOR_ID="${id}" BODY="${body}" \
    DISPATCH_RELEASE="${bin}/release-stub" \
    "$@" \
    bash "$script" >"${tmp}/out" 2>"${tmp}/err" || status=$?
}

# `armed` answers "armed at all" and is only for the *negative* assertions. A
# case that expects auto-merge to be enabled states the method it expects with
# `armed_squash`/`armed_merge`, so a gate that swapped one method for the other
# fails that case instead of slipping through a method-agnostic match (#1477).
armed() { grep -qE "^pr merge ${PR} --repo ${REPO} --auto (--squash|--merge)$" "${state}/calls"; }
armed_squash() { grep -qxF "pr merge ${PR} --repo ${REPO} --auto --squash" "${state}/calls"; }
armed_merge() { grep -qxF "pr merge ${PR} --repo ${REPO} --auto --merge" "${state}/calls"; }
disarmed() { grep -qxF "pr merge ${PR} --repo ${REPO} --disable-auto" "${state}/calls"; }
guard_dispatched() { grep -qxF "workflow run merge-guard.yml --repo ${REPO} -f pr=${PR}" "${state}/calls"; }
release_started() { grep -q '^release ' "${state}/calls"; }
no_action() { ! grep -qE '^(pr merge|workflow run|release)' "${state}/calls"; }

comment() { # <sha> <verdict...>
  local sha=$1
  shift
  printf 'Reviewed-SHA: %s\n' "$sha"
  local v
  for v in "$@"; do printf 'Verdict: %s\n' "$v"; done
}

# 1. A bot MERGE arms, dispatches the guard and starts the release path.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_squash || armed_merge || ! guard_dispatched || ! release_started || disarmed; then
  bad "a bot MERGE arms --squash, dispatches the guard and starts the release path (exit ${status})"
else
  ok "a bot MERGE arms, dispatches the guard and starts the release path"
fi

# 2. A bot rejection disarms.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" CHANGES_REQUESTED)" \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || armed || ! disarmed || ! guard_dispatched; then
  bad "a bot rejection disarms and re-evaluates the guard (exit ${status})"
else
  ok "a bot rejection disarms and re-evaluates the guard"
fi

# 3. THE FIX (#1385): a trusted human rejection disarms.
run_case mkucharz OWNER 1051101 "$(comment "$HEAD" CHANGES_REQUESTED)" \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || armed || ! disarmed || ! guard_dispatched; then
  bad "a trusted human (OWNER) rejection disarms (#1385) (exit ${status})"
else
  ok "a trusted human (OWNER) rejection disarms (#1385)"
fi

# 4. ... and does not depend on the bot list being configured at all.
run_case mkucharz COLLABORATOR 4037961 "$(comment "$HEAD" CHANGES_REQUESTED)"
if ((status != 0)) || armed || ! disarmed; then
  bad "a trusted rejection works with REVIEW_BOT_LOGINS unset (exit ${status})"
else
  ok "a trusted rejection works with REVIEW_BOT_LOGINS unset"
fi

# 5. A MEMBER is trusted only through the id allowlist.
run_case someone MEMBER 188950 "$(comment "$HEAD" CHANGES_REQUESTED)" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! disarmed; then
  bad "a MEMBER in the id allowlist is trusted to deny (exit ${status})"
else
  ok "a MEMBER in the id allowlist is trusted to deny"
fi

# 6. ... and not otherwise.
run_case someone MEMBER 999999 "$(comment "$HEAD" CHANGES_REQUESTED)" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! no_action; then
  bad "a MEMBER outside the allowlist is ignored (exit ${status})"
else
  ok "a MEMBER outside the allowlist is ignored"
fi

# 7. A fork contributor is ignored.
run_case outside-user CONTRIBUTOR 1234 "$(comment "$HEAD" CHANGES_REQUESTED)" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! no_action; then
  bad "a CONTRIBUTOR is ignored (exit ${status})"
else
  ok "a CONTRIBUTOR is ignored"
fi

# 8. A human MERGE marker never arms: the wrapper owns that path.
run_case mkucharz OWNER 1051101 "$(comment "$HEAD" MERGE)" \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! no_action; then
  bad "a human MERGE marker does not arm (exit ${status})"
else
  ok "a human MERGE marker does not arm"
fi

# 9. An id in the allowlist is never an *arming* route (#1290, #1310). A review
#    App's id was once in MERGE_GUARD_TRUSTED_USER_IDS; the policy is that an
#    allowlisted identity may deny, never arm. Read with the bot list that does
#    not name it, so the id allowlist is the only thing that could grant trust.
run_case reviewer-bot OWNER 357094646 "$(comment "$HEAD" MERGE)" \
  BOT_LOGINS=other-bot[bot] TRUSTED_IDS=357094646
if ((status != 0)) || armed || release_started; then
  bad "an allowlisted identity does not arm (exit ${status})"
else
  ok "an allowlisted identity does not arm"
fi

# 10. A stale marker acts on nothing.
run_case mkucharz OWNER 1051101 "$(comment "$STALE" CHANGES_REQUESTED)" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! no_action; then
  bad "a marker for another head is ignored (exit ${status})"
else
  ok "a marker for another head is ignored"
fi

# 11. A comment with no marker does nothing.
run_case mkucharz OWNER 1051101 "please fix the thing" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! no_action; then
  bad "an unmarked comment does nothing (exit ${status})"
else
  ok "an unmarked comment does nothing"
fi

# 12. Any non-MERGE verdict rejects, matching the guard: a quoted approval
#     template cannot approve over a rejection.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE CHANGES_REQUESTED)" BOT_LOGINS="$BOT"
if ((status != 0)) || armed || ! disarmed; then
  bad "a comment carrying MERGE and a rejection rejects (exit ${status})"
else
  ok "a comment carrying MERGE and a rejection rejects"
fi

# 13. Trailing whitespace after the verdict must not turn an approval into a
#     rejection (#1206 review). The first cut's greedy capture absorbed it,
#     `^MERGE$` then failed, and the gate disarmed a bot approval.
run_case "$BOT" MEMBER 357094646 "$(printf 'Reviewed-SHA: %s\nVerdict: MERGE   \n' "$HEAD")" \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_squash || armed_merge || disarmed; then
  bad "a verdict with trailing whitespace still arms --squash (exit ${status})"
else
  ok "a verdict with trailing whitespace still arms"
fi

# 14. A padded SHA line still matches, and a multi-word verdict still rejects --
#     the class the old awk allowed, with its tail trimmed rather than captured.
run_case "$BOT" MEMBER 357094646 "$(printf 'Reviewed-SHA: %s  \nVerdict: CHANGES REQUESTED\n' "$HEAD")" \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || armed || ! disarmed; then
  bad "a multi-word verdict with a padded SHA line rejects (exit ${status})"
else
  ok "a multi-word verdict with a padded SHA line rejects"
fi

# 15. An unlisted App is not a trusted human (#1219). The login ends in `[bot]`
#     and the association is OWNER, which the old `REVIEW_BOT_LOGINS`-only
#     predicate read as a person and honoured as a rejection. A bot's marker is
#     advisory in both directions, so this does nothing.
run_case 'some-app[bot]' OWNER 4242 "$(comment "$HEAD" CHANGES_REQUESTED)" \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! no_action; then
  bad "an unlisted [bot] App is not treated as a trusted human (#1219) (exit ${status})"
else
  ok "an unlisted [bot] App is not treated as a trusted human (#1219)"
fi

# 16. ... and the same holds when the only bot signal is `user.type: Bot` on a
#     login with no `[bot]` suffix, with its id even sitting in the human
#     allowlist: identity outranks the variable. The type comes from the users
#     API here, which is the route the gate uses when the payload field is not
#     passed as AUTHOR_TYPE.
run_case reviewer-app MEMBER 188950 "$(comment "$HEAD" CHANGES_REQUESTED)" \
  GH_STUB_USER_TYPE=Bot BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! no_action; then
  bad "a user.type:Bot author is not trusted through the id allowlist (#1219) (exit ${status})"
else
  ok "a user.type:Bot author is not trusted through the id allowlist (#1219)"
fi

# 17. The identity signal must not stop the *configured* review App from
#     arming: it appears as an App too (`[bot]` login and type Bot). Here the
#     payload field is passed directly, so both bot routes are exercised.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  AUTHOR_TYPE=Bot BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_squash || armed_merge || ! guard_dispatched || ! release_started || disarmed; then
  bad "a configured review App still arms --squash when user.type is Bot (exit ${status})"
else
  ok "a configured review App still arms when user.type is Bot"
fi

# 18. A `User` from the lookup changes nothing: an OWNER still denies, and the
#     lookup itself did not consume the decision.
run_case mkucharz OWNER 1051101 "$(comment "$HEAD" CHANGES_REQUESTED)" \
  GH_STUB_USER_TYPE=User BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || armed || ! disarmed; then
  bad "an OWNER with user.type User still denies after the lookup (exit ${status})"
else
  ok "an OWNER with user.type User still denies after the lookup"
fi

# 19. A `dev -> main` promotion arms as a MERGE COMMIT, not a squash (#1473).
#     Squashed, `dev`'s commits never join `main`'s history and every later
#     promotion re-presents the whole divergence (#1464 squashed a promotion of
#     102 files for one real change).
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  GH_STUB_BASE=main GH_STUB_HEAD_REF=dev BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_merge || armed_squash || ! guard_dispatched; then
  bad "a dev -> main promotion arms --merge, not --squash (#1473) (exit ${status})"
else
  ok "a dev -> main promotion arms --merge, not --squash (#1473)"
fi

# 20. A PR whose head tip is itself a merge commit arms as a merge commit too:
#     that shape only exists to carry ancestry (the `main -> dev` merge-back),
#     and squashing it keeps the tree while deleting the ancestry it added. That
#     is #1475: content equal to `main`, `main` still not an ancestor of `dev`.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  GH_STUB_HEAD_REF=chore/sync-main-into-dev GH_STUB_PARENTS=2 \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_merge || armed_squash; then
  bad "a merge-commit head arms --merge (#1473) (exit ${status})"
else
  ok "a merge-commit head arms --merge (#1473)"
fi

# 21. ... and an ordinary branch whose tip has one parent still squashes: the
#     method follows the head's shape, not the mere presence of a base name.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  GH_STUB_HEAD_REF=feat/thing GH_STUB_PARENTS=1 BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_squash || armed_merge; then
  bad "a single-parent head still arms --squash (exit ${status})"
else
  ok "a single-parent head still arms --squash"
fi

# 22. THE FAIL-CLOSED PATH (#1477). Shape read breaks: the commits API exits
#     non-zero, so the parent count is unknown. The gate must fall back to the
#     previous behaviour -- `--auto --squash` -- and must never drift to a merge
#     commit just because the read failed. That was verified by hand in #1476's
#     review and nothing pinned it until now.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  GH_STUB_PARENTS_EXIT=1 BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_squash || armed_merge || ! guard_dispatched; then
  bad "an unreadable head shape still arms --squash, never --merge (#1477) (exit ${status})"
else
  ok "an unreadable head shape still arms --squash, never --merge (#1477)"
fi

# 23. ... and the same holds when the read succeeds but answers nothing. An
#     empty parent count is not "more than one parent"; `-gt` on an empty string
#     must not be what decides the method.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  GH_STUB_PARENTS= BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_squash || armed_merge; then
  bad "an empty head shape still arms --squash (#1477) (exit ${status})"
else
  ok "an empty head shape still arms --squash (#1477)"
fi

# 24. A NON-NUMERIC parent count is the one input that does not reach `pr
#     merge`: `[[ "$parents" -gt 1 ]]` names a variable, `set -u` aborts on the
#     unbound name, and the script exits non-zero with the method undecided. No
#     arming, no disarm, no release -- the safe posture, recorded so a refactor
#     cannot quietly turn the abort into an arm.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  GH_STUB_PARENTS=unknown BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status == 0)) || armed || disarmed || release_started; then
  bad "a non-numeric head shape arms nothing and fails the run (#1477) (exit ${status})"
else
  ok "a non-numeric head shape arms nothing and fails the run (#1477)"
fi

# 25. A PINNED PROMOTION arms as a MERGE COMMIT (#1984). When `dev` churns under
#     the review suite the lane pins the promotion SHA to a `chore/promote-*`
#     branch and opens `chore/promote-* -> main`. That branch exists only to
#     carry `dev`'s ancestry into `main`, but its tip is a single commit, so the
#     merge-commit test above does not see it: squashed it recorded no ancestry
#     and v0.114.0 (#1978) left `dev` outside `main`'s history again.
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  GH_STUB_BASE=main GH_STUB_HEAD_REF=chore/promote-v0.114.0 GH_STUB_PARENTS=1 \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_merge || armed_squash; then
  bad "a pinned chore/promote-* -> main promotion arms --merge (#1984) (exit ${status})"
else
  ok "a pinned chore/promote-* -> main promotion arms --merge (#1984)"
fi

# 26. ... and the exception stays narrow: a hotfix targeting `main` is a real
#     linear change, not a carrier of ancestry, so it still squashes (#1984).
run_case "$BOT" MEMBER 357094646 "$(comment "$HEAD" MERGE)" \
  GH_STUB_BASE=main GH_STUB_HEAD_REF=fix/urgent-thing GH_STUB_PARENTS=1 \
  BOT_LOGINS="$BOT" TRUSTED_IDS="$ALLOW"
if ((status != 0)) || ! armed_squash || armed_merge; then
  bad "a fix/* -> main hotfix still arms --squash (#1984) (exit ${status})"
else
  ok "a fix/* -> main hotfix still arms --squash (#1984)"
fi

if ((fail)); then
  printf 'review-gate_test: FAILED\n' >&2
  exit 1
fi
printf 'review-gate_test: passed (%d cases)\n' "$n"

#!/usr/bin/env bash
# Decide what one review-marker comment does to the merge gate (#1385, #1047).
#
# WHY THIS IS A SCRIPT, NOT A `run:` BLOCK
# ----------------------------------------
# The job this replaced decided two things with `if` statements that were one
# comparison away from inverting, and one of them was inverted in production:
#
#   * **Arming is bot-only.** `github-review-gate.yml` exists because a review
#     comment cannot re-run `merge-guard` (it triggers on push/reopen), so the
#     gate dispatches the guard and arms auto-merge when the review App posts
#     `Verdict: MERGE`. A human's marker must not arm: a human who can post a
#     marker can run `scripts/merge-reviewed-pr.sh`, which applies the check and
#     marker gate the comment path does not.
#
#   * **Denying is anyone's.** Honouring a rejection grants nothing, so the
#     "never trusts a human-commenter" rule is not violated by it — and the old
#     author filter *was* the hole in #1385: product #1036 merged 2m12s after a
#     trusted `CHANGES_REQUESTED` on the same head, because the bridge ignored
#     every comment not authored by the review bot. A deny-only path for a
#     trusted human is the correction.
#
# Trust for the human half is the repository's own definition, read from the
# same places the merge guard reads it: `author_association` `OWNER`/
# `COLLABORATOR` (write access), or an immutable user id in
# `MERGE_GUARD_TRUSTED_USER_IDS` — `MEMBER` alone is org membership, which in
# these repos is what repository admins also report. A `Bot` is never trusted on
# either route, whatever a variable holds (#1290, #1310).
#
# Bot-ness is the same two-signal identity the merge guard reads (#1325,
# #1219): the `user.type` enum (case-insensitive) or an App login ending in
# `[bot]`. Membership in `REVIEW_BOT_LOGINS` is *not* how a bot is recognised —
# either payload field can be absent, and an unlisted App must never be read as
# a trusted human — it only names the review App whose marker may arm. A bot
# outside that list is advisory in both directions here, matching the guard: it
# neither arms nor disarms.
#
# The event payload's `user.type` is read from `AUTHOR_TYPE` when the caller
# passes it; a caller that only has the login still gets the same signal,
# because the users API reports `Bot` for an App account. That lookup is a
# fallback, not the primary: it fails open to the login suffix rather than
# turning an ordinary comment into a red run.
#
# Exit status: 0 for every decision, including "nothing to do". A non-zero exit
# would turn an ordinary comment into a red run, and the gate's own failure
# signal is the `merge-guard` check, not this job.
#
# Usage:
#   REPO=owner/name PR=42 BODY=... AUTHOR=... AUTHOR_ASSOC=... AUTHOR_ID=... \
#   [AUTHOR_TYPE=...] [BOT_LOGINS=...] [BOT_LOGIN_LEGACY=...] [TRUSTED_IDS=...] \
#   .github/scripts/review-gate.sh
set -euo pipefail

REPO=${REPO:?REPO is required}
PR=${PR:?PR is required}
AUTHOR=${AUTHOR:?AUTHOR is required}
BODY=${BODY:-}
AUTHOR_ASSOC=${AUTHOR_ASSOC:-}
AUTHOR_ID=${AUTHOR_ID:-}
AUTHOR_TYPE=${AUTHOR_TYPE:-}
BOT_LOGINS=${BOT_LOGINS:-}
BOT_LOGIN_LEGACY=${BOT_LOGIN_LEGACY:-}
TRUSTED_IDS=${TRUSTED_IDS:-}

# A whitespace/comma-only list counts as unset, and the legacy singular name is
# read only then (the same fallback the gate always had).
logins="$BOT_LOGINS"
if [[ -z "${logins//[[:space:],]/}" ]]; then
  logins="$BOT_LOGIN_LEGACY"
fi

# GitHub logins are case-insensitive; ids are not.
login_in_list() { # <list> <login>
  local list=$1 who=$2
  [[ -n "${list//[[:space:],]/}" ]] || return 1
  printf '%s\n' "$list" | tr ', ' '\n\n' | tr -s '[:space:]' '\n' | sed '/^$/d' \
    | grep -Fxiq -- "$who"
}
id_in_list() { # <list> <id>
  local list=$1 id=$2
  [[ -n "$id" && -n "${list//[[:space:],]/}" ]] || return 1
  printf '%s\n' "$list" | tr ', ' '\n\n' | tr -s '[:space:]' '\n' | sed '/^$/d' \
    | grep -Fxq -- "$id"
}

# Two signals, the same pair `merge-guard` reads (#1325): `user.type` is the
# documented enum and an App's `user.login` ends in `[bot]`. Both
# case-insensitive — a predicate that matches one spelling is a spelling away
# from trusting it — and neither alone is identity, because either field can be
# absent or renamed in a payload. This is what stops an unlisted App from being
# read as a trusted human (#1219).
author_type=$AUTHOR_TYPE
# A `[bot]` login is decisive on its own (and its brackets would need escaping in
# a path), so the lookup runs only for a login that does not carry the suffix.
if [[ -z "$author_type" && "${AUTHOR,,}" != *'[bot]' ]]; then
  author_type=$(gh api "users/${AUTHOR}" --jq '.type // ""' 2>/dev/null) || author_type=
fi
is_bot=0
if [[ "${author_type,,}" == "bot" ]] || [[ "${AUTHOR,,}" == *'[bot]' ]]; then
  is_bot=1
fi

# The configured list names the review App whose marker may arm. It is the
# *arming* decision, never the bot identity: a misconfigured list cannot turn
# an App into a person, and an unlisted App cannot arm.
is_configured_bot=0
if login_in_list "$logins" "$AUTHOR"; then is_configured_bot=1; fi

# A bot is never a trusted human, even when a variable lists its id: that
# misconfiguration is what made the gate delta-only twice (#1290, #1310).
is_trusted_human=0
if ((!is_bot)); then
  case "${AUTHOR_ASSOC^^}" in
    OWNER | COLLABORATOR) is_trusted_human=1 ;;
    *) id_in_list "$TRUSTED_IDS" "$AUTHOR_ID" && is_trusted_human=1 ;;
  esac
fi

if ((is_bot)); then
  if ((!is_configured_bot)); then
    echo "author ${AUTHOR} (${AUTHOR_ASSOC:-unknown}, id ${AUTHOR_ID:-unknown}) is a bot but not a configured review bot; a bot's marker is advisory, ignoring"
    exit 0
  fi
elif ((!is_trusted_human)); then
  echo "author ${AUTHOR} (${AUTHOR_ASSOC:-unknown}, id ${AUTHOR_ID:-unknown}) is neither a configured review bot nor a trusted identity; ignoring"
  exit 0
fi

# Marker parsing matches `scripts/lib/review-marker.sh` in the infra repo and the
# `merge-guard` workflow: a whole-line `Reviewed-SHA:` and one or more
# `Verdict:` lines, with any non-MERGE verdict rejecting. `grep`/`sed` rather
# than `awk` intervals: mawk (the default `awk` on some runners) has no `{40}`,
# which silently turns every marker into "unmarked".
#
# The trailing whitespace is trimmed *after* the capture, not inside it: the
# verdict class allows internal spaces (`CHANGES_REQUESTED` is one word today,
# but the old awk allowed a multi-word verdict and trimmed its tail), and a
# greedy capture would absorb the tail -- `Verdict: MERGE ` would parse as
# `MERGE `, fail the `^MERGE$` test, and classify a bot *approval* as a
# rejection. That is fail-closed, but it silently disarms the approval path this
# script exists for (#1206 review).
sha=$(printf '%s\n' "$BODY" \
  | grep -E '^Reviewed-SHA: [0-9a-f]{40}[[:space:]]*$' \
  | tail -n 1 \
  | sed -E 's/^Reviewed-SHA: ([0-9a-f]{40}).*$/\1/') || true
verdicts=$(printf '%s\n' "$BODY" \
  | sed -nE 's/^Verdict: ([A-Za-z_][A-Za-z_ ]*)[[:space:]]*$/\1/p' \
  | sed -E 's/[[:space:]]+$//') || true
if [[ -z "$sha" || -z "$verdicts" ]]; then
  echo "comment carries no Reviewed-SHA/Verdict marker; ignoring"
  exit 0
fi
verdict=MERGE
if printf '%s\n' "$verdicts" | grep -qv '^MERGE$'; then
  verdict=CHANGES_REQUESTED
fi

# A marker for another commit must never act on this one: the head may have
# moved since the review.
head=$(gh pr view "$PR" --repo "$REPO" --json headRefOid --jq '.headRefOid')
if [[ "$sha" != "$head" ]]; then
  echo "marker ${sha} does not name the head ${head}; ignoring"
  exit 0
fi

case "$verdict" in
  MERGE)
    if ((!is_bot)); then
      echo "a trusted human MERGE marker does not arm auto-merge: run scripts/merge-reviewed-pr.sh ${PR} (or its --arm) so the check list and marker gate are applied by the wrapper"
      exit 0
    fi
    # The guard is re-dispatched so the head gets a fresh verdict run (the
    # comment did not move the head, so no pull_request_target event exists).
    gh workflow run merge-guard.yml --repo "$REPO" -f pr="$PR" \
      || echo "warning: could not dispatch merge-guard"
    # The method follows the PR's shape (#1473). Squash is right for a feature,
    # docs, chore or hotfix branch: one linear commit on the base. It is wrong
    # for the shapes that exist to carry *ancestry*:
    #
    #   * `dev -> main` (the promotion). Squashed, `dev`'s commits never join
    #     `main`'s history, the merge base stays where the last unsquashed
    #     promotion left it, and every later promotion re-presents the whole
    #     divergence to a reviewer -- that is #1464: one real change, 102 files
    #     re-reviewed, and the change still had to ship as a hotfix to `main`;
    #   * a *pinned* promotion -- `chore/promote-* -> main` (#1984). The rig
    #     opens one when `dev` churns under the review suite: the lane pins a
    #     SHA on a `chore/promote-*` branch so the head stops moving, and that
    #     branch still exists only to carry `dev`'s ancestry into `main`. Its
    #     tip is a single commit, so the merge-commit test below does not see
    #     it -- squashed, it is the same ancestry loss as the `dev -> main`
    #     shape, only harder to spot (v0.114.0, #1978). The prefix match is
    #     deliberate: a hotfix (`fix/*`) targeting `main` is a real linear
    #     change and stays squashed;
    #   * any PR whose head *tip* is itself a merge commit -- the `main -> dev`
    #     merge-back that is the cheap way out of a squashed promotion. Squash
    #     keeps the tree and deletes the ancestry the PR was opened to add, so
    #     the divergence survives while looking repaired (#1475).
    #
    # Read from the API, not from the runner's checkout: `actions/checkout@v4`
    # may be shallow and need not contain the head at all.
    base=$(gh pr view "$PR" --repo "$REPO" --json baseRefName --jq '.baseRefName')
    head_ref=$(gh pr view "$PR" --repo "$REPO" --json headRefName --jq '.headRefName')
    method=--squash
    if [[ "$base" == main && ( "$head_ref" == dev || "$head_ref" == chore/promote* ) ]]; then
      method=--merge
    else
      parents=$(gh api "repos/${REPO}/commits/${head}" --jq '.parents | length' 2>/dev/null || true)
      if [[ "${parents:-1}" -gt 1 ]]; then
        method=--merge
      fi
    fi
    gh pr merge "$PR" --repo "$REPO" --auto "$method" \
      || echo "warning: could not enable auto-merge (${method#--})"
    # The armed merge is completed by the platform as `app/github-actions`, whose
    # GITHUB_TOKEN push starts no workflow runs -- so `auto-tag.yml` never fires
    # and a release bump lands untagged (#1363). The dispatch is exempt from that
    # suppression and is idempotent; it does nothing for a PR that did not touch
    # VERSION. 300s is most of this job's 10-minute budget and covers the usual
    # case (a marker is posted once the checks are green, so the merge lands in
    # seconds); a merge still held past it is reconciled by the scheduled
    # `release-tag-watchdog.yml`, which is why the helper exits 0 rather than red.
    bash "${DISPATCH_RELEASE:-$(dirname "${BASH_SOURCE[0]}")/dispatch-release-tag.sh}" "$PR" \
      --repo "$REPO" --wait 300 \
      || echo "warning: could not start the release path for a VERSION bump"
    ;;
  CHANGES_REQUESTED)
    # Deny-only, and immediate: dispatch the guard so a previously-green verify
    # cannot stand after a rejection on an unchanged head, then disarm. This is
    # the path that did not exist when #1036 landed 2m12s after a rejection.
    gh workflow run merge-guard.yml --repo "$REPO" -f pr="$PR" \
      || echo "warning: could not dispatch merge-guard"
    gh pr merge "$PR" --repo "$REPO" --disable-auto || true
    ;;
esac

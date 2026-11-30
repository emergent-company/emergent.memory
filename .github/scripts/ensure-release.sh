#!/usr/bin/env bash
# Get-or-create the GitHub Release object for a tag, then optionally update it.
#
# WHY THIS EXISTS (#1031)
# -----------------------
# Every tag push starts a fan-out of workflows that all need the *same* Release
# object (`v*`): cli-release.yml (CLI tarballs + notes), connector-release.yml,
# mac-release.yml, publish-self-hosted-images.yml (images-ready.txt sentinel) and
# release-versions.yml (release-versions.json). They start within seconds of each
# other, so "check, then create" is a race:
#
#   * on v0.102.3 the CLI job reached GitHub first and created the object, and
#     everything was fine;
#   * on v0.103.0 a sibling workflow created it at 15:33:37Z first, so
#     softprops/action-gh-release found no release through getReleaseByTag, tried
#     to CREATE, got HTTP 422 `already_exists`, retried the *create* twice more,
#     gave up -- and the upload step never ran. The published release had 12
#     assets and none of the three `memory-cli-*` tarballs that install.sh
#     downloads. Only `Verify CLI release assets` noticed, after the fact.
#
# The fix is idempotency, not scheduling: create only when the object is
# genuinely absent, and treat *any* create failure as "re-check, a concurrent
# writer may have won" before retrying. Losing the race then takes the update
# path, which is the path that uploads assets, instead of failing the job.
#
# This is also why the fan-out does not share a `concurrency:` group keyed on
# the tag: GitHub keeps at most one *running* and one *pending* run per group,
# so the third of five tag-triggered writers would cancel the second one's
# pending run and silently drop that workflow's release work. A group that
# cancels release jobs is worse than a race that every writer can tolerate.
#
# Only per-writer idempotency makes ordering irrelevant, so this file is the
# single allowed creator of the shared release object in those workflows; the
# `Release object writers` step in ci.yml asserts that they all call it and that
# none of them blind-creates.
#
# USAGE
# -----
#   .github/scripts/ensure-release.sh <tag>
#
# ENVIRONMENT
#   GH_TOKEN                token used by `gh` (required)
#   RELEASE_TITLE           release title, applied on create and on update
#   RELEASE_NOTES_FILE      notes file, applied on create and on update
#   RELEASE_GENERATE_NOTES  '1' to pass --generate-notes when creating
#   RELEASE_REPO            optional `--repo owner/name` passthrough
#   RELEASE_ATTEMPTS        create attempts before giving up (default 5)
#   RELEASE_RETRY_DELAY     seconds between attempts (default 5)
#
# EXIT
#   0  the release object exists (created here or by a concurrent writer) and
#      the requested title/notes were applied
#   1  the object could not be confirmed after every attempt
#   2  usage error
set -euo pipefail

usage() {
  echo "usage: $(basename "$0") <tag>" >&2
}

if [[ $# -ne 1 || -z ${1:-} ]]; then
  usage
  exit 2
fi

tag="$1"
title="${RELEASE_TITLE:-}"
notes_file="${RELEASE_NOTES_FILE:-}"
generate_notes="${RELEASE_GENERATE_NOTES:-}"
attempts="${RELEASE_ATTEMPTS:-5}"
retry_delay="${RELEASE_RETRY_DELAY:-5}"

if ! [[ $attempts =~ ^[1-9][0-9]*$ ]]; then
  echo "::error::RELEASE_ATTEMPTS must be a positive integer, got '${attempts}'" >&2
  exit 2
fi

if [[ -n $notes_file && ! -f $notes_file ]]; then
  echo "::error::RELEASE_NOTES_FILE='${notes_file}' does not exist" >&2
  exit 1
fi

# All gh calls go through this wrapper so the optional --repo is applied once.
gh_release() {
  if [[ -n ${RELEASE_REPO:-} ]]; then
    gh release "$@" --repo "${RELEASE_REPO}"
  else
    gh release "$@"
  fi
}

release_exists() {
  gh_release view "$tag" >/dev/null 2>&1
}

update_release() {
  local args=()
  if [[ -n $title ]]; then
    args+=(--title "$title")
  fi
  if [[ -n $notes_file ]]; then
    args+=(--notes-file "$notes_file")
  fi
  if [[ ${#args[@]} -eq 0 ]]; then
    echo "release ${tag} is present; nothing to update"
    return 0
  fi
  if ! gh_release edit "$tag" "${args[@]}"; then
    echo "::error::release ${tag} exists but its title/notes could not be updated" >&2
    return 1
  fi
  echo "updated release ${tag}"
}

create_release() {
  local args=("create" "$tag" "--verify-tag")
  if [[ -n $title ]]; then
    args+=(--title "$title")
  fi
  if [[ -n $notes_file ]]; then
    args+=(--notes-file "$notes_file")
  elif [[ $generate_notes == "1" ]]; then
    args+=(--generate-notes)
  fi
  gh_release "${args[@]}"
}

attempt=1
while :; do
  if release_exists; then
    echo "release ${tag} already exists (created by another workflow or an earlier run)"
    if ! update_release; then
      exit 1
    fi
    exit 0
  fi

  echo "release ${tag} is absent; creating it (attempt ${attempt}/${attempts})"
  if output="$(create_release 2>&1)"; then
    if [[ -n $output ]]; then
      printf '%s\n' "$output"
    fi
    echo "created release ${tag}"
    exit 0
  fi
  # The create failed. The v0.103.0 state is exactly this: another workflow
  # created the object between our view and our create, so `already_exists` is
  # success -- re-check and take the update path instead of retrying the create.
  printf '%s\n' "$output" >&2
  if release_exists; then
    echo "::notice::release ${tag} was created concurrently by another workflow; switching to the update path"
    if ! update_release; then
      exit 1
    fi
    exit 0
  fi

  if [[ $attempt -ge $attempts ]]; then
    echo "::error::could not create or find release ${tag} after ${attempts} attempt(s)" >&2
    exit 1
  fi

  sleep "${retry_delay}"
  attempt=$((attempt + 1))
done

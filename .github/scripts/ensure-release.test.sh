#!/usr/bin/env bash
# Hermetic regression suite for .github/scripts/ensure-release.sh (#1031).
#
# WHY: on the v0.103.0 tag fan-out the CLI release job lost a race with a
# sibling workflow that created the Release object first. The create returned
# `already_exists`, the retry loop retried the CREATE instead of falling through
# to an update, and the memory-cli-* upload never ran -- the release shipped
# without the binaries customers install, and only `Verify CLI release assets`
# noticed. `gh` is stubbed here (no network, no credentials) so every branch of
# the get-or-create decision can be driven deterministically:
#
#   * absent object            -> exactly one create, no edit;
#   * present object           -> no create, title/notes applied;
#   * create loses the race    -> `already_exists` is success: ONE create, then
#                                 the update path (this is the v0.103.0 case);
#   * object never appears     -> bounded retries, then a non-zero exit;
#   * missing notes file       -> fail before any gh call.
#
# It also asserts the invariant the helper exists to enforce: the tag fan-out's
# release-object writers call ensure-release.sh and never blind-create the
# release themselves, and `Verify CLI release assets` is still in place.
#
# Usage:
#   .github/scripts/ensure-release.test.sh
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
script="$here/ensure-release.sh"
workflows="$root/.github/workflows"
tag=v1.2.3

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

pass=0
fail=0
ok() { echo "ok   - $1"; pass=$((pass + 1)); }
bad() {
  echo "FAIL - $1" >&2
  fail=$((fail + 1))
}

mkdir -p "$tmp/bin"
cat >"$tmp/bin/gh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
state="${STUB_STATE:?STUB_STATE not set}"
printf '%s\n' "$*" >>"$state/invocations"

case "${1:-} ${2:-}" in
  "release view")
    [[ -e "$state/exists" ]]
    ;;
  "release create")
    case "${STUB_CREATE_MODE:-ok}" in
      ok)
        : >"$state/exists"
        echo "https://github.com/example/repo/releases/tag/stub"
        ;;
      concurrent)
        # Another writer created the object between our view and our create.
        # GitHub answers the create with HTTP 422 `already_exists`.
        : >"$state/exists"
        echo 'gh: Validation Failed (HTTP 422) {"resource":"Release","code":"already_exists","field":"tag_name"}' >&2
        exit 1
        ;;
      fail)
        echo 'gh: 500 Internal Server Error' >&2
        exit 1
        ;;
      *)
        echo "unknown STUB_CREATE_MODE=${STUB_CREATE_MODE:-}" >&2
        exit 2
        ;;
    esac
    ;;
  "release edit")
    if [[ ${STUB_EDIT_MODE:-ok} != ok ]]; then
      echo 'gh: 422 Validation Failed' >&2
      exit 1
    fi
    ;;
  *)
    echo "unexpected gh invocation: $*" >&2
    exit 2
    ;;
esac
STUB
chmod +x "$tmp/bin/gh"
chmod +x "$script"

reset_state() {
  rm -rf "$tmp/state"
  mkdir -p "$tmp/state"
}

# ensure <label> <want-rc> [VAR=value ...]
ensure() {
  local label="$1" want="$2"
  shift 2
  set +e
  out="$(env PATH="$tmp/bin:$PATH" STUB_STATE="$tmp/state" RELEASE_RETRY_DELAY=0 \
    "$@" bash "$script" "$tag" 2>&1)"
  rc=$?
  set -e
  if [[ $rc -ne $want ]]; then
    bad "$label (want rc=$want, got rc=$rc, output: ${out//$'\n'/ | })"
    return 1
  fi
  return 0
}

calls() {
  local kind="$1"
  if [[ -f $tmp/state/invocations ]]; then
    grep -c "^${kind}" "$tmp/state/invocations" || true
  else
    echo 0
  fi
}

invocations() {
  cat "$tmp/state/invocations" 2>/dev/null || true
}

# --- absent object: create once -------------------------------------------
reset_state
if ensure "absent release creates it" 0; then
  [[ $(calls "release create") -eq 1 ]] &&
    [[ $(calls "release view") -eq 1 ]] &&
    [[ $(calls "release edit") -eq 0 ]] &&
    [[ -e $tmp/state/exists ]] &&
    ok "absent release: one create, no edit, success" ||
    bad "absent release: expected one create / no edit (invocations: $(invocations))"
fi
if grep -q -- '--verify-tag' <<<"$(invocations)"; then
  ok "create pins the tag with --verify-tag"
else
  bad "create must pass --verify-tag"
fi

# --- create payload -------------------------------------------------------
reset_state
printf 'notes body\n' >"$tmp/notes.md"
if ensure "create applies title and notes" 0 \
  RELEASE_TITLE="Memory $tag" RELEASE_NOTES_FILE="$tmp/notes.md"; then
  want="release create $tag --verify-tag --title Memory $tag --notes-file $tmp/notes.md"
  if grep -qxF "$want" "$tmp/state/invocations"; then
    ok "create passes --title and --notes-file"
  else
    bad "create args wrong: $(invocations)"
  fi
fi

reset_state
if ensure "create generates notes when asked" 0 \
  RELEASE_TITLE="Memory $tag" RELEASE_GENERATE_NOTES=1; then
  if grep -q -- '--generate-notes' <<<"$(invocations)"; then
    ok "RELEASE_GENERATE_NOTES=1 passes --generate-notes"
  else
    bad "expected --generate-notes"
  fi
fi

# --- object already there: update path, never create ----------------------
reset_state
: >"$tmp/state/exists"
if ensure "existing release takes the update path" 0 \
  RELEASE_TITLE="Memory $tag" RELEASE_NOTES_FILE="$tmp/notes.md"; then
  [[ $(calls "release create") -eq 0 ]] &&
    [[ $(calls "release edit") -eq 1 ]] &&
    grep -qxF "release edit $tag --title Memory $tag --notes-file $tmp/notes.md" \
      "$tmp/state/invocations" &&
    ok "existing release: no create, title/notes updated" ||
    bad "existing release: expected one edit and no create (invocations: $(invocations))"
fi

reset_state
: >"$tmp/state/exists"
if ensure "existing release with nothing to update" 0; then
  [[ $(calls "release create") -eq 0 ]] &&
    [[ $(calls "release edit") -eq 0 ]] &&
    ok "existing release with nothing to update: no create, no edit" ||
    bad "existing release without title/notes should not call create or edit (invocations: $(invocations))"
fi

# --- the v0.103.0 case: create loses the race ----------------------------
reset_state
if ensure "already_exists is success (update path)" 0 \
  STUB_CREATE_MODE=concurrent RELEASE_TITLE="Memory $tag" RELEASE_NOTES_FILE="$tmp/notes.md"; then
  if [[ $(calls "release create") -eq 1 && $(calls "release edit") -eq 1 ]]; then
    ok "concurrent create: the create is NOT retried, update path runs once"
  else
    bad "concurrent create: expected 1 create and 1 edit, got $(invocations)"
  fi
  if grep -q 'switching to the update path' <<<"$out"; then
    ok "concurrent create is reported as a lost race, not an error"
  else
    bad "concurrent create should log the update-path notice (output: $out)"
  fi
fi

reset_state
if ensure "already_exists without title/notes is success" 0 STUB_CREATE_MODE=concurrent; then
  [[ $(calls "release create") -eq 1 ]] &&
    [[ $(calls "release edit") -eq 0 ]] &&
    ok "concurrent create with nothing to update: success, no edit" ||
    bad "concurrent create without title/notes (invocations: $(invocations))"
fi

# --- retries are bounded and still fail loudly ---------------------------
reset_state
if ensure "never-appearing release fails after N attempts" 1 \
  STUB_CREATE_MODE=fail RELEASE_ATTEMPTS=3; then
  if [[ $(calls "release create") -eq 3 ]]; then
    ok "bounded retries: create attempted exactly RELEASE_ATTEMPTS times"
  else
    bad "bounded retries: expected 3 creates, got $(invocations)"
  fi
  grep -q 'could not create or find release' <<<"$out" &&
    ok "final failure names the tag" ||
    bad "final failure message missing (output: $out)"
fi

# --- validation happens before gh is touched -----------------------------
reset_state
if ensure "missing notes file fails before gh" 1 RELEASE_NOTES_FILE="$tmp/absent.md"; then
  if [[ ! -f $tmp/state/invocations ]]; then
    ok "missing notes file: no gh call"
  else
    bad "missing notes file: gh was invoked ($(invocations))"
  fi
fi

reset_state
set +e
out="$(env PATH="$tmp/bin:$PATH" STUB_STATE="$tmp/state" bash "$script" 2>&1)"
rc=$?
set -e
if [[ $rc -eq 2 && ! -f $tmp/state/invocations ]]; then
  ok "missing tag argument exits 2 before gh"
else
  bad "missing tag argument: want rc=2 and no gh call, got rc=$rc"
fi

# --- --repo passthrough --------------------------------------------------
reset_state
if ensure "RELEASE_REPO is passed to every call" 0 RELEASE_REPO=example/repo; then
  if [[ $(grep -c -- '--repo example/repo' "$tmp/state/invocations") -eq 2 ]]; then
    ok "RELEASE_REPO reaches view and create"
  else
    bad "RELEASE_REPO not passed to every call (invocations: $(invocations))"
  fi
fi

# --- an update that fails is not swallowed -------------------------------
reset_state
: >"$tmp/state/exists"
if ensure "failed update is a failure" 1 RELEASE_TITLE="Memory $tag" STUB_EDIT_MODE=fail; then
  grep -q 'could not be updated' <<<"$out" &&
    ok "failed title/notes update fails the step with a message" ||
    bad "failed update message missing (output: $out)"
fi

# --- fan-out ratchet: only ensure-release.sh may create the object -------
#
# Every tag fan-out writer listed in .github/release-workflows.txt that needs
# the shared `v*` Release object must create-or-find it through
# ensure-release.sh. A writer that still blind-creates is allowed only while it
# is named in release-object-writers.baseline -- a SHRINKING list of the sites
# this lane cannot edit, because its installation token has no `workflows`
# permission (#1031). A baseline entry for a migrated writer is stale and
# fails, so the list can only shrink; a *new* blind creator fails outright.
baseline_file="$here/release-object-writers.baseline"
manifest="$root/.github/release-workflows.txt"

shared_tag_re='\$\{?(GITHUB_REF_NAME|GITHUB_REF|TAG)\}?'

declare -A baselined=()
if [[ -f $baseline_file ]]; then
  while IFS= read -r line; do
    [[ -z $line || $line == \#* ]] && continue
    baselined["$line"]=1
  done <"$baseline_file"
else
  bad "release-object-writers.baseline is missing"
fi

declare -A in_manifest=()
if [[ -f $manifest ]]; then
  while IFS= read -r line; do
    [[ -z $line || $line == \#* ]] && continue
    in_manifest["${line%%|*}"]=1
  done <"$manifest"
  ok "release-workflows.txt names $((${#in_manifest[@]})) fan-out workflow(s)"
else
  bad "release-workflows.txt is missing"
fi

has_blind_create() {
  local file="$1"
  if grep -vE '^[[:space:]]*#' "$file" | grep -E 'gh release create' | grep -qE "$shared_tag_re"; then
    return 0
  fi
  if grep -vE '^[[:space:]]*#' "$file" | grep -q 'softprops/action-gh-release'; then
    return 0
  fi
  return 1
}

has_polling_wait() {
  # Only a poll for the *shared* tag counts: mac-release.yml also does a
  # get-or-create for the fixed `memory-appcast` release, which has a single
  # writer and cannot race.
  grep -vE '^[[:space:]]*#' "$1" | grep -E 'gh release view' | grep -qE "$shared_tag_re"
}

calls_helper() {
  grep -q 'ensure-release\.sh' "$1"
}

# A writer needs migration when it creates the shared object blindly or polls
# for it to appear (both are races: the poll can time out after 15 minutes, the
# create can lose with `already_exists`).
needs_migration() {
  has_blind_create "$1" || has_polling_wait "$1"
}

for writer in "${!in_manifest[@]}"; do
  file="$workflows/$writer"
  if [[ ! -f $file ]]; then
    bad "release-workflows.txt names a missing workflow: $writer"
    continue
  fi
  if needs_migration "$file"; then
    if [[ -n ${baselined[$writer]:-} ]]; then
      ok "$writer still creates-or-polls for the shared release (baselined: needs workflows: write)"
    else
      bad "$writer must call ensure-release.sh instead of blind-creating the shared release"
    fi
  elif calls_helper "$file"; then
    if [[ -n ${baselined[$writer]:-} ]]; then
      bad "$writer uses ensure-release.sh but is still in release-object-writers.baseline; delete the stale entry"
    else
      ok "$writer creates/finds the shared release through ensure-release.sh"
    fi
  else
    ok "$writer does not create the shared release object (it only attaches assets)"
  fi
done

for writer in "${!baselined[@]}"; do
  if [[ -z ${in_manifest[$writer]:-} ]]; then
    bad "release-object-writers.baseline names $writer, which is not a fan-out workflow; delete the stale entry"
    continue
  fi
  if [[ -f $workflows/$writer ]] && ! needs_migration "$workflows/$writer"; then
    bad "release-object-writers.baseline entry for $writer is stale; delete it"
  fi
done

# Issue item 3: once cli-release.yml is migrated, the CLI asset upload has to be
# its own step, so a create that loses the race cannot also drop the binaries.
# While it is still baselined the workflow cannot be edited, so this assertion
# only applies after the migration lands.
if calls_helper "$workflows/cli-release.yml"; then
  if grep -q -- '- name: Upload CLI assets' "$workflows/cli-release.yml" &&
    grep -qF 'gh release upload "${GITHUB_REF_NAME}" release-artifacts/* --clobber' \
      "$workflows/cli-release.yml"; then
    ok "cli-release.yml uploads the CLI assets in their own step"
  else
    bad "cli-release.yml must upload release-artifacts in a separate step"
  fi
else
  ok "cli-release.yml upload step check deferred while the file is baselined"
fi

# The verify step is the only reason v0.103.0 was noticed at all; keep it,
# migrated or not.
if grep -q 'missing expected asset' "$workflows/cli-release.yml" &&
  grep -q 'Verify CLI release assets' "$workflows/cli-release.yml"; then
  ok "Verify CLI release assets is still in cli-release.yml"
else
  bad "cli-release.yml lost the Verify CLI release assets guard"
fi

echo
if [[ $fail -ne 0 ]]; then
  echo "ensure-release: ${fail} failed, ${pass} passed" >&2
  exit 1
fi
echo "ensure-release: ${pass} passed"

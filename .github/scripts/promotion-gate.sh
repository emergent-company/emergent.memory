#!/usr/bin/env bash
# The `promotion` gate is only a gate if it refuses to pass before it has proved
# anything (#1815).
#
# `.github/workflows/promotion.yml` skips every suite job on a draft PR
# (`if: ... !github.event.pull_request.draft`) and its aggregating `promotion`
# job ran with `if: always()` and failed only on `failure`/`cancelled`. A skipped
# suite therefore passed the gate, so on a DRAFT dev -> main PR the required
# `promotion` context went green in ~2 s having run nothing. Between `gh pr ready`
# and the `ready_for_review` run registering on the same SHA every required
# context on the head is green, and a merge that reads that rollup lands a
# promotion with no server DB tests, no Playwright, no e2e compose, no SDK and no
# iOS suite -- the "green-looking list that is not proof" failure the merge-gate
# docs warn about, produced by the platform itself.
#
# This guard drives the `promotion` job's own shell against a fixture `needs`
# map and a fixture draft flag, and requires the truth table below. It reads the
# workflow rather than a copy of the logic, so a later edit that reopens the hole
# fails here even though the YAML still parses and the run still goes green:
#
#   draft PR, every suite skipped      -> FAIL ("draft: ... not run")
#   ready PR, every suite success      -> pass
#   ready PR, a suite failed           -> FAIL
#   ready PR, a suite cancelled        -> FAIL
#   ready PR, a suite skipped          -> FAIL  (a skip is not proof)
#   draft state unreadable (not bool)  -> FAIL  (fail closed)
#
# The truth table is driven over the workflow's OWN `needs:` list, not a copied
# constant, so a suite added to the promotion job is exercised here; the
# documented set below is a floor -- deleting one of those jobs fails, because a
# promotion that proves less is the defect this guard exists to catch.
#
# The workflow hunk is `.github/scripts/promotion-gate.patch`. It cannot be
# pushed from a coding-agent lane: the GitHub App installation token has no
# `workflows` permission, so any push touching `.github/workflows/**` is refused
# by the remote. The site is therefore listed in the baseline
# `promotion-gate.baseline` -- a TODO handed to someone with `workflows: write`,
# tracked in #1900. It is NOT an exemption and must never read as a pass:
#
#   exit 0  the workflow is honest
#   exit 1  a contract violation (not baselined): the workflow is fail-open
#   exit 2  a shape this guard cannot drive -- a guard update, never a pass
#   exit 3  the defect is baselined: still broken, fix handed off. Non-zero on
#           purpose, so a caller cannot print PASSED for it. `scripts/preflight`
#           treats 3 as a visible WARN/TODO and keeps it out of its OK summary.
#
# The change that applies the patch deletes the baseline entry (and the patch) in
# the same commit, and this guard fails on a stale entry.
#
# Shape is strict on purpose: the `promotion` job must have exactly one step with
# one literal `run: |` block, and its env inputs must be `NEEDS` (`toJson(needs)`)
# and, once fixed, `PR_DRAFT` (`github.event.pull_request.draft || false`). The
# draft expression must be exactly that -- a negated or composite expression is
# not "reads the draft flag". A shape this reader cannot drive is a hard failure
# (exit 2) telling the author to update the guard.
#
# Usage:
#   promotion-gate.sh
#   PROMOTION_GATE_WORKFLOW=<file> PROMOTION_GATE_BASELINE=<file> promotion-gate.sh
#
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)

workflow=${PROMOTION_GATE_WORKFLOW:-$root/.github/workflows/promotion.yml}
baseline=${PROMOTION_GATE_BASELINE:-$here/promotion-gate.baseline}

# The documented promotion contract: every suite a `dev -> main` promotion must
# prove. The guard drives the workflow's own `needs:` (so a newly added suite is
# covered), and requires each of these is still present (so deleting one is a
# deliberate contract change, not a silent reduction in proof).
expected_suites=(server web-ui cli connector ios ios-test python-sdk server-sdk e2e)

# The list can only shrink. Adding a second baselined workflow must be a change
# to this guard, not a one-line append to a data file (#1815 review).
baseline_max=1

hard_fail() {
  printf 'FAIL [promotion-gate]: %s\n' "$1" >&2
  printf '  This guard drives the promotion job'"'"'s own run block; a shape it cannot read is a guard update, not a pass.\n' >&2
  exit 2
}

for cmd in jq python3; do
  command -v "$cmd" >/dev/null 2>&1 || hard_fail "$cmd is required to drive the promotion gate"
done

[ -f "$workflow" ] || hard_fail "$workflow is missing -- this guard needs the repository checkout"

# The workflow's `rel` path selects its baseline entry. Tests pass fixtures
# outside the tree; those are baselined by their absolute path.
case "$workflow" in
  "$root"/*) rel=${workflow#"$root"/} ;;
  *) rel=$workflow ;;
esac

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

if ! extract_err=$(python3 - "$workflow" "$tmp" 2>&1 <<'PY'
import pathlib
import re
import sys

workflow = pathlib.Path(sys.argv[1])
out = pathlib.Path(sys.argv[2])
lines = workflow.read_text(encoding="utf-8").splitlines()


def indent(line):
    return len(line) - len(line.lstrip(" "))


# Index the top-level `jobs:` block into {job name: body lines}. Scanning from
# `jobs:` keeps `on:`'s nested keys from being read as jobs.
try:
    jobs_at = lines.index("jobs:")
except ValueError:
    sys.exit("no top-level `jobs:` section")

jobs = {}
current = None
for line in lines[jobs_at + 1:]:
    if line.strip() == "":
        continue
    if indent(line) == 0:
        break
    m = re.match(r"^  ([A-Za-z0-9_.-]+):\s*$", line)
    if m:
        current = m.group(1)
        jobs[current] = []
    elif current is not None:
        jobs[current].append(line)

if "promotion" not in jobs:
    sys.exit("no `promotion:` job at two-space indent")
body = jobs["promotion"]

steps = None
for i, line in enumerate(body):
    if re.match(r"^    steps:\s*$", line):
        steps = i
        break
if steps is None:
    sys.exit("jobs.promotion.steps not found")

step_lines = body[steps + 1:]
items = [i for i, line in enumerate(step_lines) if re.match(r"^      - ", line)]
if len(items) != 1:
    sys.exit(
        "expected exactly one step under jobs.promotion.steps, found "
        f"{len(items)}"
    )
if not re.match(r"^      - name: ", step_lines[items[0]]):
    sys.exit("the promotion job's single step does not start with '- name: '")
step = step_lines[items[0]:]
for line in step:
    if line.strip() and indent(line) < 6:
        sys.exit(f"a line of the promotion step is indented outside the step: {line!r}")

run_at = None
for i, line in enumerate(step):
    if re.match(r"^        run: ", line):
        run_at = i
        break
if run_at is None:
    sys.exit("the promotion step has no `run:` key")
if step[run_at] != "        run: |":
    sys.exit(f"the promotion step's run is not a literal block scalar: {step[run_at]!r}")

run = []
body_indent = None
for line in step[run_at + 1:]:
    if line.strip() == "":
        run.append("")
        continue
    cur = indent(line)
    if cur <= 8:
        break
    if body_indent is None:
        body_indent = cur
    if cur < body_indent:
        break
    run.append(line[body_indent:])
while run and run[-1] == "":
    run.pop()
if not run:
    sys.exit("the promotion step's run block is empty")

env = []
for i, line in enumerate(step):
    if line != "        env:":
        continue
    for entry in step[i + 1:]:
        if entry.strip() == "" or entry.lstrip().startswith("#"):
            continue
        if indent(entry) <= 8:
            break
        m = re.match(r"^ +([A-Za-z_][A-Za-z0-9_]*): (.+)$", entry)
        if not m:
            sys.exit(f"unparsed env line: {entry!r}")
        value = m.group(2).strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "'\"":
            value = value[1:-1]
        env.append((m.group(1), value))
    break

# The draft flag must be the exact expression that is `false` on
# `workflow_dispatch` (where `pull_request` is empty). A negated or composite
# expression is not the guard's draft read, so reject it rather than accept it
# on a substring match.
draft_expr = re.compile(
    r"^\$\{\{\s*github\.event\.pull_request\.draft\s*\|\|\s*false\s*\}\}$"
)
roles = []
seen = set()
for key, value in env:
    if key in seen:
        sys.exit(f"env input {key} is declared twice")
    seen.add(key)
    if key not in ("NEEDS", "PR_DRAFT"):
        sys.exit(f"env input {key} is not one this guard can drive (NEEDS, PR_DRAFT)")
    if re.match(r"^\$\{\{\s*toJson\(\s*needs\s*\)\s*\}\}$", value, re.IGNORECASE):
        roles.append((key, "needs"))
    elif key == "PR_DRAFT":
        if not draft_expr.match(value):
            sys.exit(
                f"PR_DRAFT={value} is not the exact draft read "
                "'${{ github.event.pull_request.draft || false }}'; a negated or "
                "composite expression is not the draft flag this gate must fail on"
            )
        roles.append((key, "draft"))
    else:
        sys.exit(f"env input {key}={value} is an expression this guard cannot resolve")

# The `skipped -> fail` rule must not turn a legitimately skipped suite into a
# failed promotion. Every needed suite job must be gated only by the documented
# draft condition (absent means it always runs). A job this guard cannot reason
# about is a guard update, not a silent assumption.
expected_condition = "github.event_name != 'pull_request' || !github.event.pull_request.draft"


def normalise(value):
    m = re.match(r"^\$\{\{(.*)\}\}$", value)
    expr = m.group(1) if m else value
    return " ".join(expr.split())


needs = []
needs_at = None
for i, line in enumerate(body):
    if re.match(r"^    needs:", line):
        needs_at = i
        break
if needs_at is None:
    sys.exit("jobs.promotion.needs not found")
raw = re.sub(r"^    needs:\s*", "", body[needs_at]).strip()
if raw:
    if not (raw.startswith("[") and raw.endswith("]")):
        sys.exit(f"jobs.promotion.needs is not an inline list: {raw!r}")
    inner = raw[1:-1].strip()
    if inner:
        needs = [n.strip().strip("'\"") for n in inner.split(",")]
else:
    for entry in body[needs_at + 1:]:
        if entry.strip() == "":
            continue
        if indent(entry) <= 4:
            break
        m = re.match(r"^      - (.+)$", entry)
        if not m:
            sys.exit(f"unparsed needs entry: {entry!r}")
        needs.append(m.group(1).strip().strip("'\""))
if not needs or any(not n for n in needs):
    sys.exit("jobs.promotion.needs is empty or carries an empty entry")

for name in needs:
    if name not in jobs:
        # Fixtures need not define the jobs they name; a real workflow does.
        continue
    condition = None
    for line in jobs[name]:
        m = re.match(r"^    if:\s*(.*)$", line)
        if m:
            condition = m.group(1).strip()
            break
    if condition is None:
        continue
    if normalise(condition) != expected_condition:
        sys.exit(
            f"needed job {name!r} has an if: this guard cannot reason about "
            f"({condition!r}); the `skipped -> fail` rule would fail a promotion "
            "that legitimately skipped it. Update promotion-gate.sh."
        )

(out / "run.sh").write_text("\n".join(run) + "\n", encoding="utf-8")
(out / "env").write_text("".join(f"{k}\t{r}\n" for k, r in roles), encoding="utf-8")
(out / "needs").write_text("".join(f"{n}\n" for n in needs), encoding="utf-8")
PY
); then
  hard_fail "cannot read the promotion gate from $rel: $extract_err"
fi

needs_role=$(awk -F'\t' '$1 == "NEEDS" { print $2 }' "$tmp/env")
draft_role=$(awk -F'\t' '$1 == "PR_DRAFT" { print $2 }' "$tmp/env")

[ "$needs_role" = needs ] ||
  hard_fail "NEEDS must be \${{ toJson(needs) }} so the guard can drive the real needs map"

# Drive the workflow's own `needs:`. A suite added to the job is covered; the
# documented set is a floor, so deleting one fails closed instead of quietly
# shrinking what a promotion proves.
suites=()
while IFS= read -r name; do
  [ -n "$name" ] && suites+=("$name")
done <"$tmp/needs"
[ "${#suites[@]}" -gt 0 ] || hard_fail "the promotion job's needs: is empty"

missing=()
for want in "${expected_suites[@]}"; do
  found=0
  for have in "${suites[@]}"; do
    if [ "$have" = "$want" ]; then found=1; break; fi
  done
  [ "$found" -eq 1 ] || missing+=("$want")
done
if [ "${#missing[@]}" -gt 0 ]; then
  hard_fail "the promotion job no longer needs: ${missing[*]}; a promotion would prove less than the documented contract. Restore the suite job(s), or change expected_suites in this guard deliberately"
fi

# A baseline entry can only cover a site that is still broken; adding one is a
# reviewed change to this guard, never a one-line append. The list only shrinks.
if [ -f "$baseline" ]; then
  baseline_count=$(sed -e 's/#.*//' -e 's/[[:space:]]*$//' "$baseline" | grep -c . || true)
  if [ "$baseline_count" -gt "$baseline_max" ]; then
    hard_fail "promotion-gate.baseline lists $baseline_count sites but at most $baseline_max is allowed; the list only shrinks -- do not baseline a second workflow"
  fi
fi

problems=()

# Static half: the gate has to see the draft flag at all. Without it a draft's
# skipped suites are indistinguishable from a run that proved them.
if [ "$draft_role" != draft ]; then
  problems+=("the gate never reads \${{ github.event.pull_request.draft }}, so a draft PR whose every suite was skipped is indistinguishable from a run that proved them (#1815)")
fi

# Behavioural half: drive the real run block over the truth table.
names=$(printf '%s\n' "${suites[@]}" | jq -R . | jq -sc .)
all_success=$(jq -cn --argjson names "$names" '$names | map({(.): {result: "success"}}) | add')
all_skipped=$(jq -cn --argjson names "$names" '$names | map({(.): {result: "skipped"}}) | add')
with_result() { # <suite> <result> -> a needs map with one suite overridden
  jq -cn --argjson base "$all_success" --arg k "$1" --arg v "$2" \
    '$base | .[$k] = {result: $v}'
}

drive() { # <label> <needs> <draft> <pass|fail> [<must-contain>]
  local label=$1 needs=$2 draft=$3 want=$4 must=${5-} status out
  set +e
  NEEDS=$needs PR_DRAFT=$draft bash "$tmp/run.sh" >"$tmp/case.out" 2>&1
  status=$?
  set -e
  out=$(tr '\n' ' ' <"$tmp/case.out" | cut -c1-200)
  if [ "$want" = pass ]; then
    if [ "$status" -ne 0 ]; then
      problems+=("$label: the gate failed (exit $status) on a run every suite passed: $out")
    fi
    return
  fi
  if [ "$status" -eq 0 ]; then
    problems+=("$label: the gate passed a run that proves nothing (#1815)")
    return
  fi
  if [ -n "$must" ] && ! grep -q -- "$must" "$tmp/case.out"; then
    problems+=("$label: the gate failed but never says '$must' (a red check a reviewer cannot act on): $out")
  fi
}

drive "draft PR, every suite skipped" "$all_skipped" true fail draft
drive "ready PR, every suite passed" "$all_success" false pass
drive "ready PR, server failed" "$(with_result server failure)" false fail
drive "ready PR, e2e cancelled" "$(with_result e2e cancelled)" false fail
drive "ready PR, web-ui skipped" "$(with_result web-ui skipped)" false fail
drive "draft state unreadable" "$all_success" "" fail "draft state"

is_baselined() {
  [ -f "$baseline" ] || return 1
  sed -e 's/#.*//' -e 's/[[:space:]]*$//' "$baseline" | grep -qxF "$1"
}

if [ "${#problems[@]}" -gt 0 ]; then
  if is_baselined "$rel"; then
    # Non-zero and never "ok": the workflow is still fail-open, so a caller must
    # not be able to print PASSED or count this as a satisfied gate (the #1815
    # review: a TODO buried in a green log is a lie by the platform).
    printf 'TODO [promotion-gate]: %s is baselined, NOT satisfied -- the required promotion gate is still fail-open (#1815, tracked in #1900):\n' "$rel" >&2
    printf '  - %s\n' "${problems[@]}" >&2
    printf '  Applying the fix needs a token with workflows: write. Apply .github/scripts/promotion-gate.patch, then delete the entry in promotion-gate.baseline and the patch itself in one commit (#1900).\n' >&2
    exit 3
  fi
  printf 'FAIL [promotion-gate]: %s is not an honest gate (#1815):\n' "$rel" >&2
  printf '  - %s\n' "${problems[@]}" >&2
  printf '  The fix is .github/scripts/promotion-gate.patch; see .github/scripts/promotion-gate.baseline and issue #1900.\n' >&2
  exit 1
fi

if is_baselined "$rel"; then
  printf 'FAIL [promotion-gate]: %s now satisfies the gate contract but is still listed in promotion-gate.baseline -- delete its entry (and promotion-gate.patch) in the same PR; the list only shrinks\n' "$rel" >&2
  exit 1
fi

printf 'ok [promotion-gate]: %s refuses a draft and fails on any suite that did not pass\n' "$rel"

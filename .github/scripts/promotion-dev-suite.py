#!/usr/bin/env python3
"""Both halves of #1902, as a static gate over the workflow tree.

#1902 measured one promotion window: eight failures, four root causes, four fix
PRs -- all for code that was green on `dev` and green on every feature PR.
`promotion.yml` runs the heavy suites (server DB, Playwright, iOS simulator,
e2e, SDKs) only on a `dev -> main` PR, so a test that cannot pass merges to
`dev` and waits for the cut. It also found a second-order problem: `web-ui.yml`
ran every suite with `continue-on-error: true` and took the verdict from a final
`Report` step, so a failed suite's step listed as `success` and the red appeared
only in the aggregate's summary line.

This guard holds the two halves of the acceptance:

  (a) A `dev` head's promotion-only suites are executed BEFORE the first
      `dev -> main` PR is opened for it. The mechanism is a scheduled dry run:
      `.github/workflows/promotion-dry-run.yml` dispatches `promotion.yml` at
      ref `dev` (a `schedule:` on `promotion.yml` itself would run the default
      branch, and the called workflows check out the caller's ref, so it would
      re-test `main`). The guard requires the trigger, the cron, `actions:
      write`, and a dispatch that names `promotion.yml` at ref `dev`.

  (b) A failing softened step cannot present as `success` in the job's step
      list. The fix removes `continue-on-error` from the `web-ui` job and gates
      every step after `Build` on `steps.build.outcome == 'success'`, so a
      failing step is red in the step list while its siblings still run. The
      guard requires zero `continue-on-error` steps, and that no step after
      `Build` relies on the implicit `success()` (or names `success()` /
      `failure()` in its `if:`), which is what would skip the rest of the
      suites behind the first failure.

The workflow hunk cannot be pushed from a coding-agent lane: the GitHub App
installation token has no `workflows` permission, so any push touching
`.github/workflows/**` is refused by the remote (the same constraint
`promotion-gate.baseline` and the other lane-proof guards in
`scripts/preflight/all.sh` record). The hunk is therefore
`.github/scripts/promotion-dev-suite.patch`, and the two sites it fixes are
listed in `promotion-dev-suite.baseline`. That is a TODO, NOT an exemption, and
must never read as a pass:

  exit 0  both halves of #1902 are satisfied
  exit 1  a contract violation: #1902 is still open, or a fixed site is still
          baselined (a stale entry -- the list only shrinks)
  exit 2  a shape this guard cannot drive -- a guard update, never a pass
  exit 3  the defect is baselined: still broken, fix handed off. Non-zero on
          purpose, so a caller cannot print PASSED for it. `scripts/preflight`
          treats 3 as a visible WARN/TODO and keeps it out of its OK summary.

The change that applies the patch deletes both baseline entries (and the patch)
in the same commit; this guard fails on a stale entry.

Usage:
  promotion-dev-suite.py
  promotion-dev-suite.py --root <tree> --baseline <file>
"""

import pathlib
import re
import sys

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent

DRY_RUN = ".github/workflows/promotion-dry-run.yml"
WEB_UI = ".github/workflows/web-ui.yml"
PROMOTION = ".github/workflows/promotion.yml"
SITES = [DRY_RUN, WEB_UI]

# The list can only shrink. A third baselined workflow is a change to this
# guard, not a one-line append to a data file.
BASELINE_MAX = 2


def parse_args(argv):
    root = ROOT
    baseline = HERE / "promotion-dev-suite.baseline"
    i = 0
    while i < len(argv):
        arg = argv[i]
        if arg == "--root" and i + 1 < len(argv):
            root = pathlib.Path(argv[i + 1]).resolve()
            i += 2
        elif arg == "--baseline" and i + 1 < len(argv):
            baseline = pathlib.Path(argv[i + 1])
            i += 2
        else:
            sys.exit(f"unexpected argument: {arg}")
    return root, baseline


def indent(line):
    return len(line) - len(line.lstrip(" "))


def without_comments(text):
    """Drop comment-only lines, so a commented-out `schedule:` cannot pass."""
    return [line for line in text.splitlines() if not line.lstrip().startswith("#")]


def job_body(lines, name):
    """The lines of job `name`, excluding its `  name:` key line."""
    try:
        jobs_at = lines.index("jobs:")
    except ValueError:
        return None
    body = []
    current = None
    for line in lines[jobs_at + 1:]:
        if line.strip() == "":
            continue
        if indent(line) == 0:
            break
        m = re.match(r"^  ([A-Za-z0-9_.-]+):\s*$", line)
        if m:
            current = m.group(1)
            continue
        if current == name:
            body.append(line)
    return body


def step_blocks(body):
    """Step blocks of a job body (list items at indent 6)."""
    out = []
    current = None
    for line in body:
        if re.match(r"^      - ", line):
            if current:
                out.append(current)
            current = [line]
        elif current is not None:
            current.append(line)
    if current:
        out.append(current)
    return out


def step_name(block):
    m = re.match(r"^      - (?:name|uses):\s*(.+?)\s*$", block[0])
    return m.group(1) if m else "<unnamed step>"


def on_block(lines):
    """(nested keys, body) of the top-level `on:` block, or (None, [])."""
    try:
        i = lines.index("on:")
    except ValueError:
        return None, []
    keys = []
    body = []
    for line in lines[i + 1:]:
        if line.strip() == "":
            continue
        if indent(line) == 0:
            break
        if indent(line) == 2:
            m = re.match(r"^  ([A-Za-z0-9_.-]+):\s*$", line)
            if m:
                keys.append(m.group(1))
        body.append(line)
    return keys, body


def run_blocks(lines):
    """Every `run:` payload: block scalars joined, inline scalars as-is."""
    blocks = []
    i = 0
    while i < len(lines):
        line = lines[i]
        m = re.match(r"^(\s*)run:\s*[|>][-+]?\s*$", line)
        if m:
            base = len(m.group(1))
            buf = []
            j = i + 1
            while j < len(lines):
                body = lines[j]
                if body.strip() == "":
                    buf.append("")
                    j += 1
                    continue
                if indent(body) <= base:
                    break
                buf.append(body.strip())
                j += 1
            blocks.append("\n".join(buf))
            i = j
            continue
        inline = re.match(r"^\s*run:\s*(\S.*)$", line)
        if inline:
            blocks.append(inline.group(1))
        i += 1
    return blocks


def check_dry_run(root):
    """Problems with the scheduled dev dry run, and unreadable-shape errors."""
    problems = []
    shape = []
    path = root / DRY_RUN
    if not path.exists():
        return [
            f"{DRY_RUN} does not exist, so no promotion-only suite ever runs on "
            "a `dev` head before the `dev -> main` PR (#1902)"
        ], shape

    lines = without_comments(path.read_text(encoding="utf-8"))
    keys, body = on_block(lines)
    if keys is None:
        shape.append(f"{DRY_RUN}: no top-level `on:` block")
        return problems, shape
    if "schedule" not in keys:
        problems.append(
            f"{DRY_RUN}: no `schedule:` trigger -- a dry run has to happen "
            "without a human, or `dev` heads still wait for the cut (#1902)"
        )
    if "workflow_dispatch" not in keys:
        problems.append(
            f"{DRY_RUN}: no `workflow_dispatch:` trigger -- the on-demand dry "
            "run before opening a promotion PR would be impossible"
        )
    if "schedule" in keys:
        try:
            schedule_at = body.index("  schedule:")
        except ValueError:
            schedule_at = None
        crons = []
        if schedule_at is not None:
            for line in body[schedule_at + 1:]:
                if line.strip() == "":
                    continue
                if indent(line) <= 2:
                    break
                if re.match(r"^\s*-\s*cron:\s*\S+", line):
                    crons.append(line)
        if not crons:
            problems.append(f"{DRY_RUN}: the `schedule:` block has no `cron:` entry")

    if not re.search(r"^\s*actions:\s*write\s*$", "\n".join(lines), re.MULTILINE):
        problems.append(
            f"{DRY_RUN}: no `actions: write` permission -- `gh workflow run` "
            "cannot dispatch the promotion suite with a read-only token"
        )
    if not re.search(r"^\s*GH_TOKEN:", "\n".join(lines), re.MULTILINE):
        problems.append(
            f"{DRY_RUN}: no `GH_TOKEN:` for the dispatch step -- `gh` would fall "
            "back to an unauthenticated call"
        )

    blocks = run_blocks(lines)
    if not blocks:
        shape.append(f"{DRY_RUN}: no `run:` block to read")
        return problems, shape

    dispatched = False
    for block in blocks:
        if not re.search(r"\bgh\s+workflow\s+run\b", block):
            continue
        if not re.search(r"promotion\.yml", block):
            continue
        if not re.search(r"--ref\s+[\"']?(?:refs/heads/)?dev[\"']?(?:\s|$)", block, re.MULTILINE):
            continue
        dispatched = True
        break
    if not dispatched:
        problems.append(
            f"{DRY_RUN}: no `gh workflow run promotion.yml --ref dev` -- a "
            "dispatch at any other ref re-tests `main`, not the `dev` head that "
            "will be promoted (#1902)"
        )

    promotion = root / PROMOTION
    if not promotion.exists():
        shape.append(f"{PROMOTION} is missing -- the dry run has no workflow to dispatch")
    else:
        promo_keys, _ = on_block(without_comments(promotion.read_text(encoding="utf-8")))
        if promo_keys is None:
            shape.append(f"{PROMOTION}: no top-level `on:` block")
        elif "workflow_dispatch" not in promo_keys:
            problems.append(
                f"{PROMOTION}: does not accept `workflow_dispatch`, so the dry "
                "run's dispatch would be rejected (HTTP 422)"
            )
    return problems, shape


def check_web_ui(root):
    """Problems with the softened-step visibility, and unreadable-shape errors."""
    problems = []
    shape = []
    path = root / WEB_UI
    if not path.exists():
        return [
            f"{WEB_UI} does not exist, so the step-list visibility of a failing "
            "suite cannot be checked (#1902)"
        ], shape

    lines = without_comments(path.read_text(encoding="utf-8"))
    body = job_body(lines, "web-ui")
    if body is None:
        shape.append(f"{WEB_UI}: no `web-ui` job")
        return problems, shape
    blocks = step_blocks(body)
    if not blocks:
        shape.append(f"{WEB_UI}: the `web-ui` job has no steps")
        return problems, shape

    build_at = None
    for i, block in enumerate(blocks):
        if step_name(block) == "Build":
            build_at = i
            break
    if build_at is None:
        shape.append(f"{WEB_UI}: the `web-ui` job has no `Build` step to gate the suites on")
        return problems, shape

    softened = set()
    for block in blocks:
        for line in block:
            if re.match(r"^\s*continue-on-error:", line):
                name = step_name(block)
                softened.add(name)
                problems.append(
                    f"{WEB_UI}: step '{name}' sets `continue-on-error` -- a "
                    "failed suite then lists as `success` in the job's step "
                    "list (#1902)"
                )
                break

    for block in blocks[build_at + 1:]:
        name = step_name(block)
        if name in softened:
            # The same step's `if:` is part of the same fix; one finding is
            # enough, not two rows for one defect.
            continue
        condition = None
        for line in block:
            m = re.match(r"^\s*if:\s*(.+?)\s*$", line)
            if m:
                condition = m.group(1)
                break
        if condition is None:
            problems.append(
                f"{WEB_UI}: step '{name}' after Build has no `if:` and would be "
                "skipped after a failing sibling, hiding its suite behind the "
                "first red (#1902)"
            )
            continue
        if re.search(r"(?<![\w.])(?:success|failure)\(\)", condition):
            problems.append(
                f"{WEB_UI}: step '{name}' after Build gates on `{condition}`, "
                "which depends on an earlier step's conclusion and would skip "
                "the rest of the suites behind the first failure (#1902)"
            )

    if not any(step_name(block) == "Report" for block in blocks):
        problems.append(
            f"{WEB_UI}: no `Report` step -- the single annotation naming every "
            "failing suite (and failing on a suite that never ran) is gone"
        )
    return problems, shape


def read_baseline(path):
    if not path.exists():
        return []
    entries = []
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.split("#", 1)[0].strip()
        if line:
            entries.append(line)
    return entries


def main(argv):
    root, baseline_path = parse_args(argv)

    if not (root / ".github" / "workflows").is_dir():
        print(f"FAIL [promotion-dev-suite]: {root}/.github/workflows is missing -- "
              "this guard needs the repository checkout", file=sys.stderr)
        return 2

    baseline = read_baseline(baseline_path)
    if len(baseline) > BASELINE_MAX:
        print(
            f"FAIL [promotion-dev-suite]: {baseline_path} lists {len(baseline)} sites "
            f"but at most {BASELINE_MAX} is allowed; the list only shrinks -- do "
            "not baseline another workflow (#1902 review)",
            file=sys.stderr,
        )
        return 2
    unknown = [entry for entry in baseline if entry not in SITES]
    if unknown:
        print(
            "FAIL [promotion-dev-suite]: the baseline names site(s) this guard "
            f"does not check: {', '.join(unknown)}. A shape this guard cannot "
            "drive is a guard update, never a waiver.",
            file=sys.stderr,
        )
        return 2

    problems = {}
    shape_errors = []
    for site, check in ((DRY_RUN, check_dry_run), (WEB_UI, check_web_ui)):
        site_problems, site_shape = check(root)
        if site_shape:
            shape_errors.extend(site_shape)
        if site_problems:
            problems[site] = site_problems

    if shape_errors:
        print("FAIL [promotion-dev-suite]: a shape this guard cannot drive:", file=sys.stderr)
        for message in shape_errors:
            print(f"  - {message}", file=sys.stderr)
        print(
            "  Update .github/scripts/promotion-dev-suite.py to read the new "
            "shape; a guard that cannot read the workflow must not pass.",
            file=sys.stderr,
        )
        return 2

    fixed_but_baselined = [site for site in baseline if site not in problems]
    unbaselined = [site for site in problems if site not in baseline]

    if unbaselined:
        print(
            "FAIL [promotion-dev-suite]: the acceptance of #1902 is not met:",
            file=sys.stderr,
        )
        for site in unbaselined:
            for message in problems[site]:
                print(f"  - {message}", file=sys.stderr)
        print(
            "  The fix is .github/scripts/promotion-dev-suite.patch; see "
            ".github/scripts/promotion-dev-suite.baseline.",
            file=sys.stderr,
        )
        return 1

    if fixed_but_baselined:
        for site in fixed_but_baselined:
            print(
                f"FAIL [promotion-dev-suite]: {site} now satisfies its half of "
                "#1902 but is still listed in promotion-dev-suite.baseline -- "
                "delete its entry (and the patch, once both sites are applied) "
                "in the same commit; the list only shrinks.",
                file=sys.stderr,
            )
        return 1

    if problems:
        print(
            "TODO [promotion-dev-suite]: #1902 is baselined, NOT satisfied -- the "
            "promotion-only suites still run only at the cut:",
            file=sys.stderr,
        )
        for site in problems:
            print(f"  {site}:", file=sys.stderr)
            for message in problems[site]:
                print(f"  - {message}", file=sys.stderr)
        print(
            "  Applying the fix needs a token with workflows: write. Apply "
            ".github/scripts/promotion-dev-suite.patch, then delete both entries "
            "in promotion-dev-suite.baseline and the patch itself in one commit.",
            file=sys.stderr,
        )
        return 3

    print(
        "ok [promotion-dev-suite]: the promotion suites are dispatched on `dev` "
        "before the cut, and no failing suite can list as `success`"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

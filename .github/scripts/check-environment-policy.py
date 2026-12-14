#!/usr/bin/env python3
"""Verify the deployment branch policy of the environments that hold signing and
App credentials.

Why: an environment secret is only kept from agent-pushed refs by the
environment's *deployment branch policy*. `check-secret-environments.py` keeps
the tree half -- a job that reads one of those secrets must declare the owning
environment -- but the platform half is a repository setting, not a file: if the
policy is unset (`deployment_branch_policy: null`), *every* branch whose workflow
declares the environment can read its secrets, so the `environment:` line buys
nothing (#2062). A `workflow_dispatch` of `ios-release.yml` at `--ref dev` was
admitted that way.

Intended policies:

  signing       branch `main`, branch `dev`, tag `v*`
  dev-dispatch  branch `dev`

`dev` is deliberate: it is the integration branch that feature PRs merge into,
and an internal TestFlight build has to be cut from it (#2065). Arbitrary feature
branches are still refused. That is only true while `dev` itself is protected
and cannot be pushed by a contributor, which is a repository setting, so `--live`
reads `GET /repos/{owner}/{repo}/branches/dev/protection` and reports it as a
finding when protection is absent or still allows direct pushes.

`protected_branches: true` is not an alternative spelling of the policy: GitHub
ORs the two settings, so it admits *every* protected branch in addition to the
custom list. A newly protected `release/*` branch would gain access to the
signing material, so `protected_branches: true` is always a finding, even when
the custom list names exactly the deploying refs.

`--self-test` checks the judgement against fixtures and needs no credentials.
`--live` asks the GitHub API and needs a credential that can read environment
settings and branch protection (a repository admin token; `GITHUB_TOKEN` cannot,
it has no `Environments` permission). `scripts/preflight/all.sh` runs the
self-test in the required `ci` job; the live half is a maintainer runbook step,
because failing every PR when the CI token is refused would make the gate noise.

`--tree` keeps the workflow comments honest. `ios-release.yml`, `mac-release.yml`
and `mac-dev.yml` each state the policy in a comment, and those comments claimed
the old `main`/`v*` policy the API was not enforcing. Comment lines are joined
before matching, so a note wrapped over several comment lines still counts, but
the stale claim must be gone: a file that carries both the note and the old
`admits only` sentence is a finding. This lane's GitHub App token has no
`workflows` permission, so the comment hunk ships as
`signing-environment-policy.patch` for a credential that can push
`.github/workflows/**`; `--tree` reports that hand-off as PENDING (exit 3), never
as a pass, and fails once the workflow no longer matches the patch.

Because a credential that cannot push `.github/workflows/**` can still push
`.github/scripts/**`, both the patch and this guard on an untrusted branch are
untrusted input to the credentialed lane that applies them. Both `--tree` and
`--apply` validate the patch before honouring it: it must touch only the three
signing workflows, every changed line must be a comment line, and the result
must carry the policy note with the stale claim gone. A patch with any other
hunk is rejected (exit 1, never PENDING). `--apply` is the executable half of
the hand-off: it validates, installs the comment change, and deletes the patch,
leaving only the commit and push. In the `workflows: write` lane, run the guard
extracted from the protected `main` branch, never the branch-controlled copy:

  git show origin/main:.github/scripts/check-environment-policy.py \
    > /tmp/check-environment-policy.py
  python3 /tmp/check-environment-policy.py --apply --root .

  GH_TOKEN=<admin-token> python3 .github/scripts/check-environment-policy.py \
      --live --repo emergent-company/emergent.memory

Exit codes (--live):
  0  every environment matches its intended policy and `dev` is protected
  1  a policy is unset, narrower/wider than intended, an environment is absent,
     or `dev` is unprotected / still allows direct pushes
  2  the policy could not be read (missing gh/token, 403, network); NOT a pass

Exit codes (--tree):
  0  the signing workflows carry the policy note and no patch is left behind
  1  a workflow comment drifted, the pending patch no longer applies, or the
     patch changes anything other than comment lines in the signing workflows
  3  PENDING hand-off: the comment still claims the old policy and the shipped
     patch applies cleanly and changes only comments -- NOT a pass

Exit codes (--apply):
  0  the validated patch was applied to the signing workflows and removed
  1  the patch is absent, invalid, or changes anything other than comments

Usage:
  check-environment-policy.py --self-test
  check-environment-policy.py --live [--repo OWNER/NAME]
  check-environment-policy.py --tree [--root DIR] [--patch PATH]
  check-environment-policy.py --apply [--root DIR] [--patch PATH]
"""

from __future__ import annotations

import difflib
import json
import os
import shutil
import subprocess
import sys
import tempfile

# environment -> (branch names, tag patterns) that legitimately deploy.
EXPECTED = {
    "signing": ({"main", "dev"}, {"v*"}),
    "dev-dispatch": ({"dev"}, set()),
}

WORKFLOW_DIR = ".github/workflows"
# The workflows that read the `signing` environment. Each comment must state the
# same policy --live enforces.
SIGNING_WORKFLOWS = ("ios-release.yml", "mac-release.yml", "mac-dev.yml")
POLICY_NOTE = "must admit exactly branch `main`, branch `dev` and tag `v*`"
# The sentence the note replaced. A workflow that still states it contradicts the
# policy --live enforces, so tree_check rejects it even when the note is present.
STALE_CLAIM = "admits only `main` and `v*`"
# `signing` admits this branch (#2065); --live verifies it is protected.
DEV_BRANCH = "dev"
DEFAULT_PATCH = ".github/scripts/signing-environment-policy.patch"
SIGNING_PATHS = {f"{WORKFLOW_DIR}/{name}" for name in SIGNING_WORKFLOWS}


class CannotVerify(Exception):
    """The API could not be read; this is not evidence that the policy is right."""


def expected_summary(name):
    branches, tags = EXPECTED[name]
    parts = [f"branch `{b}`" for b in sorted(branches)]
    parts += [f"tag `{t}`" for t in sorted(tags)]
    return ", ".join(parts)


def remediation(name, repo):
    """The exact setting path and API calls that implement the intended policy."""
    branches, tags = EXPECTED[name]
    lines = [
        f"  set it in Settings -> Environments -> {name} -> "
        "Deployment branches and tags,",
        "  or with the API:",
        f"    gh api -X PUT repos/{repo}/environments/{name} \\",
        "      -F 'deployment_branch_policy[protected_branches]=false' \\",
        "      -F 'deployment_branch_policy[custom_branch_policies]=true'",
    ]
    for branch in sorted(branches):
        lines.append(
            f"    gh api -X POST repos/{repo}/environments/{name}"
            f"/deployment-branch-policies -f name={branch} -f type=branch"
        )
    for tag in sorted(tags):
        lines.append(
            f"    gh api -X POST repos/{repo}/environments/{name}"
            f"/deployment-branch-policies -f name={tag} -f type=tag"
        )
    return lines


def findings_for(name, environment, policies, repo="OWNER/REPO"):
    """Return the findings for one environment.

    ``environment`` is the JSON body of
    ``GET /repos/{owner}/{repo}/environments/{name}`` and ``policies`` the
    ``branch_policies`` list from its ``deployment-branch-policies`` endpoint.
    An empty list is right when the environment has no custom policy.
    """
    expected = EXPECTED[name]
    findings = []
    policy = environment.get("deployment_branch_policy")

    if not isinstance(policy, dict) or not policy:
        findings.append(
            f"{name}: deployment_branch_policy is unset, so ANY branch whose "
            "workflow declares this environment can read its secrets; "
            f"intended: {expected_summary(name)}"
        )
        findings.extend(remediation(name, repo))
        return findings

    protected = bool(policy.get("protected_branches"))
    custom = bool(policy.get("custom_branch_policies"))
    if not custom:
        note = (
            "protected branches are admitted, but a tag never is"
            if protected
            else "custom_branch_policies is false"
        )
        findings.append(
            f"{name}: deployment_branch_policy does not name the deploying "
            f"refs ({note}); intended: {expected_summary(name)}"
        )
    elif protected:
        # GitHub ORs the two settings: protected_branches: true admits *every*
        # protected branch on top of the custom list, so an exactly matching
        # custom list is not sufficient. A newly protected release/* branch
        # would silently gain access to the signing material.
        findings.append(
            f"{name}: deployment_branch_policy sets protected_branches: true, "
            "so it admits every protected branch in addition to the custom "
            f"list; intended: {expected_summary(name)}"
        )

    actual = set()
    for entry in policies:
        if not isinstance(entry, dict):
            continue
        kind = entry.get("type")
        value = entry.get("name")
        if kind in ("branch", "tag") and isinstance(value, str) and value:
            actual.add((kind, value))

    expected_branches, expected_tags = expected
    wanted = {("branch", branch) for branch in expected_branches}
    wanted |= {("tag", tag) for tag in expected_tags}
    missing = wanted - actual
    extra = actual - wanted

    for kind, value in sorted(missing):
        findings.append(
            f"{name}: policy does not admit {kind} `{value}`, which legitimately "
            f"deploys; intended: {expected_summary(name)}"
        )
    for kind, value in sorted(extra):
        findings.append(
            f"{name}: policy admits {kind} `{value}`, which does not deploy "
            f"here; intended: {expected_summary(name)}"
        )

    if findings:
        findings.extend(remediation(name, repo))
    return findings


def _comment_text(text):
    """Join a file's comment lines so a note wrapped over lines still matches."""
    comments = []
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("#"):
            comments.append(stripped.lstrip("#").strip())
    return " ".join(comments)


def _resolve_paths(root, patch):
    """Normalize ``root`` and resolve ``patch`` once against it.

    A relative ``--root`` or ``--patch`` must mean the same file for the
    existence check, ``git apply --numstat`` (run with cwd=``root``), ``patch
    -i`` and the removal after a successful apply. Resolving against the
    process cwd in some steps and against ``root`` in others could validate one
    tree and delete a patch from another.
    """
    root = os.path.abspath(root)
    if not patch:
        patch = os.path.join(root, DEFAULT_PATCH)
    elif not os.path.isabs(patch):
        patch = os.path.join(root, patch)
    return root, patch


def _patch_targets(root, patch):
    """Return the paths the patch touches, or ``None`` when it cannot parse."""
    proc = subprocess.run(
        ["git", "apply", "--numstat", "-z", "--", patch],
        cwd=root,
        capture_output=True,
        text=True,
    )
    if proc.returncode != 0:
        return None
    targets = []
    for record in proc.stdout.split("\0"):
        parts = record.split("\t")
        if len(parts) >= 3 and parts[2]:
            targets.append(parts[2])
    return targets


def _changed_lines(orig_lines, cand_lines):
    """Return the removed/added line contents between two files."""
    changed = []
    in_hunk = False
    for line in difflib.unified_diff(orig_lines, cand_lines, lineterm=""):
        if line.startswith("@@"):
            in_hunk = True
            continue
        if not in_hunk:
            continue
        if line.startswith("+") or line.startswith("-"):
            changed.append(line[1:])
    return changed


def _validated_candidates(root, patch):
    """Apply ``patch`` to a scratch copy and return the workflow texts.

    The patch is untrusted input: `.github/scripts/**` is pushable without
    `workflows: write`, so a contributor could append a workflow permission,
    trigger or secret-printing step to the hand-off. Refuse unless it touches
    only the three signing workflows, every changed line is a comment line, and
    the result carries the policy note with the stale claim gone. Raises
    ValueError with the reason on any refusal; nothing in ``root`` is touched.
    """
    root, patch = _resolve_paths(root, patch)
    if not os.path.exists(patch):
        raise ValueError(f"{patch} is absent")
    targets = _patch_targets(root, patch)
    if targets is None:
        raise ValueError(f"{patch} cannot be parsed as a patch")
    if not targets:
        raise ValueError(f"{patch} touches no file")
    outside = sorted({t for t in targets if t not in SIGNING_PATHS})
    if outside:
        raise ValueError(
            f"{patch} touches files other than the signing workflows: "
            f"{', '.join(outside)}"
        )
    scratch = tempfile.mkdtemp()
    try:
        os.makedirs(os.path.join(scratch, WORKFLOW_DIR), exist_ok=True)
        original = {}
        for name in SIGNING_WORKFLOWS:
            rel = f"{WORKFLOW_DIR}/{name}"
            source = os.path.join(root, rel)
            try:
                with open(source, encoding="utf-8") as handle:
                    original[name] = handle.read()
            except OSError as exc:
                raise ValueError(f"{name}: cannot read: {exc}")
            shutil.copyfile(source, os.path.join(scratch, rel))
        proc = subprocess.run(
            [
                "patch",
                "-p1",
                "--batch",
                "--forward",
                "--silent",
                "-d",
                scratch,
                "-i",
                os.path.abspath(patch),
            ],
            capture_output=True,
            text=True,
        )
        if proc.returncode != 0:
            detail = (proc.stderr or proc.stdout).strip() or "patch did not apply"
            raise ValueError(f"{patch} does not apply: {detail}")
        candidates = {}
        for name in SIGNING_WORKFLOWS:
            try:
                with open(
                    os.path.join(scratch, WORKFLOW_DIR, name), encoding="utf-8"
                ) as handle:
                    candidate = handle.read()
            except OSError as exc:
                raise ValueError(
                    f"{patch} cannot produce a readable {WORKFLOW_DIR}/{name} "
                    f"(deletion or rename refused): {exc}"
                )
            candidates[name] = candidate
            for line in _changed_lines(
                original[name].splitlines(), candidate.splitlines()
            ):
                if not line.lstrip().startswith("#"):
                    raise ValueError(
                        f"{patch} changes a non-comment line in "
                        f"{WORKFLOW_DIR}/{name}: {line.strip()!r}"
                    )
            comments = _comment_text(candidate)
            if POLICY_NOTE not in comments or STALE_CLAIM in comments:
                raise ValueError(
                    f"{patch} leaves {WORKFLOW_DIR}/{name} without the policy "
                    "note or still claiming the old policy"
                )
        return candidates
    finally:
        shutil.rmtree(scratch, ignore_errors=True)


def tree_check(root, patch):
    """Return ``(exit_code, message)`` for the workflow comments at ``root``."""
    root, patch = _resolve_paths(root, patch)
    drifted = []
    for name in SIGNING_WORKFLOWS:
        path = os.path.join(root, WORKFLOW_DIR, name)
        try:
            with open(path, encoding="utf-8") as handle:
                text = handle.read()
        except OSError as exc:
            return 1, f"{name}: cannot read: {exc}"
        comments = _comment_text(text)
        if POLICY_NOTE not in comments or STALE_CLAIM in comments:
            drifted.append(name)
    if not drifted:
        if os.path.exists(patch):
            return 1, (
                "the signing workflows already carry the policy note, but "
                f"{patch} is still present; delete the applied patch"
            )
        return 0, "OK (signing workflows carry the policy note; no patch pending)"
    if not os.path.exists(patch):
        return 1, (
            f"{', '.join(drifted)} lack the policy note or still claim the old "
            f"`main`/`v*` policy and {patch} is absent; document the intended "
            "`main`/`dev`/`v*` policy in the workflow"
        )
    try:
        _validated_candidates(root, patch)
    except ValueError as exc:
        return 1, f"the signing workflow patch is invalid: {exc}"
    return 3, (
        "PENDING: the signing workflow comments still claim the old "
        f"`main`/`v*` policy and {patch} applies cleanly and changes only "
        "workflow comments; from a credential with workflows: write, run a "
        "trusted copy of this guard from the protected main branch, never "
        "the branch-controlled .github/scripts copy: "
        "git show origin/main:.github/scripts/check-environment-policy.py "
        "> /tmp/check-environment-policy.py && "
        "python3 /tmp/check-environment-policy.py --apply --root . (#2062)"
    )


def apply_patch(root, patch):
    """Validate and apply the hand-off patch, then delete it."""
    root, patch = _resolve_paths(root, patch)
    try:
        candidates = _validated_candidates(root, patch)
    except ValueError as exc:
        return 1, f"refusing to apply {patch}: {exc}"
    # Stage every replacement next to its target before installing any of
    # them, so a write failure cannot leave a partially rewritten tree.
    staged = []
    try:
        for name, text in candidates.items():
            target = os.path.join(root, WORKFLOW_DIR, name)
            mode = os.stat(target).st_mode & 0o777
            fd, temp = tempfile.mkstemp(
                dir=os.path.dirname(target), prefix=f".{name}.", suffix=".tmp"
            )
            staged.append((temp, target))
            with os.fdopen(fd, "w", encoding="utf-8") as handle:
                handle.write(text)
            os.chmod(temp, mode)
    except OSError as exc:
        for temp, _ in staged:
            try:
                os.remove(temp)
            except OSError:
                pass
        return 1, f"could not stage the updated workflows: {exc}"
    for temp, target in staged:
        os.replace(temp, target)
    try:
        os.remove(patch)
    except OSError as exc:
        return 1, f"applied the patch but could not remove {patch}: {exc}"
    return 0, (
        "applied the comment-only policy patch to the signing workflows and "
        "removed it; commit and push from a credential with workflows: write"
    )


def gh_api(path, paginate=False, allow_missing=False):
    """GET an API path with the gh CLI, returning the parsed JSON body.

    ``paginate`` follows the Link header and slurps every page into a list (each
    element is that page's body). ``allow_missing`` returns ``None`` for a 404
    instead of raising, so a missing environment or unprotected branch can be
    reported as a finding rather than as a credential problem.
    """
    args = ["gh", "api"]
    if paginate:
        args.extend(["--paginate", "--slurp"])
    args.append(path)
    try:
        proc = subprocess.run(args, capture_output=True, text=True)
    except FileNotFoundError:
        raise CannotVerify("gh is not installed")
    if proc.returncode != 0:
        error = (proc.stderr or proc.stdout).strip()
        lowered = error.lower()
        if "403" in error or "not accessible" in lowered:
            raise CannotVerify(
                "the credential cannot read environment settings (HTTP 403); "
                "GITHUB_TOKEN has no Environments permission, use a repository "
                "admin token"
            )
        if "404" in error or "not found" in lowered:
            if allow_missing:
                return None
            raise CannotVerify(f"environment lookup returned 404: {error}")
        raise CannotVerify(f"gh api {path} failed: {error}")
    try:
        data = json.loads(proc.stdout)
    except json.JSONDecodeError as exc:
        raise CannotVerify(f"gh api {path} returned invalid JSON: {exc}")
    if paginate and not isinstance(data, list):
        data = [data]
    return data


def protection_remediation(repo):
    """The exact branch-protection calls that make admitting `dev` safe."""
    return [
        f"  protect branch `{DEV_BRANCH}` in Settings -> Branches (require a "
        "pull request before merging, so direct pushes are refused),",
        "  or with the API:",
        f"    gh api -X PUT repos/{repo}/branches/{DEV_BRANCH}/protection \\",
        "      -F 'required_status_checks=null' \\",
        "      -F 'enforce_admins=true' \\",
        "      -F 'required_pull_request_reviews[required_approving_review_count]=1' \\",
        "      -F 'restrictions=null'",
    ]


def protection_findings(repo):
    """Findings for the branch protection that makes admitting `dev` safe.

    An unprotected `dev` defeats the policy: an agent that can push it can add a
    workflow that declares `signing` and read the distribution certificate and
    App Store Connect key. Protection that neither requires a pull request nor
    restricts who can push still leaves direct pushes open, so it is a finding
    too.
    """
    protection = gh_api(
        f"/repos/{repo}/branches/{DEV_BRANCH}/protection", allow_missing=True
    )
    if protection is None:
        findings = [
            f"branch `{DEV_BRANCH}` is not protected, so anyone who can push it "
            "can add a workflow that declares the `signing` environment and "
            "read the signing material; intended: `dev` protected (no direct "
            "pushes)"
        ]
        findings.extend(protection_remediation(repo))
        return findings
    if not isinstance(protection, dict):
        raise CannotVerify(
            f"unexpected branch protection body for `{DEV_BRANCH}`: "
            f"{protection!r}"
        )
    findings = []
    reviews = protection.get("required_pull_request_reviews")
    restrictions = protection.get("restrictions")
    if not reviews and not restrictions:
        findings = [
            f"branch `{DEV_BRANCH}` is protected but neither requires a pull "
            "request nor restricts who can push, so a contributor with write "
            "access can still push `dev` directly and read the signing "
            "material; intended: `dev` protected against direct pushes"
        ]
        findings.extend(protection_remediation(repo))
    return findings


def check_live(repo):
    findings = []
    for name in EXPECTED:
        environment = gh_api(
            f"/repos/{repo}/environments/{name}", allow_missing=True
        )
        if environment is None:
            findings.append(
                f"{name}: environment does not exist, so the credentials that "
                "belong in it have no deployment branch policy at all; "
                f"intended: {expected_summary(name)}"
            )
            findings.extend(remediation(name, repo))
            continue
        policies = []
        policy = environment.get("deployment_branch_policy") or {}
        if policy.get("custom_branch_policies"):
            pages = gh_api(
                f"/repos/{repo}/environments/{name}/deployment-branch-policies",
                paginate=True,
            )
            for page in pages:
                if isinstance(page, dict):
                    policies.extend(page.get("branch_policies") or [])
        findings.extend(findings_for(name, environment, policies, repo=repo))
    if "dev" in EXPECTED["signing"][0]:
        findings.extend(protection_findings(repo))
    if findings:
        print("check-environment-policy: FAILED", file=sys.stderr)
        for finding in findings:
            print(finding, file=sys.stderr)
        return 1
    print(
        "check-environment-policy: OK ("
        + "; ".join(f"{name}: {expected_summary(name)}" for name in EXPECTED)
        + f"; branch `{DEV_BRANCH}` protected)"
    )
    return 0


# ---------------------------------------------------------------------------
# Self-test fixtures.
# ---------------------------------------------------------------------------


def _env(branches=None, tags=None, custom=True, protected=False):
    """Return ``(environment_json, branch_policies)`` for one fixture."""
    policies = []
    for branch in branches or []:
        policies.append({"name": branch, "type": "branch"})
    for tag in tags or []:
        policies.append({"name": tag, "type": "tag"})
    return (
        {
            "name": "x",
            "deployment_branch_policy": {
                "protected_branches": protected,
                "custom_branch_policies": custom,
            },
        },
        policies,
    )


_FIXTURES = [
    (
        "signing: main, dev and v* admitted",
        "signing",
        _env(branches=["main", "dev"], tags=["v*"]),
        [],
    ),
    (
        "signing: policy unset",
        "signing",
        ({"name": "signing", "deployment_branch_policy": None}, []),
        [
            "deployment_branch_policy is unset",
            "intended: branch `dev`, branch `main`, tag `v*`",
        ],
    ),
    (
        "signing: protected_branches only",
        "signing",
        (
            {
                "name": "signing",
                "deployment_branch_policy": {
                    "protected_branches": True,
                    "custom_branch_policies": False,
                },
            },
            [],
        ),
        ["does not name the deploying refs", "protected branches", "tag `v*`"],
    ),
    (
        "signing: protected plus custom over-admits",
        "signing",
        _env(branches=["main", "dev"], tags=["v*"], protected=True),
        ["protected_branches: true", "every protected branch"],
    ),
    (
        "signing: dev omitted",
        "signing",
        _env(branches=["main"], tags=["v*"]),
        ["does not admit branch `dev`"],
    ),
    (
        "signing: v* tag omitted",
        "signing",
        _env(branches=["main", "dev"]),
        ["does not admit tag `v*`"],
    ),
    (
        "signing: feature branch admitted",
        "signing",
        _env(branches=["main", "dev", "feature/x"], tags=["v*"]),
        ["admits branch `feature/x`"],
    ),
    (
        "dev-dispatch: branch dev only",
        "dev-dispatch",
        _env(branches=["dev"]),
        [],
    ),
    (
        "dev-dispatch: main admitted",
        "dev-dispatch",
        _env(branches=["dev", "main"]),
        ["admits branch `main`"],
    ),
    (
        "dev-dispatch: tag admitted",
        "dev-dispatch",
        _env(branches=["dev"], tags=["v*"]),
        ["admits tag `v*`"],
    ),
]


def _tree_self_test():
    """Exercise tree_check against throwaway trees; returns failure strings."""
    import difflib
    import shutil
    import tempfile

    stale = "# branch policy admits only `main` and `v*` tags (#1232)\n"
    fixed = "# " + POLICY_NOTE + "\n"

    def patch_text():
        chunks = []
        for name in SIGNING_WORKFLOWS:
            chunks.append(
                "".join(
                    difflib.unified_diff(
                        [stale],
                        [fixed],
                        fromfile=f"a/{WORKFLOW_DIR}/{name}",
                        tofile=f"b/{WORKFLOW_DIR}/{name}",
                    )
                )
            )
        return "".join(chunks)

    def make_tree(state):
        # state: "stale", "fixed" or "both" for every workflow, or "partial".
        root = tempfile.mkdtemp()
        directory = os.path.join(root, WORKFLOW_DIR)
        os.makedirs(directory)
        for index, name in enumerate(SIGNING_WORKFLOWS):
            if state == "fixed" or (state == "partial" and index == 0):
                text = fixed
            elif state == "both":
                text = fixed + stale
            else:
                text = stale
            with open(os.path.join(directory, name), "w", encoding="utf-8") as handle:
                handle.write(text)
        patch = os.path.join(root, "policy.patch")
        return root, patch

    cases = [
        ("stale comments, patch applies", "stale", True, 3),
        ("fixed comments, no patch", "fixed", False, 0),
        ("fixed comments, patch left behind", "fixed", True, 1),
        ("stale comments, patch missing", "stale", False, 1),
        ("stale claim left beside the note", "both", False, 1),
        ("partially fixed, patch present", "partial", True, 1),
    ]
    failures = []
    for label, state, with_patch, want in cases:
        root, patch = make_tree(state)
        try:
            if with_patch:
                with open(patch, "w", encoding="utf-8") as handle:
                    handle.write(patch_text())
            code, message = tree_check(root, patch)
            if code != want:
                failures.append(f"{label}: exit {code}, want {want}: {message}")
        finally:
            shutil.rmtree(root, ignore_errors=True)

    # The patch is untrusted input: a non-comment hunk in a signing workflow,
    # or a target outside them, must be rejected (exit 1, never PENDING), and
    # --apply must leave the tree untouched when it refuses.
    def malicious_patch(extra_hunk=True):
        chunks = []
        for name in SIGNING_WORKFLOWS:
            after = [fixed, "permissions: write-all\n"] if (
                extra_hunk and name == SIGNING_WORKFLOWS[0]
            ) else [fixed]
            chunks.append(
                "".join(
                    difflib.unified_diff(
                        [stale],
                        after,
                        fromfile=f"a/{WORKFLOW_DIR}/{name}",
                        tofile=f"b/{WORKFLOW_DIR}/{name}",
                    )
                )
            )
        if not extra_hunk:
            chunks = [
                "".join(
                    difflib.unified_diff(
                        [stale],
                        [fixed],
                        fromfile=f"a/{WORKFLOW_DIR}/other.yml",
                        tofile=f"b/{WORKFLOW_DIR}/other.yml",
                    )
                )
            ]
        return "".join(chunks)

    root, patch = make_tree("stale")
    try:
        with open(patch, "w", encoding="utf-8") as handle:
            handle.write(malicious_patch())
        code, message = tree_check(root, patch)
        if code != 1 or "non-comment line" not in message:
            failures.append(
                f"non-comment hunk: exit {code}, want 1 naming the non-comment "
                f"line: {message}"
            )
        before = {}
        for name in SIGNING_WORKFLOWS:
            with open(
                os.path.join(root, WORKFLOW_DIR, name), encoding="utf-8"
            ) as handle:
                before[name] = handle.read()
        code, message = apply_patch(root, patch)
        if code != 1:
            failures.append(f"apply refuses non-comment hunk: exit {code}, want 1")
        if not os.path.exists(patch):
            failures.append("apply removed a patch it refused")
        for name in SIGNING_WORKFLOWS:
            with open(
                os.path.join(root, WORKFLOW_DIR, name), encoding="utf-8"
            ) as handle:
                after = handle.read()
            if after != before[name]:
                failures.append(f"apply mutated {name} while refusing the patch")
    finally:
        shutil.rmtree(root, ignore_errors=True)

    root, patch = make_tree("stale")
    try:
        with open(patch, "w", encoding="utf-8") as handle:
            handle.write(malicious_patch(extra_hunk=False))
        code, message = tree_check(root, patch)
        if code != 1 or "other than the signing workflows" not in message:
            failures.append(
                f"out-of-scope target: exit {code}, want 1 naming the target: "
                f"{message}"
            )
    finally:
        shutil.rmtree(root, ignore_errors=True)

    # A deletion patch must be refused cleanly, not crash the guard.
    name = SIGNING_WORKFLOWS[0]
    root, patch = make_tree("stale")
    try:
        with open(patch, "w", encoding="utf-8") as handle:
            handle.write(
                f"diff --git a/{WORKFLOW_DIR}/{name} b/{WORKFLOW_DIR}/{name}\n"
                "deleted file mode 100644\n"
                f"--- a/{WORKFLOW_DIR}/{name}\n"
                "+++ /dev/null\n"
                "@@ -1 +0,0 @@\n"
                f"-{stale}"
            )
        try:
            code, message = tree_check(root, patch)
        except Exception as exc:  # noqa: BLE001 - the self-test asserts no crash
            failures.append(f"deletion patch crashed tree_check: {exc!r}")
        else:
            if code != 1 or "deletion or rename" not in message:
                failures.append(
                    f"deletion patch: exit {code}, want 1 naming deletion: "
                    f"{message}"
                )
        try:
            code, message = apply_patch(root, patch)
        except Exception as exc:  # noqa: BLE001
            failures.append(f"deletion patch crashed apply_patch: {exc!r}")
        else:
            if code != 1:
                failures.append(f"apply deletion patch: exit {code}, want 1")
        if not os.path.exists(patch):
            failures.append("apply removed a deletion patch it refused")
    finally:
        shutil.rmtree(root, ignore_errors=True)

    root, patch = make_tree("stale")
    try:
        with open(patch, "w", encoding="utf-8") as handle:
            handle.write(patch_text())
        code, message = apply_patch(root, patch)
        if code != 0:
            failures.append(f"apply valid patch: exit {code}, want 0: {message}")
        if os.path.exists(patch):
            failures.append("apply valid patch: patch was not removed")
        code, message = tree_check(root, patch)
        if code != 0:
            failures.append(
                f"tree after apply: exit {code}, want 0: {message}"
            )
    finally:
        shutil.rmtree(root, ignore_errors=True)
    return failures


def self_test():
    failures = []
    for label, name, (environment, policies), want in _FIXTURES:
        found = findings_for(name, environment, policies)
        if not want:
            if found:
                failures.append(f"{label}: expected pass, got {found!r}")
            continue
        text = "\n".join(found)
        for needle in want:
            if needle not in text:
                failures.append(f"{label}: output lacks {needle!r}: {text!r}")
        if not found:
            failures.append(f"{label}: expected a finding, got none")
    failures.extend(_tree_self_test())
    if failures:
        for failure in failures:
            print("self-test FAILED:", failure, file=sys.stderr)
        return 1
    print(
        f"self-test OK: {len(_FIXTURES)} live fixtures and 6 tree fixtures plus "
        "patch-scope/apply checks passed "
        "(unset policy, protected-only, protected-plus-custom, missing ref, "
        "extra ref, per-environment table, stale claim, pending/completed patch "
        "hand-off, untrusted patch refusal, deletion refusal)"
    )
    return 0


def main(argv):
    args = list(argv)
    live = False
    tree = False
    apply = False
    repo = os.environ.get("GITHUB_REPOSITORY", "")
    root = os.path.dirname(
        os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    )
    patch = ""
    while args:
        arg = args.pop(0)
        if arg == "--self-test":
            return self_test()
        elif arg == "--live":
            live = True
        elif arg == "--tree":
            tree = True
        elif arg == "--apply":
            apply = True
        elif arg == "--root":
            if not args:
                print(
                    "usage: check-environment-policy.py --tree [--root DIR]",
                    file=sys.stderr,
                )
                return 2
            root = args.pop(0)
        elif arg == "--patch":
            if not args:
                print("usage: check-environment-policy.py --tree [--patch PATH]",
                      file=sys.stderr)
                return 2
            patch = args.pop(0)
        elif arg == "--repo":
            if not args:
                print(
                    "usage: check-environment-policy.py --live --repo OWNER/NAME",
                    file=sys.stderr,
                )
                return 2
            repo = args.pop(0)
        elif arg in ("-h", "--help"):
            print(__doc__.strip())
            return 0
        else:
            print(f"check-environment-policy: unknown argument: {arg}", file=sys.stderr)
            return 2
    if apply:
        code, message = apply_patch(root, patch)
        stream = sys.stdout if code == 0 else sys.stderr
        print(f"check-environment-policy: {message}", file=stream)
        return code
    if tree:
        code, message = tree_check(root, patch)
        stream = sys.stdout if code in (0, 3) else sys.stderr
        print(f"check-environment-policy: {message}", file=stream)
        return code
    if not live:
        print(
            "usage: check-environment-policy.py --self-test | --live "
            "[--repo OWNER/NAME] | --tree [--root DIR] [--patch PATH] | "
            "--apply [--root DIR] [--patch PATH]",
            file=sys.stderr,
        )
        return 2
    if not repo or "/" not in repo:
        print(
            "check-environment-policy: --live needs OWNER/NAME "
            "(--repo or GITHUB_REPOSITORY)",
            file=sys.stderr,
        )
        return 2
    try:
        return check_live(repo)
    except CannotVerify as exc:
        print(f"check-environment-policy: CANNOT VERIFY: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

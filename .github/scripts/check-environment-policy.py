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
and cannot be pushed by a contributor, which is a repository setting this guard
does not read; SECURITY.md documents the precondition.

`protected_branches: true` is not an alternative spelling of the policy: GitHub
ORs the two settings, so it admits *every* protected branch in addition to the
custom list. A newly protected `release/*` branch would gain access to the
signing material, so `protected_branches: true` is always a finding, even when
the custom list names exactly the deploying refs.

`--self-test` checks the judgement against fixtures and needs no credentials.
`--live` asks the GitHub API and needs a credential that can read environment
settings (a repository admin token; `GITHUB_TOKEN` cannot, it has no
`Environments` permission). `scripts/preflight/all.sh` runs the self-test in the
required `ci` job; the live half is a maintainer runbook step, because failing
every PR when the CI token is refused would make the gate noise.

`--tree` keeps the workflow comments honest. `ios-release.yml`, `mac-release.yml`
and `mac-dev.yml` each state the policy in a comment, and those comments claimed
the old `main`/`v*` policy the API was not enforcing. This lane's GitHub App
token has no `workflows` permission, so the comment hunk ships as
`signing-environment-policy.patch` for a credential that can push
`.github/workflows/**`; `--tree` reports that hand-off as PENDING (exit 3), never
as a pass, and fails once the workflow no longer matches the patch.

  GH_TOKEN=<admin-token> python3 .github/scripts/check-environment-policy.py \
      --live --repo emergent-company/emergent.memory

Exit codes (--live):
  0  every environment matches its intended policy
  1  a policy is unset, narrower/wider than intended, or an environment is absent
  2  the policy could not be read (missing gh/token, 403, network); NOT a pass

Exit codes (--tree):
  0  the signing workflows carry the policy note and no patch is left behind
  1  a workflow comment drifted, or the pending patch no longer applies
  3  PENDING hand-off: the comment still claims the old policy and the shipped
     patch applies cleanly -- NOT a pass

Usage:
  check-environment-policy.py --self-test
  check-environment-policy.py --live [--repo OWNER/NAME]
  check-environment-policy.py --tree [--root DIR] [--patch PATH]
"""

from __future__ import annotations

import json
import os
import subprocess
import sys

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
DEFAULT_PATCH = ".github/scripts/signing-environment-policy.patch"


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


def tree_check(root, patch):
    """Return ``(exit_code, message)`` for the workflow comments at ``root``."""
    missing = []
    for name in SIGNING_WORKFLOWS:
        path = os.path.join(root, WORKFLOW_DIR, name)
        try:
            with open(path, encoding="utf-8") as handle:
                text = handle.read()
        except OSError as exc:
            return 1, f"{name}: cannot read: {exc}"
        if POLICY_NOTE not in text:
            missing.append(name)
    if not missing:
        if os.path.exists(patch):
            return 1, (
                "the signing workflows already carry the policy note, but "
                f"{patch} is still present; delete the applied patch"
            )
        return 0, "OK (signing workflows carry the policy note; no patch pending)"
    if not os.path.exists(patch):
        return 1, (
            f"{', '.join(missing)} lack the policy note and {patch} is absent; "
            "document the intended `main`/`dev`/`v*` policy in the workflow"
        )
    proc = subprocess.run(
        ["git", "apply", "--check", patch],
        cwd=root,
        capture_output=True,
        text=True,
    )
    if proc.returncode == 0:
        return 3, (
            "PENDING: the signing workflow comments still claim the old "
            f"`main`/`v*` policy and {patch} applies cleanly; apply it from a "
            "credential with workflows: write (#2062)"
        )
    detail = (proc.stderr or proc.stdout).strip()
    return 1, (
        "the signing workflows lack the policy note and the shipped patch no "
        f"longer applies: {detail}"
    )


def gh_api(path, paginate=False, allow_missing=False):
    """GET an API path with the gh CLI, returning the parsed JSON body.

    ``paginate`` follows the Link header and slurps every page into a list (each
    element is that page's body). ``allow_missing`` returns ``None`` for a 404
    instead of raising, so a missing environment can be reported as a finding
    rather than as a credential problem.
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
    if findings:
        print("check-environment-policy: FAILED", file=sys.stderr)
        for finding in findings:
            print(finding, file=sys.stderr)
        return 1
    print(
        "check-environment-policy: OK ("
        + "; ".join(f"{name}: {expected_summary(name)}" for name in EXPECTED)
        + ")"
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
        # state: "stale" or "fixed" for every workflow, or "partial".
        root = tempfile.mkdtemp()
        directory = os.path.join(root, WORKFLOW_DIR)
        os.makedirs(directory)
        for index, name in enumerate(SIGNING_WORKFLOWS):
            if state == "fixed" or (state == "partial" and index == 0):
                text = fixed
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
        f"self-test OK: {len(_FIXTURES)} live fixtures and 5 tree fixtures passed "
        "(unset policy, protected-only, protected-plus-custom, missing ref, "
        "extra ref, per-environment table, pending/completed patch hand-off)"
    )
    return 0


def main(argv):
    args = list(argv)
    live = False
    tree = False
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
        elif arg == "--root":
            if not args:
                print("usage: check-environment-policy.py --tree [--root DIR]",
                      file=sys.stderr)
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
    if tree:
        code, message = tree_check(root, patch or os.path.join(root, DEFAULT_PATCH))
        stream = sys.stdout if code in (0, 3) else sys.stderr
        print(f"check-environment-policy: {message}", file=stream)
        return code
    if not live:
        print(
            "usage: check-environment-policy.py --self-test | --live "
            "[--repo OWNER/NAME] | --tree [--root DIR] [--patch PATH]",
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

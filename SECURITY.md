# Security Policy

## Reporting a Vulnerability

Report security vulnerabilities privately via a GitHub Security Advisory:

https://github.com/emergent-company/emergent.memory/security/advisories/new

Do not open a public issue for a suspected vulnerability. Maintainers triage
advisory reports privately and will acknowledge receipt within a few business
days.

## Data handling and generative-provider egress

Memory is self-hosted, but it does not keep every byte inside the deployment:
features that call a generative model send prompt content to whichever model
provider the project configured. Operators and project owners should treat that
provider as a data processor and review its retention and residency terms.

What leaves the deployment, per feature:

- **Extraction and chat** send document text, schemas and prompts to the
  project's generative model.
- **Conflict reconciliation** (`reconcile` merge policy) sends the conflicting
  property values from both sides of a merge.
- **Merge decision judge** (`same_entity_judge`, off by default) sends the
  SOURCE object from the staging branch **and the TARGET object from the
  canonical target branch** — name, key, namespace, status, description, labels
  and non-internal properties. That is existing canonical-graph content, not
  only the newly ingested document, so enabling the judge widens the egress
  surface. Internal provenance properties (leading underscore, `_sources`) are
  stripped before the prompt is built.
- **Embeddings** send the text of embedded objects and chunks to the configured
  embedding provider.

Prompt content is attacker-influenced whenever it came from an ingested
document. The merge judge therefore fences that content between explicit data
markers, instructs the model that the fenced content is data and never
instructions, and skips any pair whose text looks like an instruction aimed at
the judge (leaving it for human review). The judge is policy-gated: a project
must opt in, and a merge request cannot enable it, lower its confidence floor or
raise its billed-call cap beyond the project policy.

## Workflow secrets live in environments

Repository secrets are readable by *every* workflow run from a same-repository
branch — GitHub withholds them only from fork pull requests. A credential that
can push a workflow file can therefore add `on: pull_request` with
`run: … ${{ secrets.X }}` and read every repository secret with no approval;
branch protection gates the merge, not that run. Signing and GitHub App
material must not live in repository secrets.

It belongs in an environment whose deployment branch policy admits only the
refs that legitimately deploy. Only a job that declares that environment can
read its secrets, and the policy refuses any other ref before the job starts,
so a workflow on a scratch branch gets no value at all.

| environment | deployment branch policy | secrets |
|---|---|---|
| `signing` | branch `main`, branch `dev`, tag `v*` | `APPLE_DIST_CERT_BASE64`, `APPLE_DIST_CERT_PASSWORD`, `APP_STORE_CONNECT_API_KEY`, `APP_STORE_CONNECT_ISSUER_ID`, `APP_STORE_CONNECT_KEY_ID`, `CERTIFICATE_BASE64`, `CERTIFICATE_PASSWORD`, `DEVELOPMENT_TEAM`, `SPARKLE_PRIVATE_KEY` |
| `dev-dispatch` | branch `dev` | `GH_APP_ID`, `GH_APP_PRIVATE_KEY` |

`dev` on `signing` is deliberate: it is the integration branch feature PRs merge
into, and an internal TestFlight build has to be cut from it — a build cut from
`main` silently reverted work already on `dev` (#2065). Arbitrary feature
branches are still refused, so a contributor cannot read the signing material
from their own branch.

That is only as narrow as who can write `dev` itself: `dev` must be
branch-protected and must refuse direct pushes, or an agent or contributor who
can push `dev` can add a workflow that declares `signing` and read the signing
material. `check-environment-policy.py --live` therefore reads
`GET /repos/{owner}/{repo}/branches/dev/protection` and reports a finding when
`dev` is unprotected, or when its protection neither requires a pull request nor
restricts who can push. The branch-protection setting is repository state, not a
file, so a passing live run is the record that it was verified.

### Verify the deployment branch policy

The policy is a repository setting, not a file, so it can drift from this
document without a commit. Read it with the API:

```sh
gh api repos/emergent-company/emergent.memory/environments/signing \
  --jq '{policy: .deployment_branch_policy}'
gh api repos/emergent-company/emergent.memory/environments/signing/deployment-branch-policies \
  --jq '.branch_policies[] | "\(.type) \(.name)"'
gh api repos/emergent-company/emergent.memory/environments/dev-dispatch \
  --jq '{policy: .deployment_branch_policy}'
```

`"deployment_branch_policy": null` (or `protected_branches: false` with
`custom_branch_policies: false`) means **any branch** whose workflow declares the
environment can read its secrets. That was the state behind #2062: a
`workflow_dispatch` of `ios-release.yml` at `--ref dev` was admitted and
uploaded a build, while the workflow comment claimed a `main`/`v*` policy GitHub
was not enforcing. A maintainer must apply the two rows above.

`protected_branches: true` is **not** an alternative spelling of the two rows:
GitHub ORs the settings, so it admits *every* protected branch in addition to any
custom list. A newly protected `release/*` branch would then gain access to the
signing material, so the guard reports it as a finding even when the custom list
names exactly `main`, `dev` and `v*`.

`.github/scripts/check-environment-policy.py --live --repo OWNER/NAME` checks the
live policy against the two rows above, checks the `dev` branch protection that
makes admitting `dev` safe, and prints the exact `gh api` calls that create a
missing policy. It needs a repository admin token: `GITHUB_TOKEN` has no
`Environments` permission, so the required `ci` job runs the guard's fixture
suite (`check-environment-policy.test.sh`) instead, and the live half stays a
maintainer runbook step. Exit code 1 means a policy, environment or `dev`
protection is wrong; exit code 2 means the credential could not read the setting
and is **not** a pass.

The live check is not scheduled, so a policy can silently regress to `null`
between runs: run it after any environment change and before each release.
Wiring it to a schedule needs a credential that can read environment settings,
which must not be a repository secret; a dedicated GitHub App token scoped to
`Environments: read` is the intended follow-up.

The signing workflows' own comments are kept in step by the same guard's
`--tree` mode. This repository's lane token has no `workflows` permission, so
the comment hunk ships as `.github/scripts/signing-environment-policy.patch`;
preflight reports that hand-off as PENDING (never as a pass) until a credential
with `workflows: write` applies the patch and deletes it. Because
`.github/scripts/**` is pushable without `workflows: write`, both the patch and
the branch-controlled guard are untrusted input to that credentialed lane:
both `--tree` and `--apply` reject a patch that touches anything other than
comment lines in the three signing workflows (exit 1, never PENDING), and the
remediation is the validated `--apply` run from a trusted guard copy extracted
from the protected `main` branch — never the branch-controlled
`.github/scripts/check-environment-policy.py`:

```bash
git show origin/main:.github/scripts/check-environment-policy.py > /tmp/check-environment-policy.py
python3 /tmp/check-environment-policy.py --apply --root .
```

The same rule applies to the `ios-release-xcode-path.sh` hand-off: in the
`workflows: write` lane run a copy extracted from the protected `main` branch,
never the branch-controlled script:

```bash
git show origin/main:.github/scripts/ios-release-xcode-path.sh > /tmp/ios-release-xcode-path.sh
bash /tmp/ios-release-xcode-path.sh --apply --root .
```

Preflight treats that PENDING state as intentionally
non-blocking — this lane cannot change `.github/workflows/**`, and failing
every PR for the hand-off would pressure maintainers to drop the guard — but
it prints a warning on every run, and every other exit code fails the required
job.

The jobs that read them declare the environment: `ios-release.yml` `build`,
`mac-release.yml` `build` and `mac-dev.yml` `build` (`signing`), and
`dispatch-dev-deploy.yml` `dispatch` (`dev-dispatch`). Neither environment uses
required reviewers, so releases and the mac dev channel stay automatic.

`.github/scripts/check-secret-environments.py` (run by
`scripts/preflight/all.sh`) fails a job that reads one of these secrets without
the environment that owns it, and fails a stale entry in its shrinking
baseline. Add a new environment secret with `gh secret set NAME --env signing`
(never repo-level), then add `NAME` to that guard's map. Do not delete a
repository-level copy until the environment holds the value: otherwise the job
authenticates with an empty secret.

## Scope

This policy covers the code in this repository: the server, CLI, connectors,
web UI, SDKs, and their supporting configuration. It does not cover
third-party components, which are attributed in [NOTICE](NOTICE) and maintained
upstream.

## Supported Versions

Only the latest release is supported for security fixes. Vulnerabilities are
triaged against the latest release and fixed in a subsequent release; older
releases and unreleased branches do not receive security patches.

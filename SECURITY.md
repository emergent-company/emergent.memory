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
| `signing` | branch `main`, tag `v*` | `APPLE_DIST_CERT_BASE64`, `APPLE_DIST_CERT_PASSWORD`, `APP_STORE_CONNECT_API_KEY`, `APP_STORE_CONNECT_ISSUER_ID`, `APP_STORE_CONNECT_KEY_ID`, `CERTIFICATE_BASE64`, `CERTIFICATE_PASSWORD`, `DEVELOPMENT_TEAM`, `SPARKLE_PRIVATE_KEY` |
| `dev-dispatch` | branch `dev` | `GH_APP_ID`, `GH_APP_PRIVATE_KEY` |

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

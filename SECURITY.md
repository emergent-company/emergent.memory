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

## Scope

This policy covers the code in this repository: the server, CLI, connectors,
web UI, SDKs, and their supporting configuration. It does not cover
third-party components, which are attributed in [NOTICE](NOTICE) and maintained
upstream.

## Supported Versions

Only the latest release is supported for security fixes. Vulnerabilities are
triaged against the latest release and fixed in a subsequent release; older
releases and unreleased branches do not receive security patches.

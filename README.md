# Memory

**Memory is an AI-native knowledge platform.** Ingest documents, URLs, and
connected data sources; extract entities and relationships into a queryable
knowledge graph; and give agents persistent memory through a CLI, REST API, MCP
server, and SDKs.

## What you can do

- **Ingest** documents, URLs, and third-party sources (Google Drive, Gmail, web
  scrapers) into one store.
- **Extract** structured knowledge — entities, relationships, and schemas — with
  LLM-backed pipelines.
- **Query** the graph with hybrid semantic and keyword search, backed by a
  versioned schema registry.
- **Build agents** with tools, instructions, schedules, and persistent memory,
  then chat with them from the web UI, CLI, or API.
- **Connect** over MCP, the REST API, the Go or Python SDK, or the `memory` CLI.
- **Run it yourself** with the self-hosted installer, or point the CLI at an
  existing server.

## Quickstart

Install the server and CLI on a machine with Docker:

```bash
curl -fsSL https://raw.githubusercontent.com/emergent-company/emergent.memory/main/deploy/self-hosted/install-online.sh | bash
```

Create your first project and ask the built-in assistant how to use it:

```bash
memory init
memory ask "How do I ingest a PDF and query the resulting graph?"
```

`memory ask` answers questions about the platform, its CLI, API, and concepts,
and can run tasks against your project.

CLI only, against an existing server:

```bash
curl -fsSL https://raw.githubusercontent.com/emergent-company/emergent.memory/main/deploy/install-cli.sh | bash

export MEMORY_SERVER_URL=http://localhost:3002
export MEMORY_ACCOUNT_API_KEY=<your-api-key>
memory status
```

Upgrades: `memory upgrade`.

Self-hosting details are in [`deploy/self-hosted/`](deploy/self-hosted/README.md).

## Install the skills in your agent

Memory ships eleven built-in `memory-*` skills that teach a coding agent how to
use the platform. The fastest path needs no clone:

```bash
npx skills add api.memory.emergent-company.ai --skill 'memory-*' -g
```

Inside Claude Code, the same set is available from the plugin marketplace:

```text
/plugin marketplace add emergent-company/emergent.memory
/plugin install memory@emergent-memory
```

From the repository (clones the monorepo, about 1.2 GB):

```bash
npx skills add emergent-company/emergent.memory
```

Without Node, the CLI embeds and installs the same catalog:

```bash
memory init                       # offers to install during project setup
memory install-memory-skills      # into .agents/skills/ in the current directory
memory install-memory-skills --global   # also into existing global agent dirs
```

`-g` and `--global` install for every project on the machine
(`~/.agents/skills/`, plus `~/.claude/skills/` links for Claude Code); without
them the skills land in the current project's `.agents/skills/`. Only the eleven
built-in `memory-*` skills are published through these paths — curated
third-party skills are not part of the public index.

See [Install skills in your agent](https://docs.memory.emergent-company.ai/user-guide/agent-skills/)
for every option and how to verify the install.

## Repository layout

This is a monorepo:

| Path | What it is |
|---|---|
| `apps/server` | Go server (Echo + Bun ORM + fx), Zitadel or standalone auth |
| `apps/web-ui` | Web UI (Go templ + HTMX gateway) |
| `apps/cli` | `memory` CLI |
| `apps/connector.linux`, `apps/connector.mac`, `apps/ios` | Platform connectors and Apple apps |
| `sdk/`, `swift/` | Go, Python, and Swift SDKs |
| `blueprints/` | Example agent and schema packs |
| `deploy/self-hosted/` | Self-hosted installers and Compose stack |
| `docs-astro/` | Published documentation (Astro + Starlight) |
| `e2e/` | End-to-end test suite |

## Development

Requirements: **Go 1.26+**, **Docker with Compose v2**, **Task**, **Node 20+**
(for the web UI). Build, test, and local-stack entry points are in
[`CONTRIBUTING.md`](CONTRIBUTING.md).

## Documentation

- Published documentation: **https://docs.memory.emergent-company.ai/**
- API reference: **[interactive](https://docs.memory.emergent-company.ai/api-reference/)** · [`swagger.json`](https://emergent-company.github.io/emergent.memory/swagger.json)
- Database schema: build output, not a checked-in file — render it with
  `task schema:dbml` (see below)

The OpenAPI spec is build output, not a checked-in file: generate it locally
with `task server:swagger` (or it is produced by `task build`, both Dockerfiles
and the docs workflow). It is served at `/openapi.json` by a running server.

The database schema is build output the same way. `task schema:dbml` renders it
as DBML to `apps/server/dist/schema.dbml` against a migrated database — it uses
`DATABASE_URL` when that is set and otherwise starts a throwaway Postgres, so it
needs no setup. `task schema:dbml:check` exits 1 when that file is stale against
the migrations.

## License

This project is licensed under the [MIT License](LICENSE) (© 2024-2026 Emergent
Company). Third-party components are attributed in [NOTICE](NOTICE).

# Memory CLI

Command-line interface for the Memory knowledge graph platform. Supports API key authentication (standalone/self-hosted) and OAuth via Zitadel.

## Installation

### CLI only (recommended)

```bash
curl -fsSL https://raw.githubusercontent.com/emergent-company/emergent.memory/main/deploy/install-cli.sh | bash
```

Detects OS and architecture, downloads the latest pre-built binary from GitHub Releases, and installs it to `~/.memory/bin/memory`. Add `~/.memory/bin` to your `PATH` if it isn't already.

Pin a specific version:

```bash
VERSION=v0.32.4 curl -fsSL https://raw.githubusercontent.com/emergent-company/emergent.memory/main/deploy/install-cli.sh | bash
```

### Pre-built binaries

Download from [GitHub Releases](https://github.com/emergent-company/emergent.memory/releases):

#### Linux (amd64)

```bash
curl -L -o memory-cli.tar.gz https://github.com/emergent-company/emergent.memory/releases/latest/download/memory-cli-linux-amd64.tar.gz
tar xzf memory-cli.tar.gz
sudo mv memory-cli-linux-amd64 /usr/local/bin/memory
```

#### macOS (Apple Silicon)

```bash
curl -L -o memory-cli.tar.gz https://github.com/emergent-company/emergent.memory/releases/latest/download/memory-cli-darwin-arm64.tar.gz
tar xzf memory-cli.tar.gz
sudo mv memory-cli-darwin-arm64 /usr/local/bin/memory
```

#### Windows (PowerShell)

```powershell
Invoke-WebRequest -Uri "https://github.com/emergent-company/emergent.memory/releases/latest/download/memory-cli-windows-amd64.zip" -OutFile "memory-cli.zip"
Expand-Archive -Path memory-cli.zip -DestinationPath .
# Move memory.exe to a directory in your PATH
```

### Build from source

Requires Go 1.24+ and [`task`](https://taskfile.dev):

```bash
task cli:install        # builds and installs to ~/.memory/bin/memory
```

Or without `task`:

```bash
cd apps/cli
go build -o ~/.memory/bin/memory ./cmd/main.go
```

## Quick start

### API key (standalone / self-hosted)

```bash
export MEMORY_SERVER_URL=https://api.your-instance.com
export MEMORY_ACCOUNT_API_KEY=your-api-key

memory projects list
```

### OAuth (Zitadel)

```bash
export MEMORY_SERVER_URL=https://api.your-instance.com

memory auth login       # opens browser for device flow
memory projects list
```

A server with its own Zitadel publishes the CLI's OAuth client id at
`/api/auth/issuer`, so `memory login` works without extra configuration. If the
server has not published one, export the client id of its `memory-cli`
application:

```bash
export MEMORY_OAUTH_CLIENT_ID=<client id>
```

## Configuration

**File:** `~/.memory/config.yaml`

```yaml
server_url: https://api.your-instance.com
org_id: org_abc123
project_id: proj_xyz789

cache:
  ttl: 5m
  enabled: true

ui:
  compact: false
  color: auto    # auto | always | never
  pager: true

query:
  default_limit: 50
  default_sort: updated_at:desc

completion:
  timeout: 2s
```

**Environment variables:**

| Variable | Description |
|---|---|
| `MEMORY_SERVER_URL` | Base URL of the Memory server |
| `MEMORY_ACCOUNT_API_KEY` | API key for standalone/self-hosted mode |
| `MEMORY_OAUTH_CLIENT_ID` | OAuth client id for `memory login` (overrides the server-published id) |
| `MEMORY_ORG_ID` | Default organization ID |
| `MEMORY_PROJECT_ID` | Default project ID |

**Precedence:** flags > env vars > config file > defaults

## Commands

```bash
# Authentication
memory auth login                  # OAuth device flow
memory auth logout
memory auth status

# Projects
memory projects list
memory projects create
memory projects get <id>

# Blueprints — declarative project configuration
memory blueprints validate ./my-config                         # validate before applying
memory blueprints validate ./my-config --strict                # warnings are fatal
memory blueprints install ./my-config                          # from local folder
memory blueprints install https://github.com/org/repo          # from GitHub
memory blueprints install ./my-config --dry-run                # preview only
memory blueprints install ./my-config --upgrade                # update existing resources
memory blueprints install ./my-config --merge-types            # merge colliding object types
memory blueprints update crm --merge-types                     # confirm an upstream type merge
memory blueprints dump ./exported                              # export project graph as seed files

```

`memory blueprints validate` checks the full schema contract offline: object
`label`/`labels`, `required` lists, property definitions and types, enums,
`ui`/`uiConfigs` icon and color metadata, `embedding`/`extraction` blocks, and
relationship properties. `install` (and `--upgrade`) preserves those same
fields when applying packs.

Before mutating packs, `install` and `update` preview object type names already
registered in the project. A collision with a type owned by a different pack
prints the property-level diff (added properties; conflicting properties where
the existing definition wins) and requires confirmation. Interactive terminals
are prompted; non-interactive callers must pass `--merge-types`. Re-applying or
upgrading the same pack name is not a conflict.

A blueprint directory layout:

```
my-config/
  schemas/    # one YAML/JSON file per template pack (preferred; packs/ also accepted)
  agents/     # one YAML/JSON file per agent definition
  skills/     # one subdirectory per skill (each with a SKILL.md)
  seed/
    objects/        # per-type JSONL files
    relationships/  # per-type JSONL files
```

## Development

```bash
cd apps/cli

go test ./...
go test -race ./...

golangci-lint run

# Cross-compile
GOOS=linux  GOARCH=amd64 go build -o memory-linux-amd64  ./cmd/main.go
GOOS=darwin GOARCH=arm64 go build -o memory-darwin-arm64 ./cmd/main.go
```

## Support

- Issues: https://github.com/emergent-company/emergent.memory/issues
- Docs: https://docs.memory.emergent-company.ai/

/**
 * The `llms*.md` reference files, served from the docs host root.
 *
 * They are authored once at the repo root (`docs/llms*.md`, the MkDocs-era
 * home, still the file the API test suite and the home page link to) and read
 * here at build time rather than copied into `public/`, so there is no second
 * copy that can drift and nothing to regenerate on every branch.
 *
 * Before the MkDocs retirement the site copied these three files into its build
 * output; when the site moved to Astro that step was lost and the docs host
 * answered 404 for every one of them, while `/llms.txt` — the path an agent
 * actually probes — never existed at all. The endpoints under `src/pages/`
 * put them back (`/llms.md`, `/llms-go-sdk.md`, `/llms-python-sdk.md`,
 * `/llms.txt`).
 */
import { existsSync, readFileSync } from 'node:fs';
import { resolve } from 'node:path';

/**
 * Where the repo's `docs/` directory is, relative to the build's cwd.
 *
 * The `docs/llms*.md` files are authored at the repo root, one level above this
 * Astro project. Both invocation styles have to work: `npm run build` in
 * `docs-astro/` (CI and the Taskfile) leaves cwd one level down, while
 * `astro build --root docs-astro` from the repo root leaves it level with
 * `docs/`. Resolve from cwd at request time — an `import.meta.url` anchor points
 * into the bundled prerender chunk, not at this source file.
 */
function docsFile(name: string): string {
  const candidates = [
    resolve(process.cwd(), 'docs', `${name}.md`),
    resolve(process.cwd(), '..', 'docs', `${name}.md`),
  ];
  const found = candidates.find(existsSync);
  if (!found) {
    throw new Error(
      `llms: ${name}.md not found — looked in ${candidates.join(', ')}; run the build from docs-astro/ or the repo root`,
    );
  }
  return found;
}

export function readLlms(name: 'llms' | 'llms-go-sdk' | 'llms-python-sdk'): string {
  return readFileSync(docsFile(name), 'utf8');
}

/** A markdown response, so a client can render it instead of downloading. */
export function markdownResponse(body: string): Response {
  return new Response(body, {
    headers: { 'Content-Type': 'text/markdown; charset=utf-8' },
  });
}

/**
 * `llms.txt` — the discovery file the LLM-docs convention defines: a title, a
 * one-line summary, then links to the long-form files. It points at the files
 * on this host (relative), so the whole set works from a mirror as well.
 */
export function llmsIndex(): string {
  return `# Memory

> Memory is a graph-native AI memory platform: typed objects and relationships in a knowledge graph, documents that are chunked and embedded automatically, and agents and chat that read and write the graph.

The complete reference is available as flat Markdown, for context injection:

- [Combined reference](llms.md): the API surface, both SDKs, CLI and configuration in one file
- [Go SDK reference](llms-go-sdk.md): packages, clients, authentication, streaming and error handling
- [Python SDK reference](llms-python-sdk.md): sub-clients, auth modes and SSE streaming

## Documentation

- [Guides and reference](https://docs.memory.emergent-company.ai/): the full site — user guide, developer guide, tutorials, CLI and API reference
- [OpenAPI specification](https://emergent-company.github.io/emergent.memory/swagger.json): the generated spec the API reference renders
`;
}

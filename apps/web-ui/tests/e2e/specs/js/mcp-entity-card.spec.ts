import { test, expect, type Page } from '@playwright/test';
import http from 'node:http';
import { readFileSync } from 'node:fs';
import path from 'node:path';
import type { AddressInfo } from 'node:net';

// Hermetic render spec for the MCP Apps entity card (#1869).
//
// The wire is already covered by `go test ./domain/mcp`; what no test did was
// run the view. A host renders `ui://memory/entity-card` in a sandboxed iframe
// and the app talks to it over the MCP Apps client SDK. This spec loads the
// exact document the server serves (`fixtures/mcp-entity-card.html`, generated
// from appsUIEntityCardHTML by TestMCPAppsEntityCardFixtureRatchet on every
// `go test` run) into a real Chromium engine and substitutes the SDK import
// with a stub that records the calls a host would receive. So the card, its
// escaping, its Relationships round-trip and its Open in Memory link are
// executed here, not merely asserted on the wire.
//
// What this still cannot prove is host-side: Claude's sandbox origin
// (`_meta.ui.domain`), CSP enforcement and how the host's palette is fetched.
// Those stay part of the manual check in #1869.
//
// No gateway, no memory API, no network: runs hermetically in CI.

const FIXTURE = path.resolve(__dirname, 'fixtures/mcp-entity-card.html');

const STUB_SDK = `
export class App {
  constructor(appInfo) {
    this.appInfo = appInfo;
    this.toolResultHandler = null;
    this.hostContextHandler = null;
    this.hostContext = {
      theme: 'dark',
      styles: {
        variables: {
          '--color-text-primary': 'rgb(17, 24, 39)',
          '--font-sans': 'Georgia, serif',
        },
      },
    };
    window.__mcpApp = this;
    window.__mcpCalls = [];
    window.__mcpToolResponse = window.__mcpToolResponse || {
      structuredContent: { ok: true, data: { incoming: [], outgoing: [] } },
    };
  }
  set ontoolresult(handler) { this.toolResultHandler = handler; }
  set onhostcontextchanged(handler) { this.hostContextHandler = handler; }
  async connect() {
    window.__mcpConnected = true;
    if (this.hostContextHandler) this.hostContextHandler(this.hostContext);
  }
  getHostContext() { return this.hostContext; }
  async callServerTool(params) {
    window.__mcpCalls.push({ method: 'callServerTool', params });
    return window.__mcpToolResponse;
  }
  async openLink(params) {
    window.__mcpCalls.push({ method: 'openLink', params });
    return {};
  }
}
`;

const ADA = {
  id: 'e1',
  ref: 'emergent://person/ada',
  key: 'person:ada',
  name: 'Ada Lovelace',
  type: 'Person',
  version: 3,
  properties: {
    role: 'Analyst',
    born: 1815,
    active: true,
    score: 9.5,
    nested: { ignored: true },
    tags: ['ignored'],
  },
};

const XSS = {
  id: 'e2',
  key: 'person:xss',
  name: '<img src=x onerror="window.__xss = 1">',
  type: 'Person',
  properties: { note: 'a < b & c > d' },
};

/** Serves the shipped document from a real origin so the ES module import runs. */
async function startFixtureServer(): Promise<{ baseURL: string; close: () => Promise<void> }> {
  const document = readFileSync(FIXTURE, 'utf8');
  const server = http.createServer((req, res) => {
    if (req.url === '/entity-card.html') {
      res.writeHead(200, { 'content-type': 'text/html; charset=utf-8' });
      res.end(document);
      return;
    }
    res.writeHead(404).end();
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address() as AddressInfo;
  return {
    baseURL: `http://127.0.0.1:${port}`,
    close: () => new Promise<void>((resolve) => server.close(() => resolve())),
  };
}

/**
 * Loads the served document with the pinned SDK import answered by the stub.
 * The document is byte-identical to what `resources/read` returns; only the
 * network response for the import is replaced.
 */
async function openCard(page: Page, baseURL: string): Promise<void> {
  await page.route('https://unpkg.com/**', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'text/javascript',
      headers: { 'access-control-allow-origin': '*' },
      body: STUB_SDK,
    }),
  );
  await page.goto(`${baseURL}/entity-card.html`);
  await page.waitForFunction(() => (window as any).__mcpConnected === true);
}

async function deliverEntities(page: Page, entities: unknown[]): Promise<void> {
  await page.evaluate(
    (list) => (window as any).__mcpApp.toolResultHandler({
      structuredContent: { ok: true, data: { entities: list } },
    }),
    entities,
  );
}

test.describe('MCP Apps entity card render', () => {
  let fixture: { baseURL: string; close: () => Promise<void> };

  test.beforeAll(async () => {
    fixture = await startFixtureServer();
  });

  test.afterAll(async () => {
    await fixture.close();
  });

  test('draws a card per entity with name, type, key and four scalar properties', async ({ page }) => {
    await openCard(page, fixture.baseURL);
    await deliverEntities(page, [ADA]);

    const cards = page.locator('ul.cards > li');
    await expect(cards).toHaveCount(1);
    await expect(cards.first().locator('.name')).toHaveText('Ada Lovelace');
    await expect(cards.first().locator('.pill')).toHaveText('Person');
    await expect(cards.first().locator('.key')).toHaveText('person:ada');
    await expect(page.locator('#count')).toHaveText('1 shown');

    // Slice(0, 4) keeps the first four scalar properties; the object and array
    // values after them never reach the DOM.
    const props = cards.first().locator('.prop');
    await expect(props).toHaveCount(4);
    await expect(props.nth(0)).toHaveText('role Analyst');
    await expect(props.nth(1)).toHaveText('born 1815');
    await expect(props.nth(3)).toHaveText('score 9.5');
    await expect(page.locator('.prop b', { hasText: 'nested' })).toHaveCount(0);
    await expect(page.locator('.prop b', { hasText: 'tags' })).toHaveCount(0);
  });

  test('escapes untrusted names and property values instead of rendering markup', async ({ page }) => {
    await openCard(page, fixture.baseURL);
    await deliverEntities(page, [XSS]);

    await expect(page.locator('ul.cards > li')).toHaveCount(1);
    await expect(page.locator('.name')).toHaveText('<img src=x onerror="window.__xss = 1">');
    await expect(page.locator('ul.cards img')).toHaveCount(0);
    await expect(page.locator('.prop')).toHaveText('note a < b & c > d');
    expect(await page.evaluate(() => (window as any).__xss)).toBeUndefined();
  });

  test('loads relationships in place by calling entity action=edges', async ({ page }) => {
    await openCard(page, fixture.baseURL);
    await deliverEntities(page, [ADA]);
    await page.evaluate(() => {
      (window as any).__mcpToolResponse = {
        structuredContent: {
          ok: true,
          data: {
            entity_id: 'e1',
            incoming: [],
            outgoing: [
              {
                relationship_id: 'r1',
                relationship_type: 'works_at',
                connected_entity: { id: 'c1', type: 'Company', name: 'Analytical Engines Ltd' },
              },
            ],
          },
        },
      };
    });

    const card = page.locator('ul.cards > li').first();
    await card.getByRole('button', { name: 'Relationships' }).click();

    await expect(card.locator('ul.edges li')).toHaveText(['works_at → Analytical Engines Ltd']);
    await expect(card.getByRole('button', { name: 'Relationships' })).toHaveCount(0);

    const calls = await page.evaluate(() => (window as any).__mcpCalls);
    expect(calls).toEqual([
      {
        method: 'callServerTool',
        params: { name: 'entity', arguments: { action: 'edges', entity_id: 'e1' } },
      },
    ]);
  });

  test('opens the object page through the host with an absolute web UI link', async ({ page }) => {
    await openCard(page, fixture.baseURL);
    await deliverEntities(page, [ADA]);

    await page.getByRole('button', { name: 'Open in Memory' }).click();

    const calls = await page.evaluate(() => (window as any).__mcpCalls);
    expect(calls).toEqual([
      { method: 'openLink', params: { url: 'https://app.example.com/objects/e1' } },
    ]);
  });

  test('shows a tool error instead of drawing cards', async ({ page }) => {
    await openCard(page, fixture.baseURL);
    await page.evaluate(() => {
      (window as any).__mcpApp.toolResultHandler({
        structuredContent: { ok: false, error: 'Project not found' },
      });
    });

    await expect(page.locator('ul.cards > li')).toHaveCount(0);
    await expect(page.locator('#status')).toHaveText('Project not found');
    await expect(page.locator('#status')).toHaveClass(/err/);
  });

  test('inherits the host theme variables instead of typing its own palette', async ({ page }) => {
    await openCard(page, fixture.baseURL);

    const theme = await page.evaluate(() => ({
      colorScheme: document.documentElement.style.colorScheme,
      text: document.documentElement.style.getPropertyValue('--color-text-primary'),
      font: document.documentElement.style.getPropertyValue('--font-sans'),
    }));
    expect(theme).toEqual({
      colorScheme: 'dark',
      text: 'rgb(17, 24, 39)',
      font: 'Georgia, serif',
    });
  });
});

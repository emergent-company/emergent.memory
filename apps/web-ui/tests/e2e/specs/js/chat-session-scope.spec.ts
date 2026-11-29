import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic, gateway-free spec for the one web session scope
// (unify-web-session-scope): a conversation and a recorded run are the same
// thing to the workspace. GET /api/sessions/<id>/history declares the kind, the
// origin, whether the reader may compose, and the transcript, so the client
// never infers a surface from the URL.
//
// Three contracts are pinned here:
//   - 2.6 the canonical URL: ?c=, ?run= and ?s= each load the right transcript
//     and leave ?s= behind;
//   - 2.7 a run session renders no composer, names the run's agent and origin,
//     and "Start a new chat" opens a fresh conversation with that agent;
//   - 2.8 an unknown session renders a not-found transcript while the rail and
//     the agent picker stay usable.
//
// The shipped scripts are loaded verbatim (page.addScriptTag) and fed a stubbed
// fetch that behaves like the resolver. Runs under `js-dom.config.ts`.

const CHAT_TRANSPORT_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/chat-transport.js',
);
const CHAT_COMPONENTS_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/chat-components.js',
);
const CHAT_HOST_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/chat-host.js',
);
const CHAT_STREAM_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/chat-stream.js',
);
const CHAT_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/chat.js',
);

// Two rail rows: one resumable conversation, one recorded run opened in the
// workspace. Both carry data-id; the workspace highlights either kind by id.
const RAIL = `
<li data-action="resume-session" data-id="conv-1" data-agent="a1" data-origin="manual" data-testid="session-row">
  <span class="font-medium text-sm">Alpha</span>
</li>
<li data-action="open-run" data-id="run-1" data-agent="a2" data-origin="extraction" data-testid="run-row">
  <span class="font-medium text-sm">Extraction</span>
</li>`;

const SKELETON = `<!doctype html>
<html>
<head><meta charset="utf-8" /><style>.hidden { display: none !important; }</style></head>
<body>
<div id="chat-root" data-conv="" data-conv-started="" data-prompt="">
  <aside id="chat-rail" aria-label="Sessions">
    <div id="chat-rail-resize" role="separator" aria-orientation="vertical" aria-label="Resize session list"></div>
    <select id="chat-origin-filter" aria-label="Filter sessions by type"><option value="">All types</option></select>
    <div id="chat-rail-list">${RAIL}</div>
  </aside>
  <div>
    <div id="chat-run-status" class="memory-run-status hidden" role="status" aria-live="polite"></div>
    <div data-testid="chat-agent-header">
      <div id="chat-header-icon"></div>
      <div>
        <h2 id="chat-header-title">Chat with Memory</h2>
        <p id="chat-header-desc" class="hidden"></p>
      </div>
    </div>
    <div id="chat-log">
      <div id="chat-empty">
        <select id="chat-agent" aria-label="Agent">
          <option value="a1" data-description="Tester agent" data-icon="" data-color="" data-warn="">Tester</option>
          <option value="a2" data-description="" data-icon="" data-color="" data-warn="">Extraction Agent</option>
        </select>
      </div>
      <div id="chat-not-found" data-testid="chat-not-found" class="hidden">Session not found</div>
      <div id="chat-session-start" data-testid="chat-session-start" class="hidden">
        <time id="chat-session-start-time"></time>
      </div>
      <div id="chat-todos" class="hidden"></div>
      <div id="chat-messages"></div>
    </div>
    <div>
      <div id="chat-queue" class="memory-queue hidden" aria-live="polite"></div>
      <div id="chat-readonly" data-testid="chat-readonly" class="hidden">
        <span data-testid="chat-readonly-origin" id="chat-readonly-origin"></span>
        <span data-testid="chat-readonly-agent" id="chat-readonly-agent"></span>
        <button type="button" data-action="start-new-chat" data-testid="chat-readonly-new-chat">Start a new chat</button>
      </div>
      <form id="chat-form">
        <textarea id="chat-input" rows="1" aria-label="Message"></textarea>
        <button id="chat-send" type="submit" aria-label="Send">Send</button>
        <span id="chat-stop" class="hidden shrink-0"><button type="button" aria-label="Stop generating">Stop</button></span>
      </form>
    </div>
  </div>
</div>
</body>
</html>`;

type Payload = Record<string, unknown>;

const CONVERSATION: Payload = {
  kind: 'conversation',
  can_compose: true,
  origin: 'manual',
  agent_id: 'a1',
  agent_name: 'Tester',
  created_at: '2026-11-20T10:00:00Z',
  items: [{ kind: 'message', role: 'user', content: { text: 'hello from the conversation' } }],
  pending_approvals: [],
};

const RUN: Payload = {
  kind: 'run',
  can_compose: false,
  origin: 'extraction',
  agent_id: 'a2',
  agent_name: 'Extraction Agent',
  created_at: '2026-11-21T09:30:00Z',
  items: [{ kind: 'message', role: 'user', content: { text: 'hello from the run' } }],
  pending_approvals: [],
};

interface Boot {
  initialPath: string;
  history: Record<string, Payload | 404>;
}

// boot serves the skeleton as the document and the resolver payloads for
// /api/sessions/<id>/history, then loads the shipped scripts verbatim (init
// runs on load and opens the URL's session).
async function boot(page: Page, { initialPath, history }: Boot): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));

  await page.route('http://memory.test/**', (route) => {
    const req = route.request();
    const url = new URL(req.url());
    if (req.resourceType() === 'document') {
      return route.fulfill({ contentType: 'text/html', body: SKELETON });
    }
    const m = url.pathname.match(/^\/api\/sessions\/([^/]+)\/history$/);
    if (m) {
      const payload = history[decodeURIComponent(m[1])];
      if (payload === undefined || payload === 404) {
        return route.fulfill({
          status: 404,
          contentType: 'application/json',
          body: JSON.stringify({ error: 'session not found' }),
        });
      }
      return route.fulfill({
        contentType: 'application/json',
        body: JSON.stringify(payload),
      });
    }
    if (url.pathname.startsWith('/partial/')) {
      return route.fulfill({ contentType: 'text/html', body: '' });
    }
    return route.fulfill({ contentType: 'application/json', body: '[]' });
  });

  await page.goto(`http://memory.test${initialPath}`);

  await page.evaluate(() => {
    const w = window as unknown as { MemoryApp: unknown };
    w.MemoryApp = { toast: () => {} };
  });
  await page.addScriptTag({ path: CHAT_TRANSPORT_JS });
  await page.addScriptTag({ path: CHAT_COMPONENTS_JS });
  await page.addScriptTag({ path: CHAT_HOST_JS });
  await page.addScriptTag({ path: CHAT_STREAM_JS });
  await page.addScriptTag({ path: CHAT_JS });

  return errors;
}

function transcriptText(page: Page): Promise<string> {
  return page.evaluate(() => document.getElementById('chat-messages')?.textContent ?? '');
}

test.describe('canonical session URL (2.6)', () => {
  test('?c= opens the conversation and rewrites to ?s=', async ({ page }) => {
    const errors = await boot(page, {
      initialPath: '/chat?c=conv-1',
      history: { 'conv-1': CONVERSATION, 'run-1': RUN },
    });

    await expect.poll(() => transcriptText(page)).toContain('hello from the conversation');
    await expect.poll(() => page.url()).toBe('http://memory.test/chat?s=conv-1');
    expect(errors).toEqual([]);
  });

  test('?run= opens the recorded run and rewrites to ?s=', async ({ page }) => {
    const errors = await boot(page, {
      initialPath: '/chat?run=run-1',
      history: { 'conv-1': CONVERSATION, 'run-1': RUN },
    });

    await expect.poll(() => transcriptText(page)).toContain('hello from the run');
    await expect.poll(() => page.url()).toBe('http://memory.test/chat?s=run-1');
    expect(errors).toEqual([]);
  });

  test('?s= opens the session and stays canonical', async ({ page }) => {
    const errors = await boot(page, {
      initialPath: '/chat?s=conv-1',
      history: { 'conv-1': CONVERSATION, 'run-1': RUN },
    });

    await expect.poll(() => transcriptText(page)).toContain('hello from the conversation');
    await expect.poll(() => page.url()).toBe('http://memory.test/chat?s=conv-1');
    expect(errors).toEqual([]);
  });
});

test.describe('a run is a record (2.7)', () => {
  test('no composer, the run names its agent and origin, start-new-chat opens a fresh chat with it', async ({
    page,
  }) => {
    const errors = await boot(page, {
      initialPath: '/chat?s=run-1',
      history: { 'conv-1': CONVERSATION, 'run-1': RUN },
    });

    // The transcript renders, the composer is withheld and the record bar names
    // the origin and the run's own agent.
    await expect.poll(() => transcriptText(page)).toContain('hello from the run');
    await expect(page.locator('#chat-form')).toBeHidden();
    await expect(page.locator('#chat-readonly')).toBeVisible();
    await expect(page.locator('#chat-readonly-origin')).toHaveText(/Extraction run/);
    await expect(page.locator('#chat-readonly-agent')).toHaveText(/Extraction Agent/);
    await expect(page.locator('#chat-header-title')).toHaveText('Extraction Agent');
    await expect(page.locator('#chat-header-desc')).toHaveText('Extraction run');
    // The row is the active one and the URL stays canonical.
    await expect(page.locator('[data-action="open-run"][data-id="run-1"]')).toHaveAttribute(
      'data-active',
      'true',
    );
    expect(page.url()).toBe('http://memory.test/chat?s=run-1');

    // The explicit exit: a fresh chat with the record's agent, composer back,
    // record bar gone, no session in the URL.
    await page.locator('[data-action="start-new-chat"]').click();
    await expect(page.locator('#chat-form')).toBeVisible();
    await expect(page.locator('#chat-readonly')).toBeHidden();
    await expect(page.locator('#chat-agent')).toHaveValue('a2');
    await expect(page.locator('[data-active="true"]')).toHaveCount(0);
    await expect.poll(() => page.url()).toBe('http://memory.test/chat');

    expect(errors).toEqual([]);
  });
});

test.describe('unknown session (2.8)', () => {
  test('renders not-found and leaves the rail and picker usable', async ({ page }) => {
    const errors = await boot(page, {
      initialPath: '/chat?s=ghost',
      history: { 'conv-1': CONVERSATION, 'run-1': RUN },
    });

    await expect.poll(() => page.locator('#chat-not-found').isVisible()).toBe(true);
    // The rail and the picker are untouched, and the composer still works for a
    // fresh chat — a stale id is not an outage.
    await expect(page.locator('[data-action="resume-session"][data-id="conv-1"]')).toBeVisible();
    await expect(page.locator('[data-action="open-run"][data-id="run-1"]')).toBeVisible();
    await expect(page.locator('#chat-agent option')).toHaveCount(2);
    await expect(page.locator('#chat-form')).toBeVisible();

    // Picking a real session recovers in place.
    await page.locator('[data-action="resume-session"][data-id="conv-1"]').click();
    await expect.poll(() => transcriptText(page)).toContain('hello from the conversation');
    await expect(page.locator('#chat-not-found')).toBeHidden();
    await expect.poll(() => page.url()).toBe('http://memory.test/chat?s=conv-1');

    expect(errors).toEqual([]);
  });
});

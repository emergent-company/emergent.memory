import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic, gateway-free spec pinning the onMeta conversation-adoption
// invariant (#1283, a follow-up to #1278).
//
// chat.js's `onMeta` adopts `evt.conversationId` unconditionally: a meta frame
// rebinds the pane's scope, and updateUrl() rewrites ?s= with it. That is only
// safe because openSession() aborts the in-flight turn BEFORE it starts reading
// the new session — a meta frame from a turn that belonged to the previous
// scope must never land in the newly opened one. Nothing else guards it: the
// chat page does not pass MemoryChatHost's optional `isAborted` hook.
//
// This spec makes that invariant observable. It starts a real turn from a fresh
// chat through the shipped submit → chat-stream → chat-transport path, has the
// turn's meta frame adopt `turn-conv` (the normal, desired behaviour), then
// opens `other-conv` while the turn's stream is still open. The stubbed /api/chat
// fetch models a real fetch: aborting the turn's signal errors its body, so the
// late meta frame cannot be delivered. Swap off the `aborter.abort()` in
// openSession() and the stream stays live, the late frame is read, onMeta
// re-adopts `turn-conv`, and the URL/scope assertions below go red.
//
// The shipped scripts are loaded verbatim (page.addScriptTag), dependencies
// first, and driven with a stubbed fetch + EventSource. No gateway, no auth.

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

const TURN_CONV = 'turn-conv';
const OTHER_CONV = 'other-conv';

// The served /chat shell: a fresh chat (no ?s=, no data-conv) plus everything
// chat.js init() binds. `.hidden` stands in for the Tailwind utility so the
// composer's streaming transitions are real visibility changes.
const SKELETON = `<!doctype html>
<html>
<head><meta charset="utf-8" /><style>.hidden { display: none !important; }</style></head>
<body>
<div id="chat-root" data-conv="" data-conv-started="" data-prompt="">
  <aside id="chat-rail" aria-label="Sessions">
    <div id="chat-rail-resize" role="separator" aria-orientation="vertical" aria-label="Resize session list"></div>
    <select id="chat-origin-filter" aria-label="Filter sessions by type"><option value="">All types</option></select>
    <div id="chat-rail-list"></div>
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
        </select>
      </div>
      <div id="chat-not-found" data-testid="chat-not-found" class="hidden">Session not found</div>
      <div id="chat-todos" class="hidden"></div>
      <div id="chat-messages"></div>
    </div>
    <div>
      <div id="chat-queue" class="memory-queue hidden" aria-live="polite"></div>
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

function history(label: string): Payload {
  return {
    kind: 'conversation',
    can_compose: true,
    origin: 'manual',
    agent_id: 'a1',
    agent_name: 'Tester',
    created_at: '2026-11-20T10:00:00Z',
    items: [{ kind: 'message', role: 'user', content: { text: label } }],
    pending_approvals: [],
  };
}

interface StubWindow {
  fetch: typeof fetch;
  __chatReady: boolean;
  __chatAborted: boolean;
  __chatPayloads: Array<Record<string, unknown> | null>;
  __emitChat?: (frame: unknown) => void;
}

// boot serves the shell, installs the stubs (a controllable /api/chat stream
// whose body errors — like a real fetch — when the turn's signal aborts), then
// loads the shipped scripts verbatim. init() runs on load, on the fresh chat.
async function boot(page: Page): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));

  await page.route('http://memory.test/**', (route) =>
    route.fulfill({ contentType: 'text/html', body: SKELETON }),
  );
  await page.goto('http://memory.test/chat');

  await page.evaluate(
    ({ turnConv, otherConv, turnHistory, otherHistory }) => {
      const w = window as unknown as StubWindow;
      w.__chatReady = false;
      w.__chatAborted = false;
      w.__chatPayloads = [];

      w.fetch = ((url: RequestInfo | URL, init?: RequestInit) => {
        const u = String(url);
        if (u === '/api/chat') {
          w.__chatPayloads.push(
            init && init.body ? (JSON.parse(String(init.body)) as Record<string, unknown>) : null,
          );
          const signal = init && init.signal;
          const encoder = new TextEncoder();
          let controller: ReadableStreamDefaultController<Uint8Array> | null = null;
          const body = new ReadableStream<Uint8Array>({
            start(c) {
              controller = c;
              w.__chatReady = true;
              w.__emitChat = (frame: unknown) => {
                const bytes = encoder.encode('data: ' + JSON.stringify(frame) + '\n\n');
                if (!controller) throw new Error('chat stream has no controller');
                controller.enqueue(bytes);
              };
              // A real fetch cancels/errors the response body when its signal is
              // aborted; model that so a stopped turn cannot deliver more frames.
              if (signal) {
                signal.addEventListener('abort', () => {
                  w.__chatAborted = true;
                  try {
                    if (controller) {
                      controller.error(new DOMException('The turn was aborted.', 'AbortError'));
                    }
                  } catch (e) {
                    /* already errored/closed */
                  }
                });
              }
            },
          });
          return Promise.resolve({ ok: true, status: 200, body } as unknown as Response);
        }
        const m = /^\/api\/sessions\/([^/]+)\/history$/.exec(u);
        if (m) {
          const id = decodeURIComponent(m[1]);
          const payload = id === turnConv ? turnHistory : id === otherConv ? otherHistory : null;
          if (!payload) {
            return Promise.resolve(
              new Response(JSON.stringify({ error: 'session not found' }), {
                status: 404,
                headers: { 'Content-Type': 'application/json' },
              }),
            );
          }
          return Promise.resolve(
            new Response(JSON.stringify(payload), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            }),
          );
        }
        if (u.indexOf('/partial/') === 0) {
          return Promise.resolve(new Response('', { status: 200 }));
        }
        return Promise.resolve(new Response('[]', { status: 200 }));
      }) as typeof fetch;

      // chat.js subscribes the adopted conversation to its durable push channel
      // (EventSource). The test only needs the constructor + close().
      function FakeEventSource(this: { url: string; close: () => void }, url: string) {
        this.url = String(url);
        this.close = () => {};
      }
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      (w as any).EventSource = FakeEventSource;
    },
    {
      turnConv: TURN_CONV,
      otherConv: OTHER_CONV,
      turnHistory: history('hello from the turn conversation'),
      otherHistory: history('hello from the other conversation'),
    },
  );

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

// emitChatFrame pushes one SSE frame into the turn's still-open /api/chat
// stream. Returns false when the frame could not be delivered because the
// stream was already aborted/errored (the guard doing its job).
async function emitChatFrame(page: Page, frame: unknown): Promise<boolean> {
  return page.evaluate((f) => {
    const w = window as unknown as StubWindow;
    if (!w.__emitChat) return false;
    try {
      w.__emitChat(f);
      return true;
    } catch (e) {
      return false;
    }
  }, frame);
}

test.describe('onMeta conversation adoption is scoped to the turn that owns it (#1283)', () => {
  test('a late meta frame from an aborted turn cannot rebind the newly opened session', async ({
    page,
  }) => {
    const errors = await boot(page);

    // Start a turn from the fresh chat. The first request carries no
    // conversation id; the server assigns one moments later via the meta frame.
    await page.locator('#chat-input').fill('first turn');
    await page.locator('#chat-send').click();
    await expect.poll(() => page.evaluate(() => (window as unknown as StubWindow).__chatReady)).toBe(
      true,
    );
    expect(
      await page.evaluate(() => (window as unknown as StubWindow).__chatPayloads[0]),
    ).not.toHaveProperty('conversationId');

    // Sanity: the live meta frame DOES adopt a brand-new conversation. Without
    // this half the spec would pass vacuously if onMeta never ran at all.
    expect(await emitChatFrame(page, { type: 'meta', conversationId: TURN_CONV })).toBe(true);
    await expect.poll(() => page.url()).toBe(`http://memory.test/chat?s=${TURN_CONV}`);

    // Open another session while the turn's stream is still delivering frames.
    // This is the same entry point the rail's resume-session click uses.
    await page.evaluate(
      (id) =>
        (
          window as unknown as {
            MemoryChat: { openSession: (session: string) => Promise<boolean> };
          }
        ).MemoryChat.openSession(id),
      OTHER_CONV,
    );

    await expect.poll(() => transcriptText(page)).toContain('hello from the other conversation');
    await expect.poll(() => page.url()).toBe(`http://memory.test/chat?s=${OTHER_CONV}`);

    // The abort is the guard: openSession aborted the in-flight turn before
    // reading the new session, so its stream can no longer deliver frames.
    await expect
      .poll(() => page.evaluate(() => (window as unknown as StubWindow).__chatAborted))
      .toBe(true);
    expect(await emitChatFrame(page, { type: 'meta', conversationId: TURN_CONV })).toBe(false);

    // The late frame did not change the scope — neither the URL nor the panel.
    expect(page.url()).toBe(`http://memory.test/chat?s=${OTHER_CONV}`);
    expect(await transcriptText(page)).toContain('hello from the other conversation');

    // A follow-up turn is threaded to the session the reader opened, proving
    // activeSessionId itself stayed on OTHER_CONV (not just the URL string).
    await expect(page.locator('#chat-send')).toBeVisible();
    await page.locator('#chat-input').fill('second turn');
    await page.locator('#chat-send').click();
    await expect
      .poll(() => page.evaluate(() => (window as unknown as StubWindow).__chatPayloads.length))
      .toBe(2);
    expect(
      await page.evaluate(() => (window as unknown as StubWindow).__chatPayloads[1]),
    ).toMatchObject({ conversationId: OTHER_CONV });

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

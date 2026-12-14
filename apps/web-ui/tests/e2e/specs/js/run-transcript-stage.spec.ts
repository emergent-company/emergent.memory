import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic DOM-level spec for a RECORDED pipeline transcript (an extraction run)
// opened in the chat workspace.
//
// The extraction worker writes its stage prompts and stage answers as run
// messages that carry their provenance in the content — `stage` (who produced
// the text) and `stage_kind` (`prompt` / `output` / `error` / `header`) — and the
// gateway's run-history route forwards it. This spec pins what the transcript
// does with it, on the shipped scripts, with a stubbed API:
//
//   1. a stage's INPUT is not a "You" bubble: the operator never typed the
//      document prompt, so it renders as a collapsed, stage-labelled card;
//   2. an assistant stage message is attributed to its STAGE, and the run's own
//      agent (not the selected chat agent) heads the pane;
//   3. no label markup leaks into the text (`**EntityProcessor** · …` rendered
//      literally, and the history renderer's first-line heuristic turned it into
//      a Thinking block containing nothing but the label);
//   4. the pane URL names the run, and that URL reopens the transcript — a run is
//      not a conversation, so `?c=` cannot carry it.

const CHAT_TRANSPORT_JS = path.resolve(__dirname, '../../../../gateway/webui/static/js/chat-transport.js');
const CHAT_COMPONENTS_JS = path.resolve(__dirname, '../../../../gateway/webui/static/js/chat-components.js');
const CHAT_HOST_JS = path.resolve(__dirname, '../../../../gateway/webui/static/js/chat-host.js');
const CHAT_STREAM_JS = path.resolve(__dirname, '../../../../gateway/webui/static/js/chat-stream.js');
const CHAT_JS = path.resolve(__dirname, '../../../../gateway/webui/static/js/chat.js');

const RUN_ID = 'run-extract-1';
const RUN_AGENT = 'Extraction';
const HEADER_TEXT = 'Extraction job job-1 · document doc-1';
const PROMPT_TEXT = 'Extract ONLY these types: Person, Project\n\nThe quarterly report body follows …';

// The transcript as the recorder writes it: a run header, the stage's prompt,
// then the stage's answer. Every message carries stage provenance.
const RUN_ITEMS = [
  {
    kind: 'message',
    role: 'user',
    content: { text: HEADER_TEXT, stage: RUN_AGENT, stage_kind: 'header' },
    step_number: 1,
    created_at: '2026-11-04T09:00:00.000Z',
  },
  {
    kind: 'message',
    role: 'user',
    content: { text: PROMPT_TEXT, stage: 'EntityExtractor', stage_kind: 'prompt' },
    step_number: 2,
    created_at: '2026-11-04T09:00:01.000Z',
  },
  {
    kind: 'message',
    role: 'assistant',
    content: {
      html: '<p>Processed 55 entities with temp_ids</p>',
      stage: 'EntityProcessor',
      stage_kind: 'output',
    },
    step_number: 3,
    created_at: '2026-11-04T09:00:02.000Z',
  },
  {
    kind: 'message',
    role: 'assistant',
    content: {
      html: '<p>quota exceeded</p>',
      stage: 'EntityExtractor',
      stage_kind: 'error',
    },
    step_number: 4,
    created_at: '2026-11-04T09:00:03.000Z',
  },
];

const CHAT_SKELETON = `<!doctype html>
<html>
<head><meta charset="utf-8" /><style>.hidden { display: none !important; }</style></head>
<body>
<div id="chat-root">
  <aside id="chat-rail">
    <div id="chat-rail-resize" role="separator" aria-orientation="vertical" aria-label="Resize session list"></div>
    <select id="chat-origin-filter" aria-label="Filter sessions by type"><option value="">All types</option></select>
    <div id="chat-rail-list">
      <div data-action="open-run" data-id="${RUN_ID}" data-agent="" data-origin="extraction">Extraction job</div>
    </div>
  </aside>
  <div>
    <div>
      <div id="chat-header-icon"></div>
      <div>
        <div id="chat-header-title">Tester</div>
        <div id="chat-header-desc">The selected chat agent</div>
      </div>
      <div id="chat-run-status" class="memory-run-status hidden" role="status" aria-live="polite"></div>
    </div>
    <div id="chat-log">
      <div id="chat-empty">
        <select id="chat-agent" aria-label="Agent">
          <option value="a1" data-description="The selected chat agent" data-icon="" data-color="" data-warn="">Tester</option>
        </select>
      </div>
      <div id="chat-todos" class="hidden"></div>
      <div id="chat-messages"></div>
    </div>
    <div>
      <div id="chat-queue" class="memory-queue hidden" aria-live="polite"></div>
      <div id="chat-readonly" data-testid="chat-readonly" class="hidden">
        <span id="chat-readonly-origin" data-testid="chat-readonly-origin"></span>
        <span id="chat-readonly-agent" data-testid="chat-readonly-agent"></span>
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

async function installStubs(page: Page): Promise<void> {
  await page.evaluate(
    ({ runId, agentName, runItems }) => {
      const w = window as unknown as { fetch: (url: unknown) => Promise<Response>; EventSource: unknown };
      w.fetch = function (url) {
        const u = String(url);
        // The one resolver declares the kind, the origin and the composing
        // right; this is a record, so the composer is withheld.
        if (u.indexOf('/api/sessions/' + runId + '/history') !== -1) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                conversation_id: runId,
                kind: 'run',
                can_compose: false,
                origin: 'extraction',
                agent_id: 'a1',
                agent_name: agentName,
                created_at: '2026-11-04T09:00:00.000Z',
                items: runItems,
                pending_approvals: [],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } },
            ),
          );
        }
        if (u.indexOf('/partial/') === 0) return Promise.resolve(new Response('', { status: 200 }));
        return Promise.resolve(new Response('[]', { status: 200 }));
      };
      function FakeEventSource(this: { close: () => void }) {
        this.close = function () {};
      }
      w.EventSource = FakeEventSource;
    },
    { runId: RUN_ID, agentName: RUN_AGENT, runItems: RUN_ITEMS },
  );
}

async function loadChatSurface(page: Page): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));
  await page.addScriptTag({ path: CHAT_TRANSPORT_JS });
  await page.addScriptTag({ path: CHAT_COMPONENTS_JS });
  await page.addScriptTag({ path: CHAT_HOST_JS });
  await page.addScriptTag({ path: CHAT_STREAM_JS });
  await page.addScriptTag({ path: CHAT_JS });
  return errors;
}

test.describe('recorded pipeline transcript in the chat workspace', () => {
  test('labels stage messages, attributes them to the run agent, and drops the label markup', async ({ page }) => {
    // A real HTTP origin is required for the URL half: about:blank's opaque
    // origin makes history.replaceState refuse the normalized /chat?run= URL.
    await page.route('http://memory.test/**', (route) =>
      route.fulfill({ contentType: 'text/html', body: CHAT_SKELETON }),
    );
    await page.goto('http://memory.test/chat');
    await installStubs(page);
    const errors = await loadChatSurface(page);

    await page.locator(`[data-action="open-run"][data-id="${RUN_ID}"]`).click();
    await expect(page.locator(`[data-action="open-run"][data-id="${RUN_ID}"]`)).toHaveAttribute('data-active', 'true');

    const messages = page.locator('#chat-messages');
    // Both stage inputs (the run header and the stage prompt) render as
    // stage-labelled cards, not "You" bubbles: the operator typed neither.
    await expect(messages.locator('.memory-stage-input')).toHaveCount(2);
    await expect(messages.locator('.chat-end')).toHaveCount(0);
    await expect(messages.locator('.memory-stage-input').first()).toContainText(RUN_AGENT);
    await expect(messages.locator('.memory-stage-input').nth(1)).toContainText('EntityExtractor');
    await expect(messages.locator('.memory-stage-input').nth(1)).toContainText('prompt');

    // The stage answer is attributed to the stage that produced it.
    const answer = messages.locator('.chat-start').filter({ hasText: 'Processed 55 entities' });
    await expect(answer.locator('.chat-header')).toHaveText('EntityProcessor');
    await expect(answer.locator('.memory-md')).toContainText('Processed 55 entities');

    // A stage failure states its kind in the bubble header — not as markup in
    // the text, and not as a synthetic Thinking block.
    const failed = messages.locator('.chat-start').filter({ hasText: 'quota exceeded' });
    await expect(failed.locator('.chat-header')).toHaveText('EntityExtractor · error');

    // No synthetic Thinking block: a stage label is provenance, never
    // chain-of-thought, and the recorded text is the answer itself.
    await expect(messages.locator('.memory-thinking')).toHaveCount(0);

    // The label never leaks into the rendered text as markdown.
    await expect(messages).not.toContainText('**');

    // The pane is headed by the RUN's agent — not the selected chat agent — and
    // its subtitle states the record's origin.
    await expect(page.locator('#chat-header-title')).toHaveText(RUN_AGENT);
    await expect(page.locator('#chat-header-desc')).toHaveText('Extraction run');

    // The URL names the session in the one canonical spelling.
    await expect.poll(() => page.evaluate(() => window.location.search)).toContain(
      `s=${RUN_ID}`,
    );

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a stage prompt stays inspectable whole behind its card', async ({ page }) => {
    await page.route('http://memory.test/**', (route) =>
      route.fulfill({ contentType: 'text/html', body: CHAT_SKELETON }),
    );
    await page.goto('http://memory.test/chat');
    await installStubs(page);
    const errors = await loadChatSurface(page);

    await page.locator(`[data-action="open-run"][data-id="${RUN_ID}"]`).click();

    const promptCard = page.locator('#chat-messages .memory-stage-input').nth(1);
    // Collapsed by default: the card must not dump the document into the
    // transcript, but the whole prompt is there when asked for.
    await expect(promptCard.locator('pre')).toBeHidden();
    await promptCard.locator('.memory-badge-toggle').click();
    await expect(promptCard.locator('pre')).toBeVisible();
    await expect(promptCard.locator('pre')).toHaveText(PROMPT_TEXT);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a run withholds the composer and Start a new chat opens a fresh chat with its agent', async ({
    page,
  }) => {
    // A record accepts no turn, so the composer is withheld rather than
    // silently abandoning the record on submit. Leaving is an explicit action,
    // and the fresh chat keeps the record's agent instead of the picker's
    // lingering selection.
    await page.route('http://memory.test/**', (route) =>
      route.fulfill({ contentType: 'text/html', body: CHAT_SKELETON }),
    );
    await page.goto('http://memory.test/chat');
    await installStubs(page);
    await loadChatSurface(page);

    await page.locator(`[data-action="open-run"][data-id="${RUN_ID}"]`).click();
    await expect(page.locator('#chat-header-title')).toHaveText(RUN_AGENT);

    // No composer over a record: the read-only bar names it and offers the exit.
    await expect(page.locator('#chat-form')).toBeHidden();
    await expect(page.locator('#chat-readonly')).toBeVisible();
    await expect(page.locator('#chat-readonly-agent')).toContainText(RUN_AGENT);
    await expect(page.locator('#chat-readonly-origin')).toContainText('Extraction run');

    await page.locator('[data-action="start-new-chat"]').click();

    await expect(page.locator('#chat-form')).toBeVisible();
    await expect(page.locator('#chat-readonly')).toBeHidden();
    await expect(page.locator('#chat-header-title')).toHaveText('Tester');
    await expect(page.locator('#chat-header-desc')).toBeVisible();
    await expect(page.locator('#chat-header-desc')).toHaveText('The selected chat agent');
    await expect.poll(() => page.evaluate(() => window.location.search)).not.toContain('s=');
  });

  test('a failed run_end renders the durable failure banner with its error message', async ({
    page,
  }) => {
    const FAILURE_MSG = 'openai-compatible: endpoint returned 400 (model=deepseek-v4-flash)';
    await page.route('http://memory.test/**', (route) =>
      route.fulfill({ contentType: 'text/html', body: CHAT_SKELETON }),
    );
    await page.goto('http://memory.test/chat');
    await page.evaluate(
      ({ runId, failureMsg }) => {
        const w = window as unknown as {
          fetch: (url: unknown) => Promise<Response>;
          EventSource: unknown;
          MemoryChatDebug?: boolean;
        };
        // Durable failure banner: debug run markers stay off.
        w.MemoryChatDebug = false;
        w.fetch = function (url) {
          const u = String(url);
          if (u.indexOf('/api/sessions/' + runId + '/history') !== -1) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  conversation_id: runId,
                  kind: 'run',
                  can_compose: false,
                  origin: 'extraction',
                  agent_id: 'a1',
                  agent_name: 'Runner',
                  created_at: '2026-11-04T09:00:00.000Z',
                  items: [
                    {
                      kind: 'message',
                      run_id: runId,
                      step_number: 1,
                      created_at: '2026-11-04T09:00:01.000Z',
                      role: 'assistant',
                      content: { text: 'Processed 55 entities' },
                    },
                    {
                      kind: 'run_end',
                      run_id: runId,
                      step_number: 10,
                      created_at: '2026-11-04T09:00:05.000Z',
                      completed_at: '2026-11-04T09:00:05.000Z',
                      run_status: 'failed',
                      error_message: failureMsg,
                    },
                  ],
                  pending_approvals: [],
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } },
              ),
            );
          }
          if (u.indexOf('/partial/') === 0) return Promise.resolve(new Response('', { status: 200 }));
          return Promise.resolve(new Response('[]', { status: 200 }));
        };
        function FakeEventSource(this: { close: () => void }) {
          this.close = function () {};
        }
        w.EventSource = FakeEventSource;
      },
      { runId: RUN_ID, failureMsg: FAILURE_MSG },
    );
    const errors = await loadChatSurface(page);

    await page.locator(`[data-action="open-run"][data-id="${RUN_ID}"]`).click();

    const markers = page.locator('#chat-messages .memory-run-marker');
    const banner = page.locator('#chat-messages .memory-run-marker-failure');
    await expect(banner).toBeVisible();
    await expect(banner).toContainText('Run failed');
    await expect(banner).toContainText(FAILURE_MSG);
    await expect(markers).toHaveAttribute('role', 'alert');
    // With debug markers off the failed run_end is the only run boundary shown.
    await expect(markers).toHaveCount(1);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('the pane URL reopens the run transcript', async ({ page }) => {
    await page.route('http://memory.test/**', (route) =>
      route.fulfill({ contentType: 'text/html', body: CHAT_SKELETON }),
    );
    await page.goto(`http://memory.test/chat?run=${RUN_ID}`);
    await installStubs(page);
    const errors = await loadChatSurface(page);

    // No click: the deep link alone must restore the transcript.
    const messages = page.locator('#chat-messages');
    await expect(messages.locator('.memory-stage-input')).toHaveCount(2);
    await expect(page.locator('#chat-header-title')).toHaveText(RUN_AGENT);
    await expect(page.locator(`[data-action="open-run"][data-id="${RUN_ID}"]`)).toHaveAttribute('data-active', 'true');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

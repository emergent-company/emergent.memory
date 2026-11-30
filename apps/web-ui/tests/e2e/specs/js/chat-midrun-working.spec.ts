import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic, gateway-free wiring spec for chat.js's client state machine on a
// mid-run page open.
//
// A /chat?c=<id> page opened while an agent run is already in flight must show
// an agent "working" bubble (data-memory-working + .memory-typing), a working
// header indicator (#chat-run-status), and a busy composer (stop shown, send
// hidden) — and it must release/unfreeze the composer when the run completes.
// There is no other JS test for chat.js's resume/client state machine (the
// a2ui spec only drives chat-components.js's renderer in isolation), so this is
// the regression guard for that behavior.
//
// No gateway, no memory API, no Zitadel, no `.env.e2e` — runs in CI. The shipped
// scripts are loaded verbatim (dependencies first: chat-transport.js before the
// engine that resolves it) into a bare page and fed a stubbed fetch + EventSource.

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

const CONV_ID = 'conv-1';
const RUN_ID = 'r1';
const T0 = '2026-09-30T10:00:00.000Z';
const T1 = '2026-09-30T10:00:05.000Z';
const T2 = '2026-09-30T10:00:30.000Z';

// Timeline items are loosely-shaped server records; only the fields chat.js
// reads matter for the stub.
type HistoryItem = Record<string, unknown>;

// A run-scope transcript: runTimelineItems emits only message/tool_call items,
// never run_start/run_end — so its newest-run status is always absent and the
// refresh-reported bucket is the only authority on whether the run is active.
const RUN_ITEMS: HistoryItem[] = [
  { kind: 'message', role: 'user', content: { text: 'do the thing' }, step_number: 1, created_at: T0 },
  { kind: 'message', role: 'agent', content: { text: 'working on it' }, step_number: 2, created_at: T1 },
  {
    kind: 'tool_call',
    id: 'c1',
    tool_name: 'entity-query',
    tool_status: 'completed',
    tool_input: {},
    tool_output: {},
    step_number: 3,
    created_at: T1,
  },
];

// A mid-run open: run_start (working), one completed tool step, and a run_end
// that still reports "working" with no completed_at.
const WORKING_ITEMS: HistoryItem[] = [
  { kind: 'run_start', run_id: 'r1', run_status: 'working', run_model: 'm', created_at: T0 },
  {
    kind: 'tool_call',
    id: 'c1',
    tool_name: 'entity-query',
    tool_status: 'completed',
    tool_input: {},
    tool_output: {},
    step_number: 1,
    created_at: T1,
  },
  { kind: 'run_end', run_id: 'r1', run_status: 'working', created_at: T0, completed_at: null },
];

// The same run, now stopped: run_end flips to completed with a completed_at.
const COMPLETED_ITEMS: HistoryItem[] = [
  { kind: 'run_start', run_id: 'r1', run_status: 'working', run_model: 'm', created_at: T0 },
  {
    kind: 'tool_call',
    id: 'c1',
    tool_name: 'entity-query',
    tool_status: 'completed',
    tool_input: {},
    tool_output: {},
    step_number: 1,
    created_at: T1,
  },
  { kind: 'run_end', run_id: 'r1', run_status: 'completed', created_at: T0, completed_at: T2 },
];

// A pending ask_user tool_call whose output carries the question id, so the
// transcript renderer (chat-components.js → renderHistoryQuestion) renders it
// as an inline interactive question card. This is the history shape the #1272
// regression test drives: the card renders INLINE in #chat-messages, not in a
// dock fragment.
const ASKED_QUESTION_ITEM: HistoryItem = {
  kind: 'tool_call',
  id: 'c2',
  tool_name: 'ask_user',
  tool_status: 'awaiting_confirmation',
  tool_input: {
    question: 'Proceed?',
    interaction_type: 'buttons',
    options: [
      { label: 'Yes', value: 'yes' },
      { label: 'No', value: 'no' },
    ],
  },
  tool_output: { question_id: 'q1' },
  step_number: 2,
  created_at: T1,
};

// A mid-run open with the run parked on an unanswered ask_user question.
const PARKED_QUESTION_ITEMS: HistoryItem[] = [...WORKING_ITEMS, ASKED_QUESTION_ITEM];

// The stub globals chat.js interacts with on this surface.
interface FakeEventSource {
  url: string;
  onmessage: ((ev: { data: string }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
  closed: boolean;
  close: () => void;
}

interface StubWindow {
  __eventsources: FakeEventSource[];
  __historyItems: unknown[];
  __runHistoryItems: unknown[];
  __fetchCalls: string[];
  fetch: (url: unknown) => Promise<Response>;
}

// The bare DOM skeleton mirrors chat.templ's ids that chat.js init()/resume
// path depends on. The `.hidden { display: none !important; }` rule stands in
// for Tailwind's utility (absent in a bare page) so visibility assertions on
// the composer/status actually reflect the `hidden` class toggles.
const SKELETON = `<!doctype html>
<html>
<head>
<meta charset="utf-8" />
<style>
.hidden { display: none !important; }
.memory-typing { display: inline-flex; align-items: center; gap: 4px; min-width: 1rem; min-height: 1rem; }
/* Mirror the transcript motion rules from webui/css/app.css (this harness
   loads no stylesheet) so the entrance-animation state is observable: rows
   animate in on first paint, and a settled row (a rebuild of content already
   on screen) does not. */
@keyframes memTestRise { from { opacity: 0; transform: translateY(4px); } to { opacity: 1; transform: translateY(0); } }
.memory-rise { animation: memTestRise 0.28s ease both; }
.memory-rise.memory-rise-settled { animation: none; }
</style>
</head>
<body>
<div id="chat-root" data-conv="${CONV_ID}">
  <aside id="chat-rail">
    <div id="chat-rail-resize" role="separator" aria-orientation="vertical" aria-label="Resize session list"></div>
    <select id="chat-origin-filter" aria-label="Filter sessions by type"><option value="">All types</option></select>
    <div id="chat-rail-list">
      <div data-action="resume-session" data-id="conv-2" data-agent="" data-origin="manual">Idle session</div>
      <div data-action="open-run" data-id="${RUN_ID}" data-agent="" data-origin="scheduled">Scheduled run</div>
    </div>
  </aside>
  <div>
    <div><div id="chat-run-status" class="memory-run-status hidden" role="status" aria-live="polite"></div></div>
    <div id="chat-log">
      <div id="chat-empty">
        <select id="chat-agent" aria-label="Agent">
          <option value="a1" data-description="" data-icon="" data-color="" data-warn="">Tester</option>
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
        <span id="chat-readonly-stop" data-testid="chat-readonly-stop" class="hidden">
          <button type="button" data-action="stop-run" data-testid="chat-readonly-stop-button">Stop run</button>
        </span>
        <button type="button" data-action="start-new-chat" data-testid="chat-readonly-new-chat">Start a new chat</button>
      </div>
      <form id="chat-form">
        <textarea id="chat-input" rows="1" aria-label="Message"></textarea>
        <button id="chat-send" type="submit" aria-label="Send">Send</button>
        <span id="chat-stop" class="hidden shrink-0">
          <button type="button" aria-label="Stop generating">Stop</button>
        </span>
      </form>
    </div>
  </div>
</div>
</body>
</html>`;

// Install the stubs and load the four shipped scripts. Returns the live
// page-error array so the test can assert it stayed empty (a ReferenceError in
// the resume/render path lands here, not in a console warning).
async function bootstrap(
  page: Page,
  items: HistoryItem[] = WORKING_ITEMS,
  runItems: HistoryItem[] = [],
): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));

  await page.setContent(SKELETON);

  await page.evaluate(
    ({ convId, runId, items, runItems }) => {
      const w = window as unknown as StubWindow;
      w.__eventsources = [];
      w.__historyItems = items;
      w.__runHistoryItems = runItems;
      w.__fetchCalls = [];

      w.fetch = function (url) {
        const u = String(url);
        w.__fetchCalls.push(u);
        if (u.indexOf('/api/chat/runs/') !== -1 && u.indexOf('/cancel') !== -1) {
          return Promise.resolve(
            new Response(JSON.stringify({ ok: true }), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            }),
          );
        }
        // GET /api/sessions/<id>/history resolves either kind and declares it
        // in the payload; the client never infers a surface from the URL.
        if (u.indexOf('/api/sessions/') !== -1 && u.indexOf('/history') !== -1) {
          const isRun = u.indexOf('/api/sessions/' + runId + '/history') !== -1;
          const body = isRun
            ? {
                conversation_id: runId,
                session_id: 's',
                kind: 'run',
                can_compose: false,
                origin: 'scheduled',
                agent_id: 'a1',
                agent_name: 'Tester',
                created_at: '2026-09-30T10:00:00.000Z',
                items: w.__runHistoryItems,
              }
            : {
                conversation_id: convId,
                session_id: 's',
                kind: 'conversation',
                can_compose: true,
                origin: 'manual',
                agent_id: 'a1',
                agent_name: 'Tester',
                created_at: '2026-09-30T10:00:00.000Z',
                items: w.__historyItems,
              };
          return Promise.resolve(
            new Response(JSON.stringify(body), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            }),
          );
        }
        if (u.indexOf('/api/conversations/' + convId) !== -1) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                id: convId,
                title: 't',
                agentDefinitionId: 'a1',
                projectId: 'p',
                sessionId: 's',
                createdAt: '2026-09-30T10:00:00.000Z',
                updatedAt: '2026-09-30T10:00:00.000Z',
                messages: [],
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } },
            ),
          );
        }
        // /partial/chat-todos, /partial/chat-rail
        if (u.indexOf('/partial/') === 0) {
          return Promise.resolve(new Response('', { status: 200 }));
        }
        return Promise.resolve(new Response('[]', { status: 200 }));
      };

      // Fake EventSource: records every instance; chat.js assigns onmessage and
      // calls close(). The test drives frames via the newest instance.
      function FakeEventSource(this: FakeEventSource, url: string) {
        this.url = String(url);
        this.onmessage = null;
        this.onerror = null;
        this.closed = false;
        w.__eventsources.push(this);
      }
      FakeEventSource.prototype.close = function (this: FakeEventSource) {
        this.closed = true;
      };
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      (w as any).EventSource = FakeEventSource;
    },
    { convId: CONV_ID, runId: RUN_ID, items, runItems },
  );

  await page.addScriptTag({ path: CHAT_TRANSPORT_JS });
  await page.addScriptTag({ path: CHAT_COMPONENTS_JS });
  await page.addScriptTag({ path: CHAT_HOST_JS });
  await page.addScriptTag({ path: CHAT_STREAM_JS });
  await page.addScriptTag({ path: CHAT_JS });

  return errors;
}

// Replace the mutable history the stub serves on the next history fetch.
async function setHistory(page: Page, items: HistoryItem[]): Promise<void> {
  await page.evaluate((next) => {
    (window as unknown as StubWindow).__historyItems = next;
  }, items);
}

// Every fetch URL chat.js issued (recorded in order).
async function fetchCalls(page: Page): Promise<string[]> {
  return page.evaluate(() => (window as unknown as StubWindow).__fetchCalls);
}

// Emit one SSE frame on the newest captured EventSource, exactly as the gateway
// would (chat.js's onmessage handler JSON.parses ev.data).
async function emitSSE(page: Page, frame: unknown): Promise<void> {
  await page.evaluate((f) => {
    const sources = (window as unknown as StubWindow).__eventsources;
    const src = sources[sources.length - 1];
    if (!src || typeof src.onmessage !== 'function') {
      throw new Error('no captured EventSource to emit on');
    }
    (src.onmessage as (ev: { data: string }) => void)({ data: JSON.stringify(f) });
  }, frame);
}

// Mark the currently-rendered transcript (its first non-placeholder .chat row,
// e.g. a tool chip) so a later query can prove a rebuild actually re-created it,
// and flag the working placeholder so its node identity can be re-checked.
async function markWorkingProbe(page: Page): Promise<void> {
  await page.evaluate(() => {
    const w = window as unknown as { __memProbe?: Element | null };
    const ph = document.querySelector('#chat-messages [data-memory-working]');
    if (ph) (ph as Element & { __memWorking?: boolean }).__memWorking = true;
    w.__memProbe = document.querySelector('#chat-messages .chat:not([data-memory-working])');
  });
}

// True once the marked transcript row has been replaced — proof that a
// refresh-driven rebuild (the one that must preserve the placeholder) has run.
async function transcriptRebuilt(page: Page): Promise<boolean> {
  return page.evaluate(() => {
    const w = window as unknown as { __memProbe?: Element | null };
    return !!w.__memProbe && !w.__memProbe.isConnected;
  });
}

// True while the working placeholder still carries the marker set before the
// rebuild — i.e. the SAME DOM node survived, so its CSS animation never reset.
async function placeholderSurvived(page: Page): Promise<boolean> {
  return page.evaluate(() => {
    const el = document.querySelector('#chat-messages [data-memory-working]');
    return !!el && (el as Element & { __memWorking?: boolean }).__memWorking === true;
  });
}

// The transcript's row entrance animations: one entry per .memory-rise row,
// recording whether the row was settled (a rebuild of content already on
// screen) and how many .memory-rise entrance animations are attached to it.
// An attached animation is listed even after it finished, so the first-paint
// assertion is not timing-sensitive.
async function riseRows(
  page: Page,
): Promise<Array<{ settled: boolean; riseAnimations: number }>> {
  return page.evaluate(() =>
    Array.from(document.querySelectorAll('#chat-messages .memory-rise')).map((el) => {
      const anims = typeof el.getAnimations === 'function' ? el.getAnimations() : [];
      return {
        settled: el.classList.contains('memory-rise-settled'),
        riseAnimations: anims.filter(
          (a) =>
            (a as unknown as { animationName?: string }).animationName === 'memTestRise',
        ).length,
      };
    }),
  );
}

// The live CSS animation on the placeholder's first typing dot, or null when
// absent. startTime is non-null while running and resets to a new value (or
// null) when an animation is restarted — so an unchanged startTime across a
// re-render proves the animation kept running continuously.
async function typingAnimationStartTime(page: Page): Promise<number | null | undefined> {
  return page.evaluate(() => {
    const span = document.querySelector('#chat-messages [data-memory-working] .memory-typing span');
    if (!span || typeof span.getAnimations !== 'function') return undefined;
    const anims = span.getAnimations();
    return anims.length ? anims[0].startTime : undefined;
  });
}

test.describe('chat.js mid-run open (chat-components/chat-host/chat-stream/chat)', () => {
  test('shows a working bubble + indicator mid-run, releases the composer when the run completes', async ({ page }) => {
    const errors = await bootstrap(page);

    // Phase 1 — mid-run open state.
    const working = page.locator('#chat-messages [data-memory-working]');
    await expect(working).toHaveCount(1);
    await expect(working).toBeVisible();
    await expect(working.locator('.memory-typing')).toHaveCount(1);

    const runStatus = page.locator('#chat-run-status');
    await expect(runStatus).toBeVisible();
    await expect(runStatus).toContainText('Working');

    // Composer busy: stop shown, send hidden + disabled.
    await expect(page.locator('#chat-stop')).toBeVisible();
    await expect(page.locator('#chat-send')).toBeHidden();
    await expect(page.locator('#chat-send')).toBeDisabled();

    // Phase 2 — the run stops; the refresh re-renders and releases the composer.
    await setHistory(page, COMPLETED_ITEMS);
    await emitSSE(page, {
      type: 'refresh',
      bucket: 'done',
      runId: 'r1',
      runStatus: 'completed',
      pendingApprovals: 0,
      pendingQuestions: 0,
    });

    await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(0);
    await expect(page.locator('#chat-run-status')).toBeHidden();
    await expect(page.locator('#chat-stop')).toBeHidden();
    await expect(page.locator('#chat-send')).toBeVisible();
    await expect(page.locator('#chat-send')).toBeEnabled();
    // The persisted transcript is still rendered after the re-render.
    await expect(page.locator('#chat-messages .chat')).not.toHaveCount(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // REGRESSION guard (animation reset): the working placeholder must be the SAME
  // DOM node across refresh-driven re-renders, and its typing animation must
  // keep running continuously. A mid-run page re-renders on every persisted
  // step; recreating the node — or moving it, which also restarts a CSS
  // animation in Chromium — resets the waiting icon to frame 0. The js-dom
  // harness loads no app.css, so a minimal keyframe rule is injected here to
  // make the continuity assertable in the real engine.
  test('keeps the same working placeholder node across refresh re-renders', async ({ page }) => {
    const errors = await bootstrap(page);
    const working = page.locator('#chat-messages [data-memory-working]');
    await expect(working).toHaveCount(1);

    await page.addStyleTag({
      content:
        '@keyframes memTestBob{0%{transform:translateY(0)}50%{transform:translateY(-10px)}100%{transform:translateY(0)}}' +
        ' .memory-typing span{animation:memTestBob 1.2s linear infinite}',
    });
    // A freshly-styled CSS animation has a null startTime until its first frame;
    // wait for it to be genuinely running before sampling.
    await expect.poll(() => typingAnimationStartTime(page)).not.toBeNull();

    const refresh = {
      type: 'refresh',
      bucket: 'running',
      runId: 'r1',
      runStatus: 'working',
      pendingApprovals: 0,
      pendingQuestions: 0,
    };

    for (let i = 0; i < 2; i++) {
      await markWorkingProbe(page);
      // The probe only proves a rebuild when a non-placeholder row exists.
      expect(
        await page.evaluate(
          () => !!(window as unknown as { __memProbe?: Element }).__memProbe,
        ),
      ).toBe(true);

      // The typing animation is live and running before the rebuild.
      const beforeStart = await typingAnimationStartTime(page);
      expect(beforeStart).not.toBeNull();
      expect(beforeStart).toBeDefined();

      await emitSSE(page, refresh);

      // The rebuild re-created the probe row ...
      await expect.poll(() => transcriptRebuilt(page)).toBe(true);
      // ... while the placeholder stayed the same node (animation not reset).
      expect(await placeholderSurvived(page)).toBe(true);
      await expect(working).toHaveCount(1);
      // The SAME animation is still running: an unchanged startTime proves the
      // re-render neither recreated nor moved the animated node.
      expect(await typingAnimationStartTime(page)).toBe(beforeStart);
      // It is planted last, after the rebuilt transcript.
      expect(
        await page.evaluate(() => {
          const m = document.getElementById('chat-messages');
          const ph = m && m.querySelector('[data-memory-working]');
          return !!m && !!ph && m.lastElementChild === ph;
        }),
      ).toBe(true);
    }

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // REGRESSION guard (#1485): a refresh-driven rebuild must not replay the row
  // entrance animation. While an agent works, the page re-renders the whole
  // transcript on every persisted step (SSE `refresh` frames); replaying
  // .memory-rise on every row made the chat log fade and shift several times a
  // minute — the "flickering" reported on #chat-messages. The rebuild is still a
  // real rebuild (rows are re-created), but its rows are settled so they appear
  // at their final state. First paint still animates in.
  test('a refresh-driven rebuild settles transcript rows instead of replaying the entrance animation', async ({ page }) => {
    const errors = await bootstrap(page);
    // Sanity: the mid-run open rendered transcript rows.
    expect(await page.locator('#chat-messages .memory-rise').count()).toBeGreaterThan(0);

    // First paint: the rows are not settled and carry the entrance animation.
    const initial = await riseRows(page);
    expect(initial.length).toBeGreaterThan(0);
    expect(initial.every((row) => !row.settled)).toBe(true);
    expect(initial.some((row) => row.riseAnimations > 0)).toBe(true);

    // Mark a row so the refresh-driven rebuild is provably a re-creation.
    await markWorkingProbe(page);
    expect(
      await page.evaluate(
        () => !!(window as unknown as { __memProbe?: Element }).__memProbe,
      ),
    ).toBe(true);

    const refresh = {
      type: 'refresh',
      bucket: 'running',
      runId: 'r1',
      runStatus: 'working',
      pendingApprovals: 0,
      pendingQuestions: 0,
    };
    await emitSSE(page, refresh);
    await expect.poll(() => transcriptRebuilt(page)).toBe(true);

    // The rebuilt rows were already on screen: every one is settled and none
    // replays the entrance animation.
    const rebuilt = await riseRows(page);
    expect(rebuilt.length).toBeGreaterThan(1);
    expect(rebuilt.every((row) => row.settled)).toBe(true);
    expect(rebuilt.some((row) => row.riseAnimations > 0)).toBe(false);

    // A second refresh keeps the same settled state (no flip-flop between
    // animated rebuilds).
    await emitSSE(page, refresh);
    await expect
      .poll(async () => (await riseRows(page)).filter((row) => !row.settled).length)
      .toBe(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // DEFECT 1 regression: a stale "working" state must not survive once the run
  // is no longer active. The bare connect/poll refresh carries no runStatus, so
  // a page that re-renders an empty (or run-less) history must release the
  // header indicator, the placeholder bubble, and the busy composer — otherwise
  // an idle conversation is stuck "Working…" with a phantom bubble and a stop
  // button.
  test('releases a stale working state when the run is absent (empty history + bare refresh)', async ({ page }) => {
    const errors = await bootstrap(page, WORKING_ITEMS);
    // Sanity: the mid-run open shows the working state first.
    await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(1);

    // The run is gone from history; a bare refresh carries no run info.
    await setHistory(page, []);
    await emitSSE(page, { type: 'refresh' });

    await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(0);
    await expect(page.locator('#chat-run-status')).toBeHidden();
    await expect(page.locator('#chat-stop')).toBeHidden();
    await expect(page.locator('#chat-send')).toBeVisible();
    await expect(page.locator('#chat-send')).toBeEnabled();

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // DEFECT 1 regression: opening a different, idle conversation must not carry
  // the previous scope's working state across — resumeConversation must reset
  // it before the fresh (empty) history renders.
  test('resuming an idle conversation drops the previous scope working state', async ({ page }) => {
    const errors = await bootstrap(page, WORKING_ITEMS);
    await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(1);

    // Switch to conv-2, whose history is empty, via the session rail.
    await setHistory(page, []);
    await page.locator('[data-action="resume-session"][data-id="conv-2"]').click();

    await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(0);
    await expect(page.locator('#chat-run-status')).toBeHidden();
    await expect(page.locator('#chat-stop')).toBeHidden();
    await expect(page.locator('#chat-send')).toBeVisible();
    await expect(page.locator('#chat-send')).toBeEnabled();

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // DEFECT 2 regression: a run parked on a decision reports bucket
  // "needs_input" with runStatus still "working". The header must reflect the
  // bucket ("Waiting on you") and the subsequent history re-render must not
  // clobber it with an empty-bucket "Working…".
  test('a run parked on a decision shows "Waiting on you", not "Working…"', async ({ page }) => {
    const errors = await bootstrap(page, WORKING_ITEMS);
    await expect(page.locator('#chat-run-status')).toContainText('Working');

    await emitSSE(page, {
      type: 'refresh',
      bucket: 'needs_input',
      runId: 'r1',
      runStatus: 'working',
      pendingApprovals: 1,
      pendingQuestions: 0,
    });

    const runStatus = page.locator('#chat-run-status');
    await expect(runStatus).toBeVisible();
    await expect(runStatus).toContainText('Waiting on you');
    await expect(runStatus).not.toContainText('Working');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // #1272 regression: a run parked on a decision (`bucket:"needs_input"`,
  // `runStatus:"working"`) must release the working placeholder bubble and the
  // busy composer (the header already shows "Waiting on you"), and answering the
  // inline question card must proceed while the run is parked even though the
  // refresh had set the streaming flag. Before the fix the placeholder/composer
  // stayed busy and answerQuestion returned early, so the submit click never
  // POSTed.
  test('a run parked on a decision releases the working bubble + busy composer and lets the answer through', async ({ page }) => {
    // The parked ask_user history item renders its question card INLINE in the
    // transcript; its controls drive answerQuestion.
    const errors = await bootstrap(page, PARKED_QUESTION_ITEMS);

    // Mid-run open: working bubble + busy composer.
    await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(1);
    await expect(page.locator('#chat-stop')).toBeVisible();

    // The run parks on a decision and the push channel reports needs_input.
    await emitSSE(page, {
      type: 'refresh',
      bucket: 'needs_input',
      runId: 'r1',
      runStatus: 'working',
      pendingApprovals: 1,
      pendingQuestions: 0,
    });

    // Header keeps the bucket-aware "Waiting on you" ...
    const runStatus = page.locator('#chat-run-status');
    await expect(runStatus).toContainText('Waiting on you');
    await expect(runStatus).not.toContainText('Working');
    // ... while the working placeholder and busy composer are released.
    await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(0);
    await expect(page.locator('#chat-stop')).toBeHidden();
    await expect(page.locator('#chat-send')).toBeVisible();
    await expect(page.locator('#chat-send')).toBeEnabled();

    // Answering the parked question must proceed (previously blocked by the
    // streaming guard in answerQuestion). The card renders inline in the
    // transcript, not in a dock.
    const card = page.locator('#chat-messages [data-testid="chat-question-card"]');
    await expect(card).toHaveCount(1);
    await card.locator('[data-testid="chat-question-option"][data-option-value="yes"]').click();
    await expect(card.locator('[data-testid="chat-question-submit"]')).toBeEnabled();
    await card.locator('[data-testid="chat-question-submit"]').click();

    await expect
      .poll(async () => (await fetchCalls(page)).some((u) => u.includes('/api/chat/questions/q1/respond')))
      .toBe(true);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // REGRESSION guard: a run-scope transcript carries no run_start/run_end items,
  // so its newest-run status is always absent — the refresh-reported bucket is
  // the only authority. An active run (`bucket:"running"`, `runStatus:"working"`)
  // must keep the working indicator and its placeholder bubble across the
  // refresh-triggered re-render, and `liveRunId` must stay set so the run stays
  // cancelable. A record renders no composer, so the cancel control is the
  // record bar's own — and it is the only one that may appear.
  test('an active run-scope transcript keeps the working state and stays cancelable', async ({ page }) => {
    const errors = await bootstrap(page, WORKING_ITEMS, RUN_ITEMS);

    // Open the scheduled run from the rail — it becomes the active scope, and
    // its own events stream replaces the conversation one.
    await page.locator('[data-action="open-run"][data-id="r1"]').click();
    // resumeRun marks the rail row active only after its history render lands.
    await expect(page.locator('[data-action="open-run"][data-id="r1"]')).toHaveAttribute('data-active', 'true');
    await expect(page.locator('#chat-messages .chat')).not.toHaveCount(0);

    // The run's events stream reports it still active.
    await emitSSE(page, {
      type: 'refresh',
      bucket: 'running',
      runId: 'r1',
      runStatus: 'working',
      pendingApprovals: 0,
      pendingQuestions: 0,
    });

    // The refresh-triggered run-timeline re-render must NOT release the state it
    // just reported: header and placeholder bubble survive.
    const runStatus = page.locator('#chat-run-status');
    await expect(runStatus).toBeVisible();
    await expect(runStatus).toContainText('Working');
    await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(1);

    // A record has no composer, so the composer's stop and send stay withheld;
    // the record bar carries the live run's cancel control instead.
    await expect(page.locator('#chat-form')).toBeHidden();
    await expect(page.locator('#chat-send')).toBeHidden();
    await expect(page.locator('#chat-stop')).toBeHidden();
    await expect(page.locator('#chat-readonly-stop')).toBeVisible();

    // liveRunId survived the render, so the record stop control cancels the run.
    await page.locator('[data-action="stop-run"]').click();
    await expect
      .poll(async () => (await fetchCalls(page)).some((u) => u.includes('/api/chat/runs/r1/cancel')))
      .toBe(true);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

// Regression: chat.js wires onThinking through a closure because
// `handleThinkingEvent` is a var assigned after makeHandleEvent() runs.
// Capturing the var directly left it undefined, so live thinking frames were
// silently dropped on /chat.
test('a live thinking frame reaches the chat dispatcher', async ({ page }) => {
  const errors = await bootstrap(page);
  await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(1);

  // The durable EventSource replays in-flight frames through the same
  // dispatcher as the live one-shot stream.
  await emitSSE(page, {
    type: 'live_replay',
    frames: [{ type: 'thinking', id: 'think-1', role: 'operator', text: 'live plan', done: false }],
  });
  const badge = page.locator('#chat-messages .memory-thinking');
  await expect(badge).toHaveCount(1);
  await expect(badge).toHaveClass(/memory-badge-live/);
  await expect(badge.locator('.memory-thinking-body')).toHaveText('live plan');

  expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
});

test('a done thinking frame stops the live shimmer', async ({ page }) => {
  const errors = await bootstrap(page);
  await expect(page.locator('#chat-messages [data-memory-working]')).toHaveCount(1);

  await emitSSE(page, {
    type: 'live_replay',
    frames: [
      { type: 'thinking', id: 'think-1', role: 'operator', text: 'live plan', done: false },
      { type: 'thinking', id: 'think-1', text: '', done: true },
    ],
  });
  const badge = page.locator('#chat-messages .memory-thinking');
  await expect(badge).toHaveCount(1);
  await expect(badge).not.toHaveClass(/memory-badge-live/);
  await expect(badge.locator('.memory-thinking-body')).toHaveText('live plan');

  expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
});

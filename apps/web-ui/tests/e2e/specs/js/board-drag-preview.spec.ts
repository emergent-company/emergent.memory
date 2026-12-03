import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic DOM-level wiring spec for the shipped work-board client behaviour
// (gateway/webui/static/js/app.js). It loads the exact file the browser receives
// into a bare page and drives the document-delegated drag/drop and card-click
// handlers against work-board markup, with a stubbed htmx. It guards the #1379
// defect: cards were only draggable when `blocked`, the drop target hardcoded
// the `ready` lane, and the click opened a native board dialog instead of the
// shared object preview. No gateway, no memory API, no Zitadel — runs in CI.
//
// The surface is the work board (`/work/board`, gateway/work.templ): one
// status × execution matrix per board-enabled type, so the lanes are each
// matrix's own statuses rather than one union, and every hook app.js delegates
// on lives inside the single `[data-work-board]` root it scopes to.

const APP_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/app.js',
);

// Markup mirroring work.templ: the [data-work-board] root carrying the project's
// status map, one lane per status, and each card inside its lane carrying the
// data-* hooks app.js delegates on (data-board-card / status / open-preview).
const BOARD_HTML = `<!doctype html><html><body>
  <div id="work-board" data-work-board>
    <section class="memory-board__lane" data-board-column="ready"><div class="lane-body">
      <div id="card-ready" draggable="true" data-board-card data-board-status="ready"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w2">ready card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="in_progress"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="review"><div class="lane-body">
      <div id="card-review" draggable="true" data-board-card data-board-status="review"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w3">review card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="revision"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="blocked"><div class="lane-body">
      <div id="card-blocked" draggable="true" data-board-card data-board-status="blocked"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w1">blocked card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="cancelled"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="done"><div class="lane-body"></div></section>
  </div>
</body></html>`;

// A custom-mapped board (#1428): the project's agent workConfig maps the
// lifecycle phases to todo/doing/checking/rework/rejected/shipped, emitted as
// #work-board[data-board-status-map]. The literal statuses must no longer drive
// transitions.
const CUSTOM_MAP = {
  ready: 'todo',
  inProgress: 'doing',
  review: 'checking',
  revision: 'rework',
  blocked: 'rejected',
  cancelled: 'discarded',
  done: 'shipped',
};

const CUSTOM_BOARD_HTML = `<!doctype html><html><body>
  <div id="work-board" data-work-board data-board-status-map='${JSON.stringify(CUSTOM_MAP)}'>
    <section class="memory-board__lane" data-board-column="todo"><div class="lane-body">
      <div id="card-todo" draggable="true" data-board-card data-board-status="todo"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w1">todo card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="doing"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="checking"><div class="lane-body">
      <div id="card-checking" draggable="true" data-board-card data-board-status="checking"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w3">checking card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="rework"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="rejected"><div class="lane-body">
      <div id="card-rejected" draggable="true" data-board-card data-board-status="rejected"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w2">rejected card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="discarded"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="shipped"><div class="lane-body"></div></section>
  </div>
</body></html>`;

// Two type matrices on one board, each rendering its own lanes. They share
// status names (`ready`/`done`), which is what makes a cross-matrix drop
// possible to write by mistake: the status exists, but not in the matrix the
// user was looking at.
const TWO_MATRICES_HTML = `<!doctype html><html><body>
  <div id="work-board" data-work-board>
    <div data-work-matrix="Task" data-work-columns="ready,done">
      <section class="memory-board__lane" data-board-column="ready"><div class="lane-body">
        <div id="card-task" draggable="true" data-board-card data-board-status="ready"
             data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
             data-canonical-id="w1">task card</div>
      </div></section>
      <section class="memory-board__lane" data-board-column="done"><div class="lane-body"></div></section>
    </div>
    <div data-work-matrix="Bug" data-work-columns="ready,done">
      <section class="memory-board__lane" data-board-column="ready"><div class="lane-body"></div></section>
      <section class="memory-board__lane" data-board-column="done"><div class="lane-body"></div></section>
    </div>
  </div>
</body></html>`;

interface AjaxCall {
  method: string;
  url: string;
  opts: unknown;
}
interface FetchCall {
  url: string;
  opts: RequestInit;
}

async function bootstrap(page: Page, html: string = BOARD_HTML): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));

  await page.setContent(html);
  await page.addScriptTag({ path: APP_JS });

  await page.evaluate(() => {
    const w = window as unknown as {
      __calls: AjaxCall[];
      __fetchCalls: FetchCall[];
      htmx: unknown;
      fetch: unknown;
    };
    w.__calls = [];
    w.__fetchCalls = [];
    w.htmx = {
      ajax: (method: string, url: string, opts: unknown) => {
        w.__calls.push({ method, url, opts });
        return Promise.resolve();
      },
    };
    // fetch is only the no-htmx fallback: with htmx stubbed the drop path never
    // reaches it. The stub stays so a regression back to the reload path shows
    // up as a recorded fetch call instead of tearing this fixture down.
    w.fetch = (url: string, opts: RequestInit) => {
      w.__fetchCalls.push({ url, opts });
      return new Promise(() => {});
    };
  });
  return errors;
}

async function calls(page: Page): Promise<AjaxCall[]> {
  return (await page.evaluate(
    () => (window as unknown as { __calls: AjaxCall[] }).__calls,
  )) as AjaxCall[];
}

async function fetchCalls(page: Page): Promise<FetchCall[]> {
  return (await page.evaluate(
    () => (window as unknown as { __fetchCalls: FetchCall[] }).__fetchCalls,
  )) as FetchCall[];
}

// Dispatch a drag gesture with one shared DataTransfer across the three events,
// matching how Chromium drives a real drag.
async function drag(page: Page, cardId: string, laneStatus: string): Promise<void> {
  await page.evaluate(
    ({ cardId, laneStatus }) => {
      const card = document.getElementById(cardId);
      const lane = document.querySelector(`[data-board-column="${laneStatus}"]`);
      if (!card || !lane) throw new Error(`missing drag subject or lane: ${cardId} -> ${laneStatus}`);
      const dt = new DataTransfer();
      const fire = (el: Element, type: string) =>
        el.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt }));
      fire(card, 'dragstart');
      fire(lane, 'dragover');
      fire(lane, 'drop');
      fire(card, 'dragend');
    },
    { cardId, laneStatus },
  );
}

// dragStart opens a drag without dropping, so the in-flight affordance state
// (data-drop-eligible / data-drop-action) can be inspected.
async function dragStart(page: Page, cardId: string): Promise<void> {
  await page.evaluate((cardId) => {
    const card = document.getElementById(cardId);
    if (!card) throw new Error(`missing card ${cardId}`);
    card.dispatchEvent(
      new DragEvent('dragstart', { bubbles: true, cancelable: true, dataTransfer: new DataTransfer() }),
    );
  }, cardId);
}

async function dragEnd(page: Page, cardId: string): Promise<void> {
  await page.evaluate((cardId) => {
    const card = document.getElementById(cardId);
    if (!card) throw new Error(`missing card ${cardId}`);
    card.dispatchEvent(
      new DragEvent('dragend', { bubbles: true, cancelable: true, dataTransfer: new DataTransfer() }),
    );
  }, cardId);
}

// eligible reads the marks app.js sets on lanes for the in-flight drag.
async function eligible(page: Page): Promise<Record<string, string>> {
  return (await page.evaluate(() => {
    const out: Record<string, string> = {};
    document.querySelectorAll('[data-work-board] [data-board-column]').forEach((lane) => {
      if (!lane.hasAttribute('data-drop-eligible')) return;
      out[lane.getAttribute('data-board-column') || ''] = lane.getAttribute('data-drop-action') || '';
    });
    return out;
  })) as Record<string, string>;
}

test.describe('Work board drag + preview wiring (app.js)', () => {
  test('a blocked card dropped on the ready lane fires the retry action', async ({ page }) => {
    const errors = await bootstrap(page);

    await drag(page, 'card-blocked', 'ready');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w1/retry');
    expect(fired[0].opts).toMatchObject({ target: '#work-board', swap: 'outerMorph' });

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a ready card dropped on the in-progress lane posts an exact status change', async ({ page }) => {
    const errors = await bootstrap(page);

    await drag(page, 'card-ready', 'in_progress');

    // The matrix is per type, so a non-canonical pair is an exact status write
    // through the Work endpoint, answered by the board frame the client morphs
    // in place — never a document reload.
    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w2/status');
    expect(fired[0].opts).toEqual({
      target: '#work-board',
      swap: 'outerMorph',
      values: { status: 'in_progress' },
    });
    expect(await fetchCalls(page)).toHaveLength(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // The affordance defect: nothing told the user which lanes would accept the
  // card. Every lane the drop predicate accepts is marked during the drag, from
  // the same predicate — so the marked set and the accepted set cannot drift.
  test('dragstart marks every eligible lane and no others', async ({ page }) => {
    const errors = await bootstrap(page);

    await dragStart(page, 'card-ready');

    expect(await eligible(page)).toEqual({
      in_progress: 'status',
      review: 'status',
      revision: 'status',
      blocked: 'status',
      cancelled: 'cancel',
      done: 'status',
    });

    await dragEnd(page, 'card-ready');
    expect(await eligible(page)).toEqual({});

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('dropping a card back on its own lane fires nothing', async ({ page }) => {
    const errors = await bootstrap(page);

    await drag(page, 'card-ready', 'ready');

    expect(await calls(page)).toHaveLength(0);
    expect(await fetchCalls(page)).toHaveLength(0);
    expect(await eligible(page)).toEqual({});

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // Morphing #work-board mid-drag would move the card out from under the pointer,
  // so the matrices frame is cancelled while a drag is in flight and dragend
  // replays one refresh so the board cannot end up stale after a cancelled drag.
  test('live frames are deferred during a drag and replayed on dragend', async ({ page }) => {
    const errors = await bootstrap(page);

    await dragStart(page, 'card-ready');
    const cancelled = await page.evaluate(() => {
      const detail = { message: { data: '<hx-partial hx-target="#work-board"></hx-partial>' }, cancelled: false };
      document.dispatchEvent(new CustomEvent('htmx:sse:before:message', { detail }));
      return detail.cancelled;
    });
    expect(cancelled).toBe(true);

    await dragEnd(page, 'card-ready');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('GET');
    expect(fired[0].url).toBe('/work/board/partial');
    expect(fired[0].opts).toMatchObject({ target: '#work-board', swap: 'outerMorph' });

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // Only the matrices frame can move the card under the pointer. Deferring the
  // count or health readouts too would leave them stale until some later event
  // happened to arrive.
  test('health frames still apply during a drag', async ({ page }) => {
    const errors = await bootstrap(page);

    await dragStart(page, 'card-ready');
    const cancelled = await page.evaluate(() => {
      const detail = {
        message: { data: '<hx-partial hx-target="#work-board-health" hx-swap="outerMorph"></hx-partial>' },
        cancelled: false,
      };
      document.dispatchEvent(new CustomEvent('htmx:sse:before:message', { detail }));
      return detail.cancelled;
    });
    expect(cancelled).toBe(false);

    await dragEnd(page, 'card-ready');
    expect(await calls(page)).toHaveLength(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a live frame applies normally when no drag is in flight', async ({ page }) => {
    const errors = await bootstrap(page);

    const cancelled = await page.evaluate(() => {
      const detail = { message: { data: '<hx-partial hx-target="#work-board"></hx-partial>' }, cancelled: false };
      document.dispatchEvent(new CustomEvent('htmx:sse:before:message', { detail }));
      return detail.cancelled;
    });
    expect(cancelled).toBe(false);
    expect(await calls(page)).toHaveLength(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // The #1379 defect cancelled dragstart for every non-blocked card, so these
  // supported moves never fired. They fail against that guard, which is what
  // makes the regression bite.
  test('a ready card dropped on the cancelled lane fires the cancel action', async ({ page }) => {
    const errors = await bootstrap(page);

    await drag(page, 'card-ready', 'cancelled');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w2/cancel');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // Blocked is the failure lane, not a human cancel: dropping onto it is a plain
  // status write and the server validates it against the item's type (issue #1816).
  //
  // It goes through htmx like every other move — `bootstrap` stubs htmx, and the
  // `fetch` fallback only exists for a page without it. Asserting on the fallback
  // here made the test unwinnable: the drop recorded an htmx call, this read an
  // empty fetch list, and the spec could never pass whatever the code did.
  test('a ready card dropped on the blocked lane posts an exact status change', async ({ page }) => {
    const errors = await bootstrap(page);

    await drag(page, 'card-ready', 'blocked');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w2/status');
    expect(fired[0].opts).toEqual({
      target: '#work-board',
      swap: 'outerMorph',
      values: { status: 'blocked' },
    });
    // No document reload: the fallback fetch never runs when htmx is present.
    expect(await fetchCalls(page)).toHaveLength(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a review card dropped on the done lane fires the approve action', async ({ page }) => {
    const errors = await bootstrap(page);

    await drag(page, 'card-review', 'done');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w3/approve');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // Request-changes needs its required feedback, which the preview's action slot
  // collects — so the review→revision pair opens the preview rather than posting.
  test('a review card dropped on the revision lane opens the preview for feedback', async ({ page }) => {
    const errors = await bootstrap(page);

    await page.evaluate(() => {
      const w = window as unknown as { __previewRef: unknown };
      w.__previewRef = null;
      (window as unknown as { MemoryObjectPreview: unknown }).MemoryObjectPreview = {
        open: (ref: unknown) => {
          w.__previewRef = ref;
        },
      };
    });

    await drag(page, 'card-review', 'revision');

    const ref = await page.evaluate(
      () => (window as unknown as { __previewRef: unknown }).__previewRef,
    );
    expect(ref).toEqual({ id: 'w3', editHref: '/objects/w3', actions: 'board', boardQuery: '' });
    expect(await calls(page)).toHaveLength(0);
    expect(await fetchCalls(page)).toHaveLength(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('clicking a card opens the shared object preview with board actions', async ({ page }) => {
    const errors = await bootstrap(page);

    await page.evaluate(() => {
      const w = window as unknown as { __previewRef: unknown };
      w.__previewRef = null;
      (window as unknown as { MemoryObjectPreview: unknown }).MemoryObjectPreview = {
        open: (ref: unknown) => {
          w.__previewRef = ref;
        },
      };
    });

    await page.locator('#card-ready').click();

    const ref = await page.evaluate(
      () => (window as unknown as { __previewRef: unknown }).__previewRef,
    );
    expect(ref).toEqual({ id: 'w2', editHref: '/objects/w2', actions: 'board', boardQuery: '' });

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('Enter and Space activate a focused card and open the preview', async ({ page }) => {
    const errors = await bootstrap(page);

    await page.evaluate(() => {
      const w = window as unknown as { __previewRef: unknown };
      w.__previewRef = null;
      (window as unknown as { MemoryObjectPreview: unknown }).MemoryObjectPreview = {
        open: (ref: unknown) => {
          w.__previewRef = ref;
        },
      };
    });

    const card = page.locator('#card-ready');
    const ref = () =>
      page.evaluate(() => (window as unknown as { __previewRef: unknown }).__previewRef);

    await card.focus();
    await card.press('Enter');
    expect(await ref()).toEqual({ id: 'w2', editHref: '/objects/w2', actions: 'board', boardQuery: '' });

    await page.evaluate(() => {
      (window as unknown as { __previewRef: unknown }).__previewRef = null;
    });
    await card.press('Space');
    expect(await ref()).toEqual({ id: 'w2', editHref: '/objects/w2', actions: 'board', boardQuery: '' });

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

// #1428: drag transitions derive from the project's work-path status map, so a
// custom-mapped board exposes the same actions as the default one.
test.describe('Work board drag wiring — custom-mapped statuses (app.js)', () => {
  test('a custom-blocked card dropped on the custom-ready lane fires retry', async ({ page }) => {
    const errors = await bootstrap(page, CUSTOM_BOARD_HTML);

    await drag(page, 'card-rejected', 'todo');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w2/retry');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a custom-review card dropped on the custom-done lane fires approve', async ({ page }) => {
    const errors = await bootstrap(page, CUSTOM_BOARD_HTML);

    await drag(page, 'card-checking', 'shipped');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w3/approve');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a custom-review card dropped on the custom-revision lane opens the preview', async ({ page }) => {
    const errors = await bootstrap(page, CUSTOM_BOARD_HTML);

    await page.evaluate(() => {
      const w = window as unknown as { __previewRef: unknown };
      w.__previewRef = null;
      (window as unknown as { MemoryObjectPreview: unknown }).MemoryObjectPreview = {
        open: (ref: unknown) => {
          w.__previewRef = ref;
        },
      };
    });

    await drag(page, 'card-checking', 'rework');

    const ref = await page.evaluate(
      () => (window as unknown as { __previewRef: unknown }).__previewRef,
    );
    expect(ref).toEqual({ id: 'w3', editHref: '/objects/w3', actions: 'board', boardQuery: '' });
    expect(await calls(page)).toHaveLength(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a custom-ready card dropped on the custom-cancelled lane fires cancel', async ({ page }) => {
    const errors = await bootstrap(page, CUSTOM_BOARD_HTML);

    await drag(page, 'card-todo', 'discarded');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w1/cancel');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // A custom lane pair has no canonical action, but it is still a real move: it
  // posts the exact status and lets the item's type validate it. Before, the
  // client rejected every pair outside the canonical map with no request and no
  // feedback — which made custom-status boards undraggable.
  //
  // The write goes through htmx and swaps the board frame in place: the old
  // JSON + `window.location.reload()` path confirmed a one-cell change by
  // abandoning the live stream and re-drawing the page, which is what left the
  // card in its original lane until the user refreshed by hand.
  test('an unmapped custom pair posts the exact status and morphs the board in place', async ({ page }) => {
    const errors = await bootstrap(page, CUSTOM_BOARD_HTML);

    await drag(page, 'card-todo', 'doing');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w1/status');
    expect(fired[0].opts).toEqual({
      target: '#work-board',
      swap: 'outerMorph',
      values: { status: 'doing' },
    });
    // No document reload: the fallback fetch never runs when htmx is present.
    expect(await fetchCalls(page)).toHaveLength(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // The card is painted into the lane the user released it over before the
  // confirming frame arrives, so a slow round trip does not read as "the drag
  // did not take".
  test('a drop paints the card into the destination lane immediately', async ({ page }) => {
    const errors = await bootstrap(page);

    await drag(page, 'card-ready', 'in_progress');

    const laneOf = () =>
      page.evaluate(() => {
        const card = document.getElementById('card-ready');
        const lane = card?.closest('[data-board-column]');
        return lane?.getAttribute('data-board-column') ?? null;
      });
    expect(await laneOf()).toBe('in_progress');
    expect(await page.locator('#card-ready').getAttribute('aria-busy')).toBe('true');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // Lanes are rendered per type, so the same status name exists in every matrix.
  // A drop has to stay inside the card's own matrix: a cross-matrix drop would
  // write a status the matrix the user was looking at never showed.
  test('a drop is refused across matrices', async ({ page }) => {
    const errors = await bootstrap(page, TWO_MATRICES_HTML);

    // Drop the Task card on the Bug matrix's `done` lane: same status name, the
    // wrong matrix. No request may be issued.
    await page.evaluate(() => {
      const card = document.getElementById('card-task');
      const lanes = document.querySelectorAll('[data-board-column="done"]');
      const foreign = lanes[lanes.length - 1];
      if (!card || !foreign) throw new Error('missing card or foreign lane');
      const dt = new DataTransfer();
      const fire = (el: Element, type: string) =>
        el.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt }));
      fire(card, 'dragstart');
      fire(foreign, 'dragover');
      fire(foreign, 'drop');
      fire(card, 'dragend');
    });

    expect(await calls(page)).toHaveLength(0);
    expect(await fetchCalls(page)).toHaveLength(0);

    // The same drop inside its own matrix does go through.
    await drag(page, 'card-task', 'done');
    expect(await calls(page)).toHaveLength(1);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a custom board marks eligible lanes from its own mapping', async ({ page }) => {
    const errors = await bootstrap(page, CUSTOM_BOARD_HTML);

    await dragStart(page, 'card-checking');

    expect(await eligible(page)).toEqual({
      todo: 'status',
      doing: 'status',
      rework: 'dialog',
      rejected: 'status',
      discarded: 'cancel',
      shipped: 'approve',
    });

    await dragEnd(page, 'card-checking');
    expect(await eligible(page)).toEqual({});

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

// A matrix holds its own type's statuses, but a status write is validated against
// the item's type, so a card carries the set its type accepts in
// data-board-allowed (#2470). Offering a lane outside that set would be a target
// the server always refuses.
const TYPE_SCOPED_BOARD_HTML = `<!doctype html><html><body>
  <div id="work-board" data-work-board>
    <section class="memory-board__lane" data-board-column="ready"><div class="lane-body">
      <div id="card-scoped" draggable="true" data-board-card data-board-status="ready"
           data-board-allowed='["ready","review"]'
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w1">scoped card</div>
      <div id="card-unscoped" draggable="true" data-board-card data-board-status="ready"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w2">unscoped card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="in_progress"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="review"><div class="lane-body">
      <div id="card-review-scoped" draggable="true" data-board-card data-board-status="review"
           data-board-allowed='["ready","review"]'
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w3">review scoped card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="revision"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="suggested"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="done"><div class="lane-body"></div></section>
  </div>
</body></html>`;

test.describe("Work board drag and the item type's allowed statuses (app.js)", () => {
  test("a lane outside the type's allowed set is not offered", async ({ page }) => {
    const errors = await bootstrap(page, TYPE_SCOPED_BOARD_HTML);

    await dragStart(page, 'card-scoped');

    // ready is the card's own lane (never a target) and in_progress/suggested are
    // not in its type's set, so review is the only lane the write can accept.
    expect(await eligible(page)).toEqual({ review: 'status' });

    await dragEnd(page, 'card-scoped');
    expect(await eligible(page)).toEqual({});

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('dropping on a lane the type refuses issues no request', async ({ page }) => {
    const errors = await bootstrap(page, TYPE_SCOPED_BOARD_HTML);

    await drag(page, 'card-scoped', 'suggested');

    expect(await calls(page)).toHaveLength(0);
    expect(await fetchCalls(page)).toHaveLength(0);
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('an allowed lane still moves the card', async ({ page }) => {
    const errors = await bootstrap(page, TYPE_SCOPED_BOARD_HTML);

    await drag(page, 'card-scoped', 'review');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('POST');
    expect(fired[0].url).toBe('/work/items/w1/status');
    expect(fired[0].opts).toEqual({
      target: '#work-board',
      swap: 'outerMorph',
      values: { status: 'review' },
    });
    expect(await fetchCalls(page)).toHaveLength(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // retry/approve/cancel/request-changes are dedicated endpoints that move the
  // item to their own configured status; they are not subject to the type's
  // allowed-status set, so narrowing must not hide them.
  test('the platform transitions are still offered outside the allowed set', async ({ page }) => {
    const errors = await bootstrap(page, TYPE_SCOPED_BOARD_HTML);

    await dragStart(page, 'card-review-scoped');

    expect(await eligible(page)).toEqual({ ready: 'status', done: 'approve', revision: 'dialog' });

    await dragEnd(page, 'card-review-scoped');
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a card whose type declares no set keeps every lane', async ({ page }) => {
    const errors = await bootstrap(page, TYPE_SCOPED_BOARD_HTML);

    await dragStart(page, 'card-unscoped');

    expect(await eligible(page)).toEqual({
      in_progress: 'status',
      review: 'status',
      revision: 'status',
      suggested: 'status',
      done: 'status',
    });

    await dragEnd(page, 'card-unscoped');
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

// The board's view state (its type filter) has to survive every request that
// re-renders the board. The filter control deliberately sits outside the swap
// region, so a request built from an empty query would widen a filtered board to
// every type while the control still showed the subset. The rendered frame
// publishes the view as data-board-query; app.js appends it to the deferred
// refresh and the canonical action POST, and forwards it to the preview so the
// preview's own action routes carry it too.
const FILTERED_BOARD_HTML = `<!doctype html><html><body>
  <div id="work-board" data-work-board data-board-query="filter=1&amp;type=Task">
    <section class="memory-board__lane" data-board-column="ready"><div class="lane-body">
      <div id="card-ready" draggable="true" data-board-card data-board-status="ready"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w2">ready card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="in_progress"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="review"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="revision"><div class="lane-body"></div></section>
    <section class="memory-board__lane" data-board-column="blocked"><div class="lane-body">
      <div id="card-blocked" draggable="true" data-board-card data-board-status="blocked"
           data-board-open-preview aria-haspopup="dialog" role="button" tabindex="0"
           data-canonical-id="w1">blocked card</div>
    </div></section>
    <section class="memory-board__lane" data-board-column="done"><div class="lane-body"></div></section>
  </div>
</body></html>`;

test.describe('Work board view state forwarding (app.js)', () => {
  test('the deferred refresh carries the filter', async ({ page }) => {
    const errors = await bootstrap(page, FILTERED_BOARD_HTML);

    await dragStart(page, 'card-ready');
    // The replay only happens when a live frame was deferred by the drag, which
    // is the case the refresh exists for.
    await page.evaluate(() => {
      const detail = { message: { data: '<hx-partial hx-target="#work-board"></hx-partial>' }, cancelled: false };
      document.dispatchEvent(new CustomEvent('htmx:sse:before:message', { detail }));
    });
    await dragEnd(page, 'card-ready');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].method).toBe('GET');
    expect(fired[0].url).toBe('/work/board/partial?filter=1&type=Task');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a canonical action carries the filter', async ({ page }) => {
    const errors = await bootstrap(page, FILTERED_BOARD_HTML);

    await drag(page, 'card-blocked', 'ready');

    const fired = await calls(page);
    expect(fired).toHaveLength(1);
    expect(fired[0].url).toBe('/work/items/w1/retry?filter=1&type=Task');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('the preview ref carries the filter', async ({ page }) => {
    const errors = await bootstrap(page, FILTERED_BOARD_HTML);

    await page.evaluate(() => {
      const w = window as unknown as { __previewRef: unknown };
      w.__previewRef = null;
      (window as unknown as { MemoryObjectPreview: unknown }).MemoryObjectPreview = {
        open: (ref: unknown) => {
          w.__previewRef = ref;
        },
      };
    });

    await page.locator('#card-ready').click();

    const ref = await page.evaluate(
      () => (window as unknown as { __previewRef: unknown }).__previewRef,
    );
    expect(ref).toEqual({
      id: 'w2',
      editHref: '/objects/w2',
      actions: 'board',
      boardQuery: 'filter=1&type=Task',
    });

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

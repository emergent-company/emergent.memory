import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';
import fs from 'node:fs';

// Hermetic browser-level guard for the work board's live refresh: the shipped
// htmx 4.0.1 bundle plus the vendored hx-sse extension, the exact SSE frame
// shape `workBoardStream` writes, and the real `<hx-partial hx-target hx-swap>`
// directives — driven in a Chromium engine with no gateway and no memory API.
//
// This is the contract the Go side cannot cover on its own: `work_stream.go`
// can prove it *writes* frames, but only a browser can prove htmx *applies*
// them. A frame shape the extension rejects (wrong tag name, a swap style htmx
// does not implement, a multi-line payload split incorrectly) fails here.
//
// Run: npx playwright test --config=js-dom.config.ts board-live

const HTMX_JS = path.resolve(__dirname, '../../../../gateway/webui/static/js/htmx.min.js');
const SSE_JS = path.resolve(__dirname, '../../../../gateway/webui/static/js/hx-sse.js');
const APP_JS = path.resolve(__dirname, '../../../../gateway/webui/static/js/app.js');

// Markup mirroring work.templ / work_board_live.templ: the three stable swap
// regions (#work-board, #work-board-tabs, #work-board-health), the connection
// anchor, and the type/execution controls outside the swapped region (a morph
// must not close an open dropdown).
const BASE_HTML = `<!doctype html>
<html><head><meta charset="utf-8"></head><body>
  <div id="work-board-tabs" data-testid="work-board-tabs">2 types</div>
  <div id="work-board-health" data-testid="work-board-health"></div>
  <div id="work-board-live" hx-sse:connect="/work/board/stream" aria-hidden="true"></div>
  <div id="work-board" data-testid="work-board" tabindex="-1" data-work-board data-board-status-map='{"ready":"ready"}'>
    <section class="memory-board__lane" data-board-column="ready"><div class="lane-body">Stale card</div></section>
  </div>
  <script src="/htmx.min.js"></script>
  <script src="/hx-sse.js"></script>
</body></html>`;

// One SSE frame set exactly as writeSSEPartial emits it: the <hx-partial>
// directive and its HTML, every line of the pair prefixed with `data: `,
// blank-line terminated. The matrices frame carries no out-of-band directive, so
// a background refresh can only replace the region it names.
const FRAMES =
  'data: <hx-partial hx-target="#work-board" hx-swap="outerMorph"><div id="work-board" data-testid="work-board" tabindex="-1" data-work-board data-board-status-map=\'{"ready":"ready"}\'><section class="memory-board__lane" data-board-column="ready"><div class="lane-body">Live card</div></section></div></hx-partial>\n' +
  '\n' +
  'data: <hx-partial hx-target="#work-board-tabs" hx-swap="outerMorph"><div id="work-board-tabs" data-testid="work-board-tabs">3 types</div></hx-partial>\n' +
  '\n' +
  'data: <hx-partial hx-target="#work-board-health" hx-swap="outerMorph"><div id="work-board-health" data-testid="work-board-health"><p id="health">degraded</p></div></hx-partial>\n' +
  '\n';

async function routePage(page: Page): Promise<string[]> {
  const streamRequests: string[] = [];
  await page.route('**/*', (route) => {
    const url = new URL(route.request().url());
    if (url.pathname === '/') {
      return route.fulfill({ contentType: 'text/html', body: BASE_HTML });
    }
    if (url.pathname === '/work/board/stream') {
      streamRequests.push(url.pathname + url.search);
      return route.fulfill({ contentType: 'text/event-stream', body: FRAMES });
    }
    if (url.pathname === '/htmx.min.js') {
      return route.fulfill({
        contentType: 'application/javascript',
        body: fs.readFileSync(HTMX_JS, 'utf8'),
      });
    }
    if (url.pathname === '/hx-sse.js') {
      return route.fulfill({
        contentType: 'application/javascript',
        body: fs.readFileSync(SSE_JS, 'utf8'),
      });
    }
    return route.fulfill({ status: 404, body: 'not found' });
  });
  return streamRequests;
}

test.describe('work board live refresh (htmx hx-sse + <hx-partial> frames)', () => {
  test('the stream morphs #work-board, #work-board-tabs and #work-board-health in place', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (err) => errors.push(err.message));
    const streamRequests = await routePage(page);

    await page.goto('http://localhost/');

    // The anchor connects once, at page load.
    await expect.poll(() => streamRequests.length, { timeout: 10_000 }).toBeGreaterThan(0);

    // #work-board is replaced by the frame's fragment (outerMorph on the same id).
    await expect(page.locator('#work-board .lane-body')).toHaveText('Live card');

    // The tabs and health readouts are outside #work-board; they update only if
    // their own partials are applied, which is what makes them live.
    await expect(page.locator('#health')).toHaveText('degraded');
    await expect(page.locator('#work-board-tabs')).toHaveText('3 types');

    // Morphing in place keeps the focusable board node, so keyboard users do not
    // lose their place on every update.
    await expect(page.locator('#work-board')).toHaveAttribute('tabindex', '-1');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // When the upstream event stream is down the gateway still answers as an
  // event stream (a comment frame, then a normal end), so htmx's hx-sse backs
  // off and reconnects instead of the connection dying for the life of the tab.
  // The board on screen must survive: an empty frame set must not blank it.
  test('an unavailable upstream keeps the connection retrying and leaves the board intact', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (err) => errors.push(err.message));
    let attempts = 0;
    await page.route('**/*', (route) => {
      const url = new URL(route.request().url());
      if (url.pathname === '/') {
        return route.fulfill({ contentType: 'text/html', body: BASE_HTML });
      }
      if (url.pathname === '/work/board/stream') {
        attempts += 1;
        return route.fulfill({
          contentType: 'text/event-stream',
          body: 'retry: 50\n: upstream event stream unavailable\n\n',
        });
      }
      if (url.pathname === '/htmx.min.js' || url.pathname === '/hx-sse.js') {
        const file = url.pathname === '/htmx.min.js' ? HTMX_JS : SSE_JS;
        return route.fulfill({ contentType: 'application/javascript', body: fs.readFileSync(file, 'utf8') });
      }
      return route.fulfill({ status: 404, body: 'not found' });
    });

    await page.goto('http://localhost/');

    // hx-sse ignores the `retry:` hint (it only yields frames with
    // data/id/event) and reconnects on its own backoff — the point is that it
    // does come back rather than leaving the tab without a live board.
    await expect.poll(() => attempts, { timeout: 10_000 }).toBeGreaterThan(1);

    // No frames were swapped, so the last good board is still what the user sees.
    await expect(page.locator('#work-board .lane-body')).toHaveText('Stale card');
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // Each status lane is its own vertical scroll region. A live morph replaces the
  // lane markup, which drops scrollTop; the reader's place in a long column must
  // survive the refresh. app.js captures the visible lanes' offsets before a
  // #work-board frame and re-applies them after the swap.
  test('a scrolled column keeps its offset when a live frame re-renders it', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (err) => errors.push(err.message));

    const cards = Array.from({ length: 60 }, (_, i) => `<div class="card">Card ${i}</div>`).join('');
    const boardHTML = (label: string) => `<!doctype html>
<html><head><meta charset="utf-8"></head><body>
  <div id="work-board" data-testid="work-board" data-work-board>
    <div data-work-matrix>
      <div data-board-column="ready" data-board-scroll-key="ready"
           style="height:120px; overflow-y:auto">${label}${cards}</div>
    </div>
  </div>
  <script src="/app.js"></script>
</body></html>`;

    await page.route('**/*', (route) => {
      const url = new URL(route.request().url());
      if (url.pathname === '/') {
        return route.fulfill({ contentType: 'text/html', body: boardHTML('Stale ') });
      }
      if (url.pathname === '/app.js') {
        return route.fulfill({ contentType: 'application/javascript', body: fs.readFileSync(APP_JS, 'utf8') });
      }
      return route.fulfill({ status: 404, body: 'not found' });
    });

    await page.goto('http://localhost/');

    // Build the replacement fragment here, in Node: Playwright serialises only
    // the callback's own source, so a closure over `boardHTML` is undefined in
    // the page and throws. Pass the markup in as an argument instead.
    const liveBoard = boardHTML('Live ').split('<body>')[1].split('<script')[0];

    // Scroll a real overflow container, then replace the board the way a morph
    // would (new nodes, same scroll key) between app.js's before/after hooks.
    const offset = await page.evaluate((fragment) => {
      const lane = document.querySelector('[data-board-scroll-key="ready"]') as HTMLElement;
      lane.scrollTop = 140;
      const target = '<hx-partial hx-target="#work-board" hx-swap="outerMorph"></hx-partial>';
      document.dispatchEvent(
        new CustomEvent('htmx:sse:before:message', { detail: { message: { data: target } } }),
      );
      const board = document.getElementById('work-board');
      if (!board) throw new Error('missing board');
      board.outerHTML = fragment;
      document.dispatchEvent(
        new CustomEvent('htmx:sse:after:message', { detail: { message: { data: target } } }),
      );
      const next = document.querySelector('[data-board-scroll-key="ready"]');
      return next ? (next as HTMLElement).scrollTop : -1;
    }, liveBoard);

    expect(offset).toBe(140);
    await expect(page.locator('[data-board-scroll-key="ready"]')).toContainText('Live');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // The reported defect: a card dragged to another column did not appear there
  // until the page was reloaded by hand. The exact-status write used to answer
  // with JSON, and the client "confirmed" the move by reloading the document —
  // which also tore down the live stream. The board frame must arrive in place
  // instead, with no navigation.
  test('a drop morphs the board in place instead of reloading the page', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (err) => errors.push(err.message));

    // The real board's shape: a card is a direct child of its lane
    // ([data-board-column]), which is what the optimistic paint appends to.
    const DROP_HTML = `<!doctype html>
<html><head><meta charset="utf-8"></head><body>
  <div id="work-board" data-testid="work-board" data-work-board data-board-status-map='{"ready":"ready","done":"done"}'>
    <section class="memory-board__lane" data-board-column="ready">
      <div id="card-task" draggable="true" data-board-card data-board-status="ready"
           data-canonical-id="w1">Task card</div>
      <span data-testid="lane-count">1</span>
    </section>
    <section class="memory-board__lane" data-board-column="done"><span data-testid="lane-count">0</span></section>
  </div>
  <script src="/htmx.min.js"></script>
  <script src="/app.js"></script>
</body></html>`;

    // What uiWorkSetStatus answers an htmx drop with: the re-rendered board.
    // The lane counts are server-rendered, so they are what proves the frame
    // landed rather than only the optimistic paint: the client cannot invent
    // them, and the paint alone would leave the destination reading 0.
    const DROPPED_FRAME =
      '<div id="work-board" data-testid="work-board" data-work-board data-board-status-map=\'{"ready":"ready","done":"done"}\'>' +
      '<section class="memory-board__lane" data-board-column="ready"><span data-testid="lane-count">0</span></section>' +
      '<section class="memory-board__lane" data-board-column="done"><span data-testid="lane-count">1</span>' +
      '<div id="card-task" draggable="true" data-board-card data-board-status="done" data-canonical-id="w1">Task card</div>' +
      '</section></div>';

    const posts: string[] = [];
    await page.route('**/*', (route) => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.pathname === '/work/items/w1/status' && request.method() === 'POST') {
        posts.push(request.postData() || '');
        return route.fulfill({ contentType: 'text/html', body: DROPPED_FRAME });
      }
      if (url.pathname === '/') {
        return route.fulfill({ contentType: 'text/html', body: DROP_HTML });
      }
      if (url.pathname === '/htmx.min.js' || url.pathname === '/app.js') {
        const file = url.pathname === '/htmx.min.js' ? HTMX_JS : APP_JS;
        return route.fulfill({ contentType: 'application/javascript', body: fs.readFileSync(file, 'utf8') });
      }
      return route.fulfill({ status: 404, body: 'not found' });
    });

    // A document reload would replace this token.
    await page.addInitScript(() => {
      (window as unknown as { __pageToken?: string }).__pageToken = 'first-load';
    });
    await page.goto('http://localhost/');
    expect(
      await page.evaluate(() => (window as unknown as { __pageToken?: string }).__pageToken),
    ).toBe('first-load');

    // One real drag gesture: start on the card, release over the destination lane.
    await page.evaluate(() => {
      const card = document.getElementById('card-task');
      const lane = document.querySelector('[data-board-column="done"]');
      if (!card || !lane) throw new Error('missing card or destination lane');
      const dt = new DataTransfer();
      const fire = (el: Element, type: string) =>
        el.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt }));
      fire(card, 'dragstart');
      fire(lane, 'dragover');
      fire(lane, 'drop');
      fire(card, 'dragend');
    });

    // The write went to the exact-status endpoint with the target lane...
    await expect.poll(() => posts.length).toBe(1);
    expect(posts[0]).toContain('status=done');

    // ...and its frame landed in place: the card is in the destination lane and
    // the server's own lane counts moved with it.
    await expect(page.locator('[data-board-column="done"] #card-task')).toHaveCount(1);
    await expect(page.locator('[data-board-column="ready"] #card-task')).toHaveCount(0);
    await expect(page.locator('[data-board-column="done"] [data-testid="lane-count"]')).toHaveText('1');
    await expect(page.locator('[data-board-column="ready"] [data-testid="lane-count"]')).toHaveText('0');

    // The swap cleared the pending mark the optimistic paint set, which only a
    // frame (or its failure path) can do.
    await expect(page.locator('#card-task')).not.toHaveAttribute('aria-busy', 'true');

    // No reload: the live stream was never torn down for a one-cell change.
    expect(
      await page.evaluate(() => (window as unknown as { __pageToken?: string }).__pageToken),
    ).toBe('first-load');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // The optimistic paint is a promise the frame has to keep. If the write never
  // lands, the board the user is looking at is wrong until something refreshes
  // it, so the client asks for the board and the frame reverts the paint.
  test('a failed move request is reconciled from the board', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (err) => errors.push(err.message));

    const FAIL_HTML = `<!doctype html>
<html><head><meta charset="utf-8"></head><body>
  <div id="work-board" data-work-board data-board-status-map='{"ready":"ready","done":"done"}'>
    <section class="memory-board__lane" data-board-column="ready">
      <div id="card-task" draggable="true" data-board-card data-board-status="ready"
           data-canonical-id="w1">Task card</div>
    </section>
    <section class="memory-board__lane" data-board-column="done"></section>
  </div>
  <script src="/htmx.min.js"></script>
  <script src="/app.js"></script>
</body></html>`;

    let refreshes = 0;
    await page.route('**/*', (route) => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.pathname === '/work/items/w1/status' && request.method() === 'POST') {
        return route.fulfill({ status: 502, body: 'bad gateway' });
      }
      if (url.pathname === '/work/board/partial' && request.method() === 'GET') {
        refreshes += 1;
        return route.fulfill({ contentType: 'text/html', body: FAIL_HTML.replace('id="work-board" ', 'id="work-board" data-testid="refreshed" ') });
      }
      if (url.pathname === '/') {
        return route.fulfill({ contentType: 'text/html', body: FAIL_HTML });
      }
      if (url.pathname === '/htmx.min.js' || url.pathname === '/app.js') {
        const file = url.pathname === '/htmx.min.js' ? HTMX_JS : APP_JS;
        return route.fulfill({ contentType: 'application/javascript', body: fs.readFileSync(file, 'utf8') });
      }
      return route.fulfill({ status: 404, body: 'not found' });
    });

    await page.goto('http://localhost/');

    await page.evaluate(() => {
      const card = document.getElementById('card-task');
      const lane = document.querySelector('[data-board-column="done"]');
      if (!card || !lane) throw new Error('missing card or destination lane');
      const dt = new DataTransfer();
      const fire = (el: Element, type: string) =>
        el.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt }));
      fire(card, 'dragstart');
      fire(lane, 'dragover');
      fire(lane, 'drop');
      fire(card, 'dragend');
    });

    // The paint happened, then the failed write asked for the board...
    await expect.poll(() => refreshes).toBe(1);
    // ...and the server's board (which still has the card in `ready`) replaced
    // the paint.
    await expect(page.locator('#work-board[data-testid="refreshed"]')).toHaveCount(1);
    await expect(page.locator('[data-board-column="ready"] #card-task')).toHaveCount(1);
    await expect(page.locator('[data-board-column="done"] #card-task')).toHaveCount(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // A board tab is left open for hours, so a session behind it expiring is the
  // most likely failure a drop meets. The gateway now answers an htmx request
  // whose session is gone with 200 + HX-Redirect (covered by
  // TestAuthLoginHTMXUsesRedirectHeader), so the browser navigates before a
  // swap. This spec models the remaining shape — something (a proxy, a stale
  // service worker) returns a full HTML page at 200 — where a status test
  // cannot see it and morphing a login page into #work-board would delete the
  // board. The body is the test: no board markup, no swap.
  test('an expired session during a drop does not put the sign-in page in the board', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (err) => errors.push(err.message));

    const SIGNED_IN_HTML = `<!doctype html>
<html><head><meta charset="utf-8"></head><body>
  <div id="work-board" data-work-board data-board-status-map='{"ready":"ready","done":"done"}'>
    <section class="memory-board__lane" data-board-column="ready">
      <div id="card-task" draggable="true" data-board-card data-board-status="ready"
           data-canonical-id="w1">Task card</div>
    </section>
    <section class="memory-board__lane" data-board-column="done"></section>
  </div>
  <script src="/htmx.min.js"></script>
  <script src="/app.js"></script>
</body></html>`;

    // What a proxy (or stale cache) serves instead of the frame: a full page at
    // 200. The gateway itself sends HX-Redirect for this case, so this mock
    // stands in for the third party, not the gateway.
    const SIGN_IN_PAGE = '<!doctype html><html><body>SIGN IN PAGE</body></html>';

    let refreshes = 0;
    await page.route('**/*', (route) => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.pathname === '/work/items/w1/status' && request.method() === 'POST') {
        return route.fulfill({ contentType: 'text/html', body: SIGN_IN_PAGE });
      }
      if (url.pathname === '/work/board/partial' && request.method() === 'GET') {
        refreshes += 1;
        return route.fulfill({ contentType: 'text/html', body: SIGN_IN_PAGE });
      }
      if (url.pathname === '/') {
        return route.fulfill({ contentType: 'text/html', body: SIGNED_IN_HTML });
      }
      if (url.pathname === '/htmx.min.js' || url.pathname === '/app.js') {
        const file = url.pathname === '/htmx.min.js' ? HTMX_JS : APP_JS;
        return route.fulfill({ contentType: 'application/javascript', body: fs.readFileSync(file, 'utf8') });
      }
      return route.fulfill({ status: 404, body: 'not found' });
    });

    // One load counter and one leak detector that survive the reload the client
    // is expected to perform: sessionStorage is per-commit, so a value written
    // before the navigation is still readable after it.
    await page.addInitScript(() => {
      sessionStorage.setItem('loads', String(Number(sessionStorage.getItem('loads') || '0') + 1));
      const watch = () => {
        new MutationObserver(() => {
          const text = document.body ? document.body.textContent || '' : '';
          if (text.indexOf('SIGN IN PAGE') !== -1) sessionStorage.setItem('leaked', '1');
        }).observe(document.body, { childList: true, subtree: true, characterData: true });
      };
      if (document.body) watch();
      else document.addEventListener('DOMContentLoaded', watch);
    });

    await page.goto('http://localhost/');
    await expect.poll(() => page.evaluate(() => sessionStorage.getItem('loads'))).toBe('1');

    await page.evaluate(() => {
      const card = document.getElementById('card-task');
      const lane = document.querySelector('[data-board-column="done"]');
      if (!card || !lane) throw new Error('missing card or destination lane');
      const dt = new DataTransfer();
      const fire = (el: Element, type: string) =>
        el.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt }));
      fire(card, 'dragstart');
      fire(lane, 'dragover');
      fire(lane, 'drop');
      fire(card, 'dragend');
    });

    // The page is loaded instead of recovering a board that is not there: a
    // document body answers "go to the sign-in page", not "ask for the board".
    await expect.poll(() => page.evaluate(() => sessionStorage.getItem('loads'))).toBe('2');
    expect(refreshes).toBe(0);

    // The sign-in page was never in the board, and the board is still there.
    expect(await page.evaluate(() => sessionStorage.getItem('leaked'))).toBeNull();
    await expect(page.locator('#work-board')).toHaveCount(1);
    await expect(page.locator('#work-board')).not.toContainText('SIGN IN');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // The recovery request is a swap into #work-board too, so it is covered by the
  // same guard: a second failure (the same expired session, or a proxy 5xx while
  // the gateway restarts) must not put its error body where the board was. One
  // attempt, then load the page — the board is unreachable either way.
  test('a board recovery that also fails does not replace the board with its error', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (err) => errors.push(err.message));

    const BOARD_HTML = `<!doctype html>
<html><head><meta charset="utf-8"></head><body>
  <div id="work-board" data-work-board data-board-status-map='{"ready":"ready","done":"done"}'>
    <section class="memory-board__lane" data-board-column="ready">
      <div id="card-task" draggable="true" data-board-card data-board-status="ready"
           data-canonical-id="w1">Task card</div>
    </section>
    <section class="memory-board__lane" data-board-column="done"></section>
  </div>
  <script src="/htmx.min.js"></script>
  <script src="/app.js"></script>
</body></html>`;

    let refreshes = 0;
    await page.route('**/*', (route) => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.pathname === '/work/items/w1/status' && request.method() === 'POST') {
        return route.fulfill({ status: 502, body: 'bad gateway' });
      }
      if (url.pathname === '/work/board/partial' && request.method() === 'GET') {
        refreshes += 1;
        return route.fulfill({ status: 401, contentType: 'application/json', body: '{"error":"unauthorized"}' });
      }
      if (url.pathname === '/') {
        return route.fulfill({ contentType: 'text/html', body: BOARD_HTML });
      }
      if (url.pathname === '/htmx.min.js' || url.pathname === '/app.js') {
        const file = url.pathname === '/htmx.min.js' ? HTMX_JS : APP_JS;
        return route.fulfill({ contentType: 'application/javascript', body: fs.readFileSync(file, 'utf8') });
      }
      return route.fulfill({ status: 404, body: 'not found' });
    });

    await page.addInitScript(() => {
      sessionStorage.setItem('loads', String(Number(sessionStorage.getItem('loads') || '0') + 1));
      const watch = () => {
        new MutationObserver(() => {
          const text = document.body ? document.body.textContent || '' : '';
          if (text.indexOf('bad gateway') !== -1 || text.indexOf('unauthorized') !== -1) {
            sessionStorage.setItem('leaked', '1');
          }
        }).observe(document.body, { childList: true, subtree: true, characterData: true });
      };
      if (document.body) watch();
      else document.addEventListener('DOMContentLoaded', watch);
    });

    await page.goto('http://localhost/');
    await expect.poll(() => page.evaluate(() => sessionStorage.getItem('loads'))).toBe('1');

    await page.evaluate(() => {
      const card = document.getElementById('card-task');
      const lane = document.querySelector('[data-board-column="done"]');
      if (!card || !lane) throw new Error('missing card or destination lane');
      const dt = new DataTransfer();
      const fire = (el: Element, type: string) =>
        el.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt }));
      fire(card, 'dragstart');
      fire(lane, 'dragover');
      fire(lane, 'drop');
      fire(card, 'dragend');
    });

    // One recovery attempt, then the page — not a second attempt in a loop.
    await expect.poll(() => page.evaluate(() => sessionStorage.getItem('loads'))).toBe('2');
    expect(refreshes).toBe(1);
    expect(await page.evaluate(() => sessionStorage.getItem('leaked'))).toBeNull();
    await expect(page.locator('#work-board')).toHaveCount(1);
    await expect(page.locator('#work-board')).not.toContainText('bad gateway');
    await expect(page.locator('#work-board')).not.toContainText('unauthorized');

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // htmx 4 reports a request that never got a response as `htmx:error` and swaps
  // nothing, so the board survives — but the card stays dimmed in a lane it may
  // never have reached. The write's outcome is unknown, so the paint is reverted
  // and the next live frame reports the truth.
  test('a move that never reaches the gateway puts the card back', async ({ page }) => {
    const errors: string[] = [];
    page.on('pageerror', (err) => errors.push(err.message));

    const BOARD_HTML = `<!doctype html>
<html><head><meta charset="utf-8"></head><body>
  <div id="work-board" data-work-board data-board-status-map='{"ready":"ready","done":"done"}'>
    <section class="memory-board__lane" data-board-column="ready">
      <div id="card-task" draggable="true" data-board-card data-board-status="ready"
           data-canonical-id="w1">Task card</div>
    </section>
    <section class="memory-board__lane" data-board-column="done"></section>
  </div>
  <script src="/htmx.min.js"></script>
  <script src="/app.js"></script>
</body></html>`;

    let refreshes = 0;
    await page.route('**/*', (route) => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.pathname === '/work/items/w1/status' && request.method() === 'POST') {
        return route.abort('failed');
      }
      if (url.pathname === '/work/board/partial' && request.method() === 'GET') {
        refreshes += 1;
        return route.fulfill({ contentType: 'text/html', body: BOARD_HTML });
      }
      if (url.pathname === '/') {
        return route.fulfill({ contentType: 'text/html', body: BOARD_HTML });
      }
      if (url.pathname === '/htmx.min.js' || url.pathname === '/app.js') {
        const file = url.pathname === '/htmx.min.js' ? HTMX_JS : APP_JS;
        return route.fulfill({ contentType: 'application/javascript', body: fs.readFileSync(file, 'utf8') });
      }
      return route.fulfill({ status: 404, body: 'not found' });
    });

    await page.goto('http://localhost/');

    await page.evaluate(() => {
      const card = document.getElementById('card-task');
      const lane = document.querySelector('[data-board-column="done"]');
      if (!card || !lane) throw new Error('missing card or destination lane');
      const dt = new DataTransfer();
      const fire = (el: Element, type: string) =>
        el.dispatchEvent(new DragEvent(type, { bubbles: true, cancelable: true, dataTransfer: dt }));
      fire(card, 'dragstart');
      fire(lane, 'dragover');
      fire(lane, 'drop');
      fire(card, 'dragend');
    });

    // The card is back where the drag started, without the pending mark...
    await expect(page.locator('[data-board-column="ready"] #card-task')).toHaveCount(1);
    await expect(page.locator('[data-board-column="done"] #card-task')).toHaveCount(0);
    await expect(page.locator('#card-task')).not.toHaveAttribute('aria-busy', 'true');
    // ...and no board request was spent on a network that is not answering.
    expect(refreshes).toBe(0);
    await expect(page.locator('#work-board')).toHaveCount(1);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

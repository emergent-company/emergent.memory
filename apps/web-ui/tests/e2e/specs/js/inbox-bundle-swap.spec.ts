import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic DOM-level spec for bundle expansion surviving a list swap.
//
// The inbox refreshes its list by swapping `#inbox-list` (out-of-band strip
// aside), which throws away every open `<details>`. inbox.js therefore records
// the bundle keys the user expanded and re-opens them after `htmx:afterSettle`.
// Without that restore, opening a bundle and receiving a live event (or acting
// on a row) collapses the thing the user was reading — the case this spec pins.
//
// The spec loads the shipped inbox.js verbatim into a bare page and uses a bare
// `<details data-inbox-bundle data-bundle-key>` skeleton: it pins the wiring
// (the toggle recorder and the settle-time restore), not the templ markup, which
// `TestInboxPageBundleRow` in the gateway suite covers. No gateway, no memory
// API, no auth — runs in the js-dom gate.

const INBOX_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/inbox.js',
);

const PAGE = `<div data-inbox-page data-scope="all" data-tab="all" data-project-id="">
    <div id="inbox-list" data-inbox-list>
      <details data-inbox-bundle data-bundle-key="branch-1">
        <summary>Branch one bundle</summary>
        <div data-notification-id="n1">member</div>
      </details>
      <details data-inbox-bundle data-bundle-key="branch-2">
        <summary>Branch two bundle</summary>
        <div data-notification-id="n2">member</div>
      </details>
    </div>
  </div>`;

// SWAPPED is what a settle-time fragment refresh puts in place of the list: the
// same bundles, freshly rendered and collapsed, as the server always sends them.
const SWAPPED = `<details data-inbox-bundle data-bundle-key="branch-1">
        <summary>Branch one bundle</summary>
        <div data-notification-id="n1">member</div>
      </details>
      <details data-inbox-bundle data-bundle-key="branch-2">
        <summary>Branch two bundle</summary>
        <div data-notification-id="n2">member</div>
      </details>
      <details data-inbox-bundle data-bundle-key="branch-3">
        <summary>Branch three bundle</summary>
        <div data-notification-id="n3">member</div>
      </details>`;

type Harness = { errors: string[] };

// boot serves the page body, installs the EventSource/fetch/htmx stubs inbox.js
// needs to initialise, then loads the shipped script. Page errors are captured
// in Node (they are also catchable there); unhandled rejections are captured in
// the page and read back with unhandledRejections, because the trap has to be
// installed before the script runs.
async function boot(page: Page, body: string): Promise<Harness> {
  const harness: Harness = { errors: [] };
  page.on('pageerror', (err) => harness.errors.push(err.message));
  await page.setContent(`<!doctype html><html><body data-active-project-id="p1">${body}</body></html>`);
  await page.evaluate(() => {
    const w = window as unknown as { __rejections: string[] };
    w.__rejections = [];
    window.addEventListener('unhandledrejection', (ev) => {
      w.__rejections.push(String((ev as PromiseRejectionEvent).reason));
    });

    w.EventSource = function (this: Record<string, unknown>) {
      this.addEventListener = function () {};
      this.close = function () {};
    };

    w.fetch = function () {
      return Promise.resolve({
        ok: true,
        json: function () {
          return Promise.resolve({ all: 0, unread: 0 });
        },
      });
    };

    w.htmx = { ajax: function () { return Promise.resolve(); } };
    w.MemoryScope = { path: function (p: string) { return p; } };
  });
  await page.addScriptTag({ path: INBOX_JS });
  return harness;
}

function bundleOpen(page: Page, key: string) {
  return page.locator(`[data-inbox-bundle][data-bundle-key="${key}"]`);
}

// toggleSettled waits until the queued `toggle` event has run. A <details>
// queues its toggle as a task after the activation, so a click resolving does
// not mean inbox.js has recorded the new state yet — and a swap in that window
// would test a race the browser never runs (a real list refresh arrives long
// after the toggle). Two frames plus a macrotask puts us past it.
async function toggleSettled(page: Page): Promise<void> {
  await page.evaluate(
    () =>
      new Promise<void>((resolve) => {
        requestAnimationFrame(() =>
          requestAnimationFrame(() => setTimeout(resolve, 0)),
        );
      }),
  );
}

// settle replaces the list with freshly rendered (collapsed) bundles and
// delivers the event htmx fires once the swapped content is in the DOM. htmx
// dispatches it on the swapping element, so it is dispatched on #inbox-list (it
// bubbles up to the document listener inbox.js installs).
async function settle(page: Page, markup: string): Promise<void> {
  await page.evaluate((html: string) => {
    const list = document.getElementById('inbox-list');
    if (!list) throw new Error('#inbox-list missing');
    list.innerHTML = html;
    list.dispatchEvent(new Event('htmx:afterSettle', { bubbles: true }));
  }, markup);
}

// unhandledRejections reads the page-side trap installed by boot. Reading the
// Node-side harness here would assert on an array nothing writes.
async function unhandledRejections(page: Page): Promise<string[]> {
  return page.evaluate(() => {
    const w = window as unknown as { __rejections: string[] };
    return w.__rejections.slice();
  });
}

test('an opened bundle is re-opened after a list swap', async ({ page }) => {
  const h = await boot(page, PAGE);

  // The user expands branch-1 and leaves branch-2 alone.
  await bundleOpen(page, 'branch-1').locator('summary').click();
  await expect(bundleOpen(page, 'branch-1')).toHaveJSProperty('open', true);
  await expect(bundleOpen(page, 'branch-2')).toHaveJSProperty('open', false);
  await toggleSettled(page);

  await settle(page, SWAPPED);

  // The swap replaced every node, so the restore is what re-opens it…
  await expect(bundleOpen(page, 'branch-1')).toHaveJSProperty('open', true);
  // …without opening a bundle the user never expanded, and without failing on a
  // bundle key that did not exist before the swap.
  await expect(bundleOpen(page, 'branch-2')).toHaveJSProperty('open', false);
  await expect(bundleOpen(page, 'branch-3')).toHaveJSProperty('open', false);

  expect(h.errors).toEqual([]);
  expect(await unhandledRejections(page)).toEqual([]);
});

test('a bundle closed after being opened stays closed across a swap', async ({ page }) => {
  const h = await boot(page, PAGE);

  // Open then close: the record must drop the key, not latch on "ever opened".
  await bundleOpen(page, 'branch-1').locator('summary').click();
  await expect(bundleOpen(page, 'branch-1')).toHaveJSProperty('open', true);
  await toggleSettled(page);
  await bundleOpen(page, 'branch-1').locator('summary').click();
  await expect(bundleOpen(page, 'branch-1')).toHaveJSProperty('open', false);
  await toggleSettled(page);

  await settle(page, SWAPPED);

  await expect(bundleOpen(page, 'branch-1')).toHaveJSProperty('open', false);
  expect(h.errors).toEqual([]);
  expect(await unhandledRejections(page)).toEqual([]);
});

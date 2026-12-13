import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic DOM-level regression spec for the inbox filter chips vs the
// view-wide "Mark all read" action.
//
// The "Needs action" chip used to carry `data-inbox-action=""` — the same
// attribute the "Mark all read" button uses as its hook. inbox.js's click
// handler selects on `closest("[data-notif-action], [data-inbox-action]")` and
// branches on presence only, so clicking the chip posted mark-all-read for the
// whole view instead of navigating to the filtered view, silently clearing every
// unread indicator. The chip's marker is now `data-inbox-action-chip`, which the
// handler does not select, so a chip click is a plain navigation and only the
// real button posts mark-all-read.

const INBOX_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/inbox.js',
);

function body(): string {
  return `<div data-inbox-page data-scope="all" data-tab="all" data-project-id="">
    <a href="/inbox?action=1" data-inbox-action-chip="">Needs action</a>
    <button type="button" data-inbox-action="mark-all-read">Mark all read</button>
  </div>`;
}

interface Call {
  url: string;
  method: string;
}

async function boot(page: Page): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));
  await page.setContent(
    `<!doctype html><html><head><base href="http://memory.local/"></head><body>${body()}</body></html>`,
  );
  await page.evaluate(() => {
    const w = window as unknown as {
      __calls: Call[];
      EventSource: unknown;
      fetch: unknown;
    };
    w.__calls = [];
    w.EventSource = function (this: Record<string, unknown>, url: string) {
      this.url = url;
      this.addEventListener = function () {};
      this.close = function () {};
    };
    w.fetch = function (url: string, opts?: RequestInit) {
      w.__calls.push({
        url: String(url),
        method: (opts && opts.method) || 'GET',
      });
      return Promise.resolve({ ok: true, json: () => Promise.resolve({ unread: 0 }) });
    };
  });
  await page.addScriptTag({ path: INBOX_JS });
  return errors;
}

async function click(page: Page, selector: string): Promise<Call[]> {
  return page.evaluate((sel) => {
    const el = document.querySelector(sel);
    if (!el) throw new Error(`${sel} not found`);
    el.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }));
    return (window as unknown as { __calls: Call[] }).__calls;
  }, selector);
}

function markAllCalls(calls: Call[]): Call[] {
  return calls.filter((c) => c.url.includes('/api/notifications/mark-all-read'));
}

test('the Needs action chip navigates instead of marking everything read', async ({ page }) => {
  const errors = await boot(page);
  const calls = await click(page, '[data-inbox-action-chip]');
  expect(markAllCalls(calls)).toHaveLength(0);
  expect(errors).toEqual([]);
});

test('the Mark all read button posts the view-wide mutation', async ({ page }) => {
  const errors = await boot(page);
  const calls = await click(page, '[data-inbox-action="mark-all-read"]');
  const mark = markAllCalls(calls);
  expect(mark).toHaveLength(1);
  expect(mark[0].method).toBe('POST');
  expect(mark[0].url).toContain('/api/notifications/mark-all-read?scope=all');
  expect(errors).toEqual([]);
});

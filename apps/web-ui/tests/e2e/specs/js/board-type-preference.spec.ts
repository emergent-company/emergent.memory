import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic DOM-level wiring spec for the work board's remembered object type
// (#2134): the shipped gateway/webui/static/js/app.js is loaded verbatim into a
// bare page and driven against the same tab hooks work.templ emits — the
// work-board-type-tabs list, role="tab" pills and their data-testid names.
// It proves the last picked type is stored per project, a bare /work/board
// redirects to it while preserving the execution filter, an explicit ?type=
// updates storage, and a remembered type the board no longer offers does not
// redirect (the default stays selected and storage is repaired).

const APP_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/app.js',
);

const STORAGE_PREFIX = 'memory.workboard.type.v1';
const GLOBAL_KEY = `${STORAGE_PREFIX}:global`;
const TYPES = ['Bug', 'Task', 'Note'];

function skeleton(activeType: string, base = ''): string {
  const tabs = TYPES.map(
    (name) => `
      <a role="tab" href="${base}/work/board?type=${encodeURIComponent(name)}"
         aria-selected="${name === activeType ? 'true' : 'false'}"
         data-testid="work-type-tab-${name}">${name}</a>`,
  ).join('');

  return `<!doctype html><html><body data-org-id="org1" data-project-id="proj1">
  <div id="work-board-tabs" data-testid="work-board-tabs">
    <div role="tablist" aria-label="Work type" data-testid="work-board-type-tabs">${tabs}</div>
  </div>
  <div id="work-board" data-work-board><div data-work-matrix></div></div>
</body></html>`;
}

// routeBoard serves the board for both bare and scoped paths, selecting the
// active tab from ?type= (falling back to the first type, exactly as
// resolveBoardType does server-side). The page body scopes storage under
// /o/org1/p/proj1; a test that wants the global scope passes an empty scope
// body via the route helper options.
async function routeBoard(
  page: Page,
  opts: { scope?: boolean } = {},
): Promise<string[]> {
  const scope = opts.scope !== false;
  const base = scope ? '/o/org1/p/proj1' : '';
  const requests: string[] = [];
  await page.route('http://memory.test/**', (route) => {
    const url = new URL(route.request().url());
    requests.push(url.pathname + url.search);
    const wanted = (url.searchParams.get('type') || '').trim();
    const active = TYPES.includes(wanted) ? wanted : TYPES[0];
    const html = scope
      ? skeleton(active, base)
      : skeleton(active).replace(
          '<body data-org-id="org1" data-project-id="proj1">',
          '<body>',
        );
    return route.fulfill({ contentType: 'text/html', body: html });
  });
  return requests;
}

async function seed(page: Page, key: string, value: string): Promise<void> {
  await page.evaluate(
    ([k, v]) => localStorage.setItem(k, v),
    [key, value] as const,
  );
}

async function loadApp(page: Page): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));
  await page.addScriptTag({ path: APP_JS });
  return errors;
}

test.describe('work board remembered type (#2134)', () => {
  test('opening the bare board restores the last picked type', async ({ page }) => {
    const requests = await routeBoard(page);
    await page.goto('http://memory.test/o/org1/p/proj1/work/board');
    await seed(page, `${STORAGE_PREFIX}:/o/org1/p/proj1`, 'Task');

    const errors = await loadApp(page);

    await page.waitForURL('**/work/board?type=Task');
    expect(requests[requests.length - 1]).toBe(
      '/o/org1/p/proj1/work/board?type=Task',
    );
    await expect(page.locator('[data-testid="work-type-tab-Task"]')).toHaveAttribute(
      'aria-selected',
      'true',
    );
    expect(
      await page.evaluate((k) => localStorage.getItem(k), `${STORAGE_PREFIX}:/o/org1/p/proj1`),
    ).toBe('Task');
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('restoring the remembered type keeps the execution filter', async ({ page }) => {
    const requests = await routeBoard(page);
    await page.goto(
      'http://memory.test/o/org1/p/proj1/work/board?execFilter=1&exec=blocked&exec=idle',
    );
    await seed(page, `${STORAGE_PREFIX}:/o/org1/p/proj1`, 'Note');

    const errors = await loadApp(page);

    await page.waitForURL((url) => url.searchParams.get('type') === 'Note');
    const last = new URL(requests[requests.length - 1], 'http://memory.test');
    expect(last.pathname).toBe('/o/org1/p/proj1/work/board');
    expect(last.searchParams.get('type')).toBe('Note');
    expect(last.searchParams.get('execFilter')).toBe('1');
    expect(last.searchParams.getAll('exec')).toEqual(['blocked', 'idle']);
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('picking a tab stores the type for the next visit', async ({ page }) => {
    await routeBoard(page);
    await page.goto('http://memory.test/o/org1/p/proj1/work/board');
    const errors = await loadApp(page);

    await expect
      .poll(() =>
        page.evaluate((k) => localStorage.getItem(k), `${STORAGE_PREFIX}:/o/org1/p/proj1`),
      )
      .toBe('Bug');

    await page.locator('[data-testid="work-type-tab-Task"]').click();
    await page.waitForURL('**/work/board?type=Task');

    expect(
      await page.evaluate((k) => localStorage.getItem(k), `${STORAGE_PREFIX}:/o/org1/p/proj1`),
    ).toBe('Task');
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('an explicit type in the URL updates the remembered type', async ({ page }) => {
    await routeBoard(page);
    await page.goto('http://memory.test/o/org1/p/proj1/work/board?type=Note');
    const errors = await loadApp(page);

    await expect
      .poll(() =>
        page.evaluate((k) => localStorage.getItem(k), `${STORAGE_PREFIX}:/o/org1/p/proj1`),
      )
      .toBe('Note');
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('a remembered type the board does not offer does not redirect', async ({ page }) => {
    const requests = await routeBoard(page);
    await page.goto('http://memory.test/o/org1/p/proj1/work/board');
    await seed(page, `${STORAGE_PREFIX}:/o/org1/p/proj1`, 'DeletedType');

    const errors = await loadApp(page);
    await page.waitForTimeout(100);

    expect(requests).toEqual(['/o/org1/p/proj1/work/board']);
    expect(new URL(page.url()).searchParams.has('type')).toBe(false);
    await expect
      .poll(() =>
        page.evaluate((k) => localStorage.getItem(k), `${STORAGE_PREFIX}:/o/org1/p/proj1`),
      )
      .toBe('Bug');
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('storage is keyed per project scope', async ({ page }) => {
    await routeBoard(page);
    await page.goto('http://memory.test/o/org1/p/proj1/work/board');
    await page.evaluate((k) => localStorage.setItem(k, 'Note'), GLOBAL_KEY);
    await seed(page, `${STORAGE_PREFIX}:/o/org1/p/proj1`, 'Task');

    const errors = await loadApp(page);

    await page.waitForURL('**/work/board?type=Task');
    expect(await page.evaluate((k) => localStorage.getItem(k), GLOBAL_KEY)).toBe('Note');
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

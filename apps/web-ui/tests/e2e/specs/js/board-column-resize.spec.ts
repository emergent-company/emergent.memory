import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic DOM-level wiring spec for work-board column resizing (#1484): the
// shipped gateway/webui/static/js/app.js is loaded verbatim into a bare page and
// driven against a skeleton that pins only the hooks the client delegates on —
// data-work-matrix, data-work-columns, data-work-board-grid and
// data-work-col-resize. It does not assert on template output (the Go suite
// does that); it asserts the client arithmetic: the 280px floor, every row grid
// in a matrix rewritten together, the width persisted per project, that only a
// resized column is pinned to pixels while the rest keep the server's
// responsive share, and the persisted widths re-applied after a board swap.
//
// The skeleton carries a few inline rules for the grip so a real pointer can hit
// it; those are hit-test scaffolding, not the shipped stylesheet.

const APP_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/app.js',
);

const STORAGE_PREFIX = 'memory.workboard.columnwidths.v1';
const GLOBAL_KEY = `${STORAGE_PREFIX}:global`;
const STATUSES = ['ready', 'in_progress', 'done'];

// 1200px matrix, 192px (12rem) label column, three 1px gaps and three columns
// sharing the rest: ≈335px each. The client never writes that share into the
// markup — an unresized column keeps `minmax(17.5rem, 1fr)` — so the number is
// only used to bound a drag's arithmetic.
const FILL = 335;
const SHARE = 'minmax(17.5rem, 1fr)';

function skeleton(bodyAttrs = ''): string {
  const grips = STATUSES.map(
    (s) => `
        <div class="relative">
          <span>${s}</span>
          <div class="memory-board__col-resize" data-work-col-resize="${s}"
               role="separator" aria-orientation="vertical" aria-valuemin="280"
               tabindex="0"></div>
        </div>`,
  ).join('');
  const lanes = STATUSES.map(
    (s) => `<section class="memory-board__lane" data-board-column="${s}"></section>`,
  ).join('');

  return `<!doctype html><html><head><style>
  /* Hit-test scaffolding for the grip, plus the real grid layout the shipped
     stylesheet gives [data-work-board-grid] — the client measures a column's
     rendered width to start a resize, so a skeleton without the grid would
     measure the whole row. */
  [data-work-board-grid] { display: grid; gap: 1px; }
  .memory-board__col-resize { display: block; width: 8px; height: 24px; }
  </style></head><body ${bodyAttrs}>
  <div id="work-board" data-work-board>
    <div data-work-matrix data-work-columns="${STATUSES.join(',')}" style="width:1200px">
      <div data-work-board-grid style="grid-template-columns: 12rem repeat(3, minmax(17.5rem, 1fr))">
        <div>Execution</div>${grips}
      </div>
      <div data-work-board-grid style="grid-template-columns: 12rem repeat(3, minmax(17.5rem, 1fr))">
        <div>Working</div>${lanes}
      </div>
    </div>
  </div>
</body></html>`;
}

interface Seed {
  key: string;
  value: unknown;
}

// boot opens a real HTTP origin (localStorage needs one), seeds storage, then
// loads the shipped script. Seeding happens before app.js: it applies the
// persisted widths at init.
async function boot(
  page: Page,
  opts: { seed?: Seed; bodyAttrs?: string } = {},
): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));

  const html = skeleton(opts.bodyAttrs);
  await page.route('http://memory.test/**', (route) =>
    route.fulfill({ contentType: 'text/html', body: html }),
  );
  await page.goto('http://memory.test/');

  await page.evaluate((seed) => {
    localStorage.clear();
    if (seed) localStorage.setItem(seed.key, JSON.stringify(seed.value));
  }, opts.seed ?? null);

  await page.addScriptTag({ path: APP_JS });
  return errors;
}

const grid = (page: Page, index: number) => page.locator('[data-work-board-grid]').nth(index);
const grip = (page: Page, status: string) =>
  page.locator(`[data-work-col-resize="${status}"]`);

// dragGrip drags a column separator by dx pixels with a real mouse: the grip is
// only useful if a pointer can actually reach and hold it.
async function dragGrip(page: Page, status: string, dx: number): Promise<void> {
  const box = await grip(page, status).boundingBox();
  if (!box) throw new Error(`no bounding box for the ${status} grip`);
  const x = box.x + box.width / 2;
  const y = box.y + box.height / 2;
  await page.mouse.move(x, y);
  await page.mouse.down();
  await page.mouse.move(x + dx, y, { steps: 5 });
  await page.mouse.up();
}

// partsOf splits a grid's inline template into its column tracks, so an
// assertion can name the track of one status without re-deriving the string.
function partsOf(style: string | null): string[] {
  const value = ((style || '').split('grid-template-columns:').pop()?.trim() ?? '')
    .replace(/;+\s*$/, '');
  return value.match(/minmax\([^)]*\)|[^\s]+/g) ?? [];
}

// storedWidth reads back the persisted width for one status.
async function storedWidth(page: Page, status: string): Promise<number | undefined> {
  const raw = await page.evaluate((k) => localStorage.getItem(k), GLOBAL_KEY);
  const map = raw ? (JSON.parse(raw) as Record<string, number>) : {};
  return map[status];
}

test.describe('work board columns — resize (#1484)', () => {
  test('an unresized board keeps the server template and pins nothing', async ({ page }) => {
    const errors = await boot(page);

    // No stored width: the client must not rewrite the template. Freezing the
    // responsive share into pixels here is what made every live frame that came
    // back as the server template re-freeze from a different width — the board
    // jumped on each re-render.
    for (const i of [0, 1]) {
      const style = (await grid(page, i).getAttribute('style')) || '';
      expect(style).not.toMatch(/\d+px/);
      expect(style).toContain('minmax(17.5rem, 1fr)');
    }
    expect(await storedWidth(page, 'in_progress')).toBeUndefined();

    expect(errors).toEqual([]);
  });

  test('dragging a separator pins that column in every row grid and persists it', async ({ page }) => {
    const errors = await boot(page);

    await dragGrip(page, 'in_progress', 120);

    for (const i of [0, 1]) {
      const parts = partsOf(await grid(page, i).getAttribute('style'));
      // 12rem label, then ready / in_progress / done.
      expect(parts[0]).toBe('12rem');
      expect(parts[1]).toBe(SHARE);
      expect(parts[3]).toBe(SHARE);
      // The dragged column starts from the width it occupied on screen.
      expect(Math.abs(parseInt(parts[2], 10) - (FILL + 120))).toBeLessThanOrEqual(2);
    }

    const widened = await storedWidth(page, 'in_progress');
    expect(widened).toBeGreaterThan(FILL);
    await expect(grip(page, 'in_progress')).toHaveAttribute('aria-valuenow', String(widened));

    expect(errors).toEqual([]);
  });

  test('never shrinks a column below the 280px floor', async ({ page }) => {
    const errors = await boot(page);

    await dragGrip(page, 'ready', -600);

    for (const i of [0, 1]) {
      const parts = partsOf(await grid(page, i).getAttribute('style'));
      expect(parts.slice(0, 2)).toEqual(['12rem', '280px']);
    }
    await expect(grip(page, 'ready')).toHaveAttribute('aria-valuenow', '280');
    expect(await storedWidth(page, 'ready')).toBe(280);

    expect(errors).toEqual([]);
  });

  test('re-applies the persisted widths on load and after a board swap', async ({ page }) => {
    const errors = await boot(page, { seed: { key: GLOBAL_KEY, value: { in_progress: 420 } } });

    // A stored width pins that column; the others keep the server template's
    // responsive share rather than a frozen pixel share.
    for (const i of [0, 1]) {
      expect(partsOf(await grid(page, i).getAttribute('style'))).toEqual([
        '12rem',
        SHARE,
        '420px',
        SHARE,
      ]);
    }
    await expect(grip(page, 'in_progress')).toHaveAttribute('aria-valuenow', '420');

    // A live board frame morphs #work-board back to the server template; the
    // persisted widths must be repainted over it.
    await page.evaluate(() => {
      document.querySelectorAll('[data-work-board-grid]').forEach((el) => {
        (el as HTMLElement).style.gridTemplateColumns =
          '12rem repeat(3, minmax(17.5rem, 1fr))';
      });
      document.dispatchEvent(
        new CustomEvent('htmx:after:swap', {
          detail: { ctx: { target: document.getElementById('work-board') } },
        }),
      );
    });

    for (const i of [0, 1]) {
      expect(partsOf(await grid(page, i).getAttribute('style'))).toEqual([
        '12rem',
        SHARE,
        '420px',
        SHARE,
      ]);
    }

    expect(errors).toEqual([]);
  });

  // A swap elsewhere in the document must not relayout the board: the hook that
  // re-applies widths rewrites every matrix's template, which the user sees as
  // the board moving for an unrelated update.
  test('a swap outside the board leaves its template alone', async ({ page }) => {
    const errors = await boot(page, { seed: { key: GLOBAL_KEY, value: { in_progress: 420 } } });

    const before = await grid(page, 0).getAttribute('style');
    await page.evaluate(() => {
      const elsewhere = document.createElement('div');
      elsewhere.id = 'unrelated';
      document.body.appendChild(elsewhere);
      document.dispatchEvent(
        new CustomEvent('htmx:after:swap', {
          detail: { ctx: { target: elsewhere } },
        }),
      );
    });

    expect(await grid(page, 0).getAttribute('style')).toBe(before);

    expect(errors).toEqual([]);
  });

  test('the focusable separator resizes from the keyboard', async ({ page }) => {
    const errors = await boot(page);

    await grip(page, 'done').focus();
    await page.keyboard.press('ArrowRight');

    for (const i of [0, 1]) {
      const parts = partsOf(await grid(page, i).getAttribute('style'));
      expect(parts.slice(0, 3)).toEqual(['12rem', SHARE, SHARE]);
      expect(Math.abs(parseInt(parts[3], 10) - (FILL + 24))).toBeLessThanOrEqual(2);
    }

    const widened = await storedWidth(page, 'done');
    expect(widened).toBeGreaterThan(FILL);
    await expect(grip(page, 'done')).toHaveAttribute('aria-valuenow', String(widened));

    expect(errors).toEqual([]);
  });

  test('widths are scoped to the project, not shared across projects', async ({ page }) => {
    const other = `${STORAGE_PREFIX}:/o/org-1/p/proj-B`;
    const mine = `${STORAGE_PREFIX}:/o/org-1/p/proj-A`;
    const errors = await boot(page, {
      bodyAttrs: 'data-org-id="org-1" data-project-id="proj-A"',
      seed: { key: other, value: { in_progress: 420 } },
    });

    // Another project's widths are not ours to apply...
    expect(await grid(page, 0).getAttribute('style')).not.toContain('420px');
    expect(await storedWidth(page, 'in_progress')).toBeUndefined();

    // ...and a drag writes this project's key, leaving the other untouched.
    await dragGrip(page, 'ready', 50);
    const ready = await page.evaluate((k) => localStorage.getItem(k), mine);
    expect(JSON.parse(ready ?? '{}').ready).toBeGreaterThan(FILL);
    expect(await page.evaluate((k) => localStorage.getItem(k), other)).toBe(
      JSON.stringify({ in_progress: 420 }),
    );

    expect(errors).toEqual([]);
  });
});

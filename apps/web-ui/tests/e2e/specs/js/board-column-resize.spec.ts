import { test, expect, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic DOM-level wiring spec for work-board column resizing (#1484): the
// shipped gateway/webui/static/js/app.js is loaded verbatim into a bare page and
// driven against a skeleton that pins only the hooks the client delegates on —
// data-work-matrix, data-work-columns, data-work-board-grid and
// data-work-col-resize. It does not assert on template output (the Go suite
// does that); it asserts the client arithmetic: the 280px floor, every row grid
// in a matrix rewritten together, the width persisted per project, and the
// persisted widths re-applied after an htmx swap of #work-board.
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

// 1200px matrix, 192px (12rem) label column, three columns → an even 336px
// share each, which is what the client makes explicit on load.
const FILL = 336;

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

test.describe('work board columns — resize (#1484)', () => {
  test('dragging a separator widens that column in every row grid and persists it', async ({ page }) => {
    const errors = await boot(page);

    await expect(grid(page, 0)).toHaveAttribute('style', new RegExp(`${FILL}px`));

    await dragGrip(page, 'in_progress', 120);

    const widened = `${FILL + 120}px`;
    for (const i of [0, 1]) {
      const style = await grid(page, i).getAttribute('style');
      expect(style).toContain(`12rem ${FILL}px ${widened} ${FILL}px`);
    }
    await expect(grip(page, 'in_progress')).toHaveAttribute('aria-valuenow', String(FILL + 120));
    expect(
      await page.evaluate((k) => localStorage.getItem(k), GLOBAL_KEY),
    ).toBe(JSON.stringify({ in_progress: FILL + 120 }));

    expect(errors).toEqual([]);
  });

  test('never shrinks a column below the 280px floor', async ({ page }) => {
    const errors = await boot(page);

    await dragGrip(page, 'ready', -600);

    for (const i of [0, 1]) {
      expect(await grid(page, i).getAttribute('style')).toContain(`12rem 280px ${FILL}px ${FILL}px`);
    }
    await expect(grip(page, 'ready')).toHaveAttribute('aria-valuenow', '280');
    expect(
      await page.evaluate((k) => localStorage.getItem(k), GLOBAL_KEY),
    ).toBe(JSON.stringify({ ready: 280 }));

    expect(errors).toEqual([]);
  });

  test('re-applies the persisted widths on load and after an htmx swap', async ({ page }) => {
    const errors = await boot(page, { seed: { key: GLOBAL_KEY, value: { in_progress: 420 } } });

    // A stored width replaces that column's share; the others keep the server
    // template's equal share.
    for (const i of [0, 1]) {
      expect(await grid(page, i).getAttribute('style')).toContain(
        `12rem ${FILL}px 420px ${FILL}px`,
      );
    }
    await expect(grip(page, 'in_progress')).toHaveAttribute('aria-valuenow', '420');

    // A live board frame morphs #work-board back to the server template; the
    // persisted widths must be repainted over it.
    await page.evaluate(() => {
      document.querySelectorAll('[data-work-board-grid]').forEach((el) => {
        (el as HTMLElement).style.gridTemplateColumns =
          '12rem repeat(3, minmax(17.5rem, 1fr))';
      });
      document.dispatchEvent(new Event('htmx:after:swap'));
    });

    for (const i of [0, 1]) {
      expect(await grid(page, i).getAttribute('style')).toContain(
        `12rem ${FILL}px 420px ${FILL}px`,
      );
    }

    expect(errors).toEqual([]);
  });

  test('the focusable separator resizes from the keyboard', async ({ page }) => {
    const errors = await boot(page);

    await grip(page, 'done').focus();
    await page.keyboard.press('ArrowRight');

    for (const i of [0, 1]) {
      expect(await grid(page, i).getAttribute('style')).toContain(
        `12rem ${FILL}px ${FILL}px ${FILL + 24}px`,
      );
    }
    await expect(grip(page, 'done')).toHaveAttribute('aria-valuenow', String(FILL + 24));
    expect(
      await page.evaluate((k) => localStorage.getItem(k), GLOBAL_KEY),
    ).toBe(JSON.stringify({ done: FILL + 24 }));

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
    await expect(grid(page, 0)).toHaveAttribute('style', new RegExp(`${FILL}px`));
    expect(await grid(page, 0).getAttribute('style')).not.toContain('420px');

    // ...and a drag writes this project's key, leaving the other untouched.
    await dragGrip(page, 'ready', 50);
    expect(await page.evaluate((k) => localStorage.getItem(k), mine)).toBe(
      JSON.stringify({ ready: FILL + 50 }),
    );
    expect(await page.evaluate((k) => localStorage.getItem(k), other)).toBe(
      JSON.stringify({ in_progress: 420 }),
    );

    expect(errors).toEqual([]);
  });
});

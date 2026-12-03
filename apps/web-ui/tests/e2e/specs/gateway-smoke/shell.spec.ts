import { test, expect } from '@playwright/test';

// Mobile shell smoke (#564). Runs in the gateway-smoke suite, i.e. on the
// `dev -> main` promotion PR and on pushes to `main` — not on a feature PR.
// These are the browser contracts the session-mode shell suite pins but which
// no gate covered: pinch-zoom meta, no horizontal overflow at a phone width, a
// keyboard-operable sidebar trigger, and the chat session rail as a bounded
// overlay.
const PHONE = { width: 390, height: 844 };

async function noHorizontalOverflow(page: import('@playwright/test').Page) {
  const widths = await page.evaluate(() => ({
    scroll: document.documentElement.scrollWidth,
    client: document.documentElement.clientWidth,
  }));
  expect(widths.scroll).toBeLessThanOrEqual(widths.client + 1);
}

test.describe('Mobile shell', () => {
  test('viewport allows pinch zoom and keeps safe-area cover', async ({ page }) => {
    await page.goto('/agents');
    const content = await page
      .locator('meta[name="viewport"]')
      .getAttribute('content');
    expect(content).toBeTruthy();
    expect(content!).toContain('viewport-fit=cover');
    expect(content!).not.toMatch(/user-scalable\s*=\s*no/i);
    expect(content!).not.toMatch(/maximum-scale\s*=\s*1(\.0)?\b/i);
  });

  test('pages do not overflow horizontally at 390px', async ({ page }) => {
    await page.setViewportSize(PHONE);
    for (const path of ['/agents', '/objects', '/documents', '/inbox', '/board', '/data-sources', '/search', '/work/insights']) {
      await page.goto(path);
      await noHorizontalOverflow(page);
    }
  });

  // #1829: the insights page's two dense tables each render a narrow-only stacked
  // list beside them, but the 390px evidence was an author's screenshot and the
  // feed list was never asserted — a regression that dropped it (or un-hid the
  // four-column table at phone width) passed every gate. The dwell list is here
  // for the same reason: it is the other half of the same reflow class and had
  // to be fixed twice in #1825.
  test('work insights reflows both tables to stacked lists at 390px', async ({ page }) => {
    await page.setViewportSize(PHONE);
    await page.goto('/work/insights');

    // The populated page, not the section's error card: the mock serves the
    // stats payload so the two layouts below are the real ones.
    await expect(page.getByTestId('work-insights-stats')).toBeVisible();

    await expect(page.getByTestId('work-insights-feed')).toBeHidden();
    const feed = page.getByTestId('work-insights-feed-mobile');
    await expect(feed).toBeVisible();
    await expect(feed.getByTestId('insights-feed-day-mobile').first()).toBeVisible();
    await expect(feed.getByTestId('insights-feed-day-mobile')).toHaveCount(10);

    await expect(page.getByTestId('work-insights-dwell')).toBeHidden();
    await expect(page.getByTestId('work-insights-dwell-mobile')).toBeVisible();

    await noHorizontalOverflow(page);
  });

  test('the sidebar trigger is a keyboard-operable button', async ({ page }) => {
    await page.setViewportSize(PHONE);
    await page.goto('/agents');

    const trigger = page.locator(
      '#_layout-topbar label[for="_layout-sidebar-toggle-trigger"]',
    );
    await expect(trigger).toHaveAttribute('role', 'button');
    await expect(trigger).toHaveAttribute('tabindex', '0');
    await expect(trigger).toHaveAttribute('aria-controls', '_layout-sidebar');

    const toggle = page.locator('#_layout-sidebar-toggle-trigger');
    await expect(toggle).not.toBeChecked();
    await trigger.focus();
    await page.keyboard.press('Enter');
    await expect(toggle).toBeChecked();
    await expect(trigger).toHaveAttribute('aria-expanded', 'true');
  });

  test('the chat session rail opens as a bounded overlay', async ({ page }) => {
    await page.setViewportSize(PHONE);
    await page.goto('/chat');

    const rail = page.locator('#chat-rail');
    const backdrop = page.locator('#chat-rail-backdrop');
    await expect(rail).toBeHidden();

    await page.getByRole('button', { name: 'Toggle session list' }).click();
    await expect(rail).toBeVisible();
    await expect(backdrop).toBeVisible();
    expect(await rail.evaluate((el) => getComputedStyle(el).position)).toBe('fixed');

    await backdrop.click({ position: { x: PHONE.width - 12, y: 200 } });
    await expect(rail).toBeHidden();
  });
});

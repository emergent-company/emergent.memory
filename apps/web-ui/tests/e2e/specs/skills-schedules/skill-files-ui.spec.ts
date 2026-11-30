import { test, expect, type Page, type APIResponse } from '@playwright/test';
import { expectAppPage, goto } from '../../helpers/page';
import { memoryAuthHeaders } from '../../helpers/objects';
import { readBootstrap } from '../../helpers/bootstrap';

// Skill bundle Files panel: gateway/skills_files.templ + skills_files.go.
//
// The panel is read-only: it lists a skill's stored files (path, size, download)
// and renders one file's text on demand through a second gateway request. The
// bundle itself is seeded through the memory API — the gateway exposes only the
// read routes (PR D), so a spec cannot create files by clicking, and the panel's
// subject is the read surface anyway.
//
// A 404 on the seeding PUT is a hard failure naming the reason, not a skip: the
// seeded assertions are the only coverage of the listing, preview and download
// routes, and a skip would let a regression in any of them pass unnoticed. The
// empty-state assertion needs no bundle and always runs.

const MEMORY_API_URL = process.env.E2E_MEMORY_API_URL ?? '';

/** Files seeded into every bundle-creating test, keyed by path. */
const BUNDLE: Record<string, { content: string; mode: number }> = {
  'scripts/run.sh': {
    content: '#!/bin/sh\nset -eu\necho "hello from the bundle"\n',
    mode: 0o755,
  },
  'references/api notes.md': {
    // A space in the stored path: the panel must escape each segment for the
    // download and preview routes and still address the stored file.
    content: '# API notes\n\n- lists are paged\n',
    mode: 0o644,
  },
  'docs/café.md': {
    // A non-ASCII name: RFC 6266 defines the filename* parameter (RFC 2231
    // encoding) for it, while raw UTF-8 in a quoted-string is undefined and
    // mojibakes or gets ignored.
    content: '# Café\n\n- accents in a stored path\n',
    mode: 0o644,
  },
};

/** Create a scratch skill through the create form and return its id. */
async function createSkill(page: Page, slug: string): Promise<string> {
  await goto(page, '/skills/new');
  await page.locator('#skill-name').fill(slug);
  await page.locator('#skill-description').fill('E2E skill files panel');
  await page.locator('#skill-content').fill('Summarize the input concisely.');
  await page.getByRole('button', { name: 'Create skill' }).click();
  await page.waitForURL(/\/skills\?created=1/);
  await page.getByRole('link', { name: `Open ${slug}` }).click();
  await expectAppPage(page, new RegExp(slug));
  return new URL(page.url()).pathname.split('/').pop()!;
}

/** Best-effort delete through the gateway so a failed run leaves nothing behind. */
async function deleteSkill(page: Page, skillId: string): Promise<void> {
  if (!skillId) return;
  await page.request.post(`/skills/${skillId}/delete`).catch(() => undefined);
}

/**
 * Replace a project skill's whole bundle through the memory API.
 *
 * Returns the response so the caller can classify: 404 means the deployed
 * backend predates the skill-files route (a hard failure), 2xx means the bundle
 * is in place. The session cookie is not enough here — the memory API wants the
 * Zitadel access token and the explicit project id, which `memoryAuthHeaders`
 * lifts out of the gateway session.
 */
async function seedBundle(page: Page, skillId: string): Promise<APIResponse> {
  const projectId = readBootstrap()?.projectId ?? '';
  const headers = await memoryAuthHeaders(page);
  return page.request.put(
    `${MEMORY_API_URL}/api/projects/${encodeURIComponent(projectId)}/skills/${encodeURIComponent(skillId)}/files`,
    {
      headers: { ...headers, 'Content-Type': 'application/json' },
      data: {
        files: Object.entries(BUNDLE).map(([path, f]) => ({
          path,
          content_base64: Buffer.from(f.content, 'utf8').toString('base64'),
          mode: f.mode,
        })),
      },
      failOnStatusCode: false,
    },
  );
}

test('a skill with no stored files shows the empty Files panel', async ({ page }) => {
  const slug = `e2e-skill-files-empty-${Date.now()}`;
  let skillId = '';

  try {
    skillId = await createSkill(page, slug);

    // A skill authored as a SKILL.md body only has no bundle; the panel says so
    // rather than rendering an empty table.
    await expect(page.getByRole('heading', { name: 'Files' })).toBeVisible();
    await expect(page.getByText('ships no supporting files')).toBeVisible();
    await expect(page.locator('[data-testid="skill-files-table"]')).toHaveCount(0);
    await expect(page.locator('[data-testid="skill-file-preview"]')).toHaveCount(0);
  } finally {
    await deleteSkill(page, skillId);
  }
});

test('the Files panel lists, previews and downloads a stored bundle', async ({ page }) => {
  const slug = `e2e-skill-files-${Date.now()}`;
  let skillId = '';

  try {
    skillId = await createSkill(page, slug);

    // --- seed the bundle upstream ---
    const seeded = await seedBundle(page, skillId);
    if (seeded.status() === 404) {
      // A skip here would silently drop the listing/preview/download assertions
      // and a regression in the routes under test could never show. Fail with
      // the reason instead: either the write route (PR #1599) or this env's
      // deployment is missing, and both need fixing before the feature is
      // verified.
      throw new Error(
        'seeding the bundle failed: PUT …/skills/{id}/files answered 404. ' +
          'The bundle write route is part of this feature (memory #1599) — a 404 means the ' +
          'deployed backend predates it. Redeploy the environment; do not skip the panel assertions.',
      );
    }
    expect(seeded.ok(), `seeding the bundle failed: HTTP ${seeded.status()} ${await seeded.text()}`).toBeTruthy();

    // --- list ---
    await page.reload();
    const table = page.locator('[data-testid="skill-files-table"]');
    await expect(table).toBeVisible();
    for (const [path, f] of Object.entries(BUNDLE)) {
      const row = table.locator('tr', { hasText: path });
      await expect(row).toHaveCount(1);
      // Human-readable size, not a raw byte count.
      await expect(row).toContainText(`${Buffer.byteLength(f.content, 'utf8')} B`);
    }
    // The exec bit is surfaced for a script and only for a script.
    await expect(table.locator('tr', { hasText: 'scripts/run.sh' })).toContainText('exec');
    await expect(table.locator('tr', { hasText: 'references/api notes.md' })).not.toContainText('exec');

    // Both read controls point at gateway routes on this origin — the API host
    // must never reach the page, or the session token would have to.
    const runDownload = page.getByRole('link', { name: 'Download scripts/run.sh' });
    const runHref = await runDownload.getAttribute('href');
    expect(runHref).toBeTruthy();
    expect(runHref!.startsWith('/')).toBe(true);
    expect(runHref).toContain(`/skills/${skillId}/files/scripts/run.sh`);
    const runPreviewHref = await page
      .getByRole('button', { name: 'Preview scripts/run.sh' })
      .getAttribute('hx-get');
    expect(runPreviewHref!.startsWith('/')).toBe(true);
    expect(runPreviewHref).toContain(`/skills/${skillId}/file-preview/scripts/run.sh`);

    // --- preview is on demand: nothing is rendered until a row asks ---
    const preview = page.locator('[data-testid="skill-file-preview"]');
    await expect(preview).toHaveCount(1);
    await expect(preview).toBeEmpty();

    await page.getByRole('button', { name: 'Preview scripts/run.sh' }).click();
    await expect(preview.locator('pre')).toContainText('hello from the bundle');
    await expect(preview).toContainText('scripts/run.sh');

    // A stored path with a space addresses the same file on both routes.
    await page.getByRole('button', { name: 'Preview references/api notes.md' }).click();
    await expect(preview.locator('pre')).toContainText('lists are paged');
    await expect(preview).toContainText('references/api notes.md');

    // --- download streams through the gateway with the safe headers ---
    const download = await page.request.get(runHref!);
    expect(download.status()).toBe(200);
    expect(download.headers()['content-disposition']).toBe('attachment; filename=run.sh');
    expect(download.headers()['x-content-type-options']).toBe('nosniff');
    expect(await download.text()).toBe(BUNDLE['scripts/run.sh'].content);

    const spacedDownload = await page.request.get(
      (await page.getByRole('link', { name: 'Download references/api notes.md' }).getAttribute('href'))!,
    );
    expect(spacedDownload.status()).toBe(200);
    expect(spacedDownload.headers()['content-disposition']).toBe(
      'attachment; filename="api notes.md"',
    );
    expect(await spacedDownload.text()).toBe(BUNDLE['references/api notes.md'].content);

    // A non-ASCII name must arrive as RFC 6266's filename* (RFC 2231), not as
    // raw UTF-8 in a quoted-string, which clients mojibake or ignore.
    const accentedDownload = await page.request.get(
      (await page.getByRole('link', { name: 'Download docs/café.md' }).getAttribute('href'))!,
    );
    expect(accentedDownload.status()).toBe(200);
    expect(accentedDownload.headers()['content-disposition']).toBe(
      "attachment; filename*=utf-8''caf%C3%A9.md",
    );
    expect(accentedDownload.headers()['x-content-type-options']).toBe('nosniff');
    expect(await accentedDownload.text()).toBe(BUNDLE['docs/café.md'].content);
  } finally {
    await deleteSkill(page, skillId);
  }
});

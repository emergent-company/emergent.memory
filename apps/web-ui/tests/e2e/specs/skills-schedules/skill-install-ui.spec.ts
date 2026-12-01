import { test, expect, type Page } from '@playwright/test';
import { expectAppPage, goto } from '../../helpers/page';

// Install a skill from a source: gateway/skills_install.templ + skills_install.go.
//
// The flow is two requests with one writer:
//
//	POST /skills/install          plan it  — memory resolves the source and writes nothing
//	POST /skills/install/confirm  install  — the only call that writes
//
// Two things here are asserted about the *browser* rather than memory, because
// they only exist in the browser: a plan never navigates (it swaps the review
// region), and a GET never plans (so a page reload cannot install).
//
// The real install runs against a public GitHub source, so the spec leaves an
// org-scoped skill behind on purpose and deletes it in `finally` — like the
// skill-files spec. A refusal is a hard failure that names the reason, never a
// skip: the install control is the whole subject of this file, and a skip would
// let a broken writer pass.

/** A public tree that holds one skill, resolved by memory's GitHub source form. */
const SOURCE = 'github:anthropics/skills#skills/pdf';

/** Delete a skill through the gateway so a failed run leaves nothing behind. */
async function deleteSkill(page: Page, skillId: string): Promise<void> {
  if (!skillId) return;
  await page.request.post(`/skills/${skillId}/delete`).catch(() => undefined);
}

test('the skills list offers install from a source beside new skill', async ({ page }) => {
  await goto(page, '/skills');
  await expectAppPage(page, /Skills/);

  // The header's Add skill menu carries both ways to add a skill. A menu entry
  // is reached through the dropdown trigger, which is what a person clicks.
  await page.getByRole('button', { name: 'Add skill' }).click();
  await expect(page.getByRole('menuitem', { name: 'New skill' })).toBeVisible();
  await expect(page.getByRole('menuitem', { name: 'Install from GitHub or URL' })).toBeVisible();

  // An empty list offers the same two actions in place of the menu. A shared
  // environment usually holds skills already, so this is asserted only when the
  // empty state is what rendered — never skipped silently in that case.
  const emptyState = page.getByText('No skills yet');
  if (await emptyState.count()) {
    await expect(page.getByRole('link', { name: 'Install from GitHub or URL' })).toBeVisible();
    await expect(page.getByRole('link', { name: 'New skill' })).toBeVisible();
  }
});

test('installing from the empty state opens the install page', async ({ page }) => {
  await goto(page, '/skills');
  await expectAppPage(page, /Skills/);

  const emptyLink = page.getByRole('link', { name: 'Install from GitHub or URL' });
  if (!(await emptyLink.count())) {
    test.info().annotations.push({
      type: 'note',
      description:
        'skills list is not empty in this environment, so the empty-state entry point is covered by the Go render test instead',
    });
    return;
  }
  await emptyLink.click();
  await expectAppPage(page, /Install skill/);
  await expect(page.getByLabel('Source')).toBeVisible();
});

test('a deep link pre-fills the source and plans nothing', async ({ page }) => {
  const source = 'https://github.com/anthropics/skills/tree/main/skills/pdf';
  await goto(page, `/skills/install?source=${encodeURIComponent(source)}`);
  await expectAppPage(page, /Install skill/);

  await expect(page.getByLabel('Source')).toHaveValue(source);

  // A GET renders the form and an empty review region. It must not render a
  // plan, and must not offer the control that writes: reloading the page is not
  // an install.
  await expect(page.locator('[data-testid="skill-import-review"]')).toBeEmpty();
  await expect(page.getByRole('button', { name: /^Install/ })).toHaveCount(0);
});

test('a refused source renders an actionable reason in place', async ({ page }) => {
  await goto(page, '/skills/install');
  await expectAppPage(page, /Install skill/);

  // Not a source at all: memory refuses it as a 400 before any fetch, so this
  // needs no network and no allowlist.
  await page.locator('#skill-import-source').fill('not-a-source');
  await page.getByRole('button', { name: 'Review source' }).click();

  const review = page.locator('[data-testid="skill-import-review"]');
  await expect(review).toBeVisible();
  // The refusal names the accepted forms rather than "Something went wrong".
  await expect(review).toContainText('github:owner/repo');
  // A refused plan must not offer to write.
  await expect(page.getByRole('button', { name: /^Install/ })).toHaveCount(0);
  // A plan swaps the region; it is not a document navigation.
  await expect(page).toHaveURL(/\/skills\/install$/);
});

test('reviews a real source and installs it', async ({ page }) => {
  let skillId = '';

  try {
    await goto(page, '/skills/install');
    await expectAppPage(page, /Install skill/);

    await page.locator('#skill-import-source').fill(SOURCE);
    await page.getByRole('button', { name: 'Review source' }).click();

    const review = page.locator('[data-testid="skill-import-review"]');
    await expect(review).toBeVisible();

    // A failed plan renders the reason in the region; surface it as the failure
    // it is, with the environment cause named, instead of clicking a control
    // that is not there.
    const installButton = page.getByRole('button', { name: /^(Install skill|Install \d+ skills)$/ });
    if (!(await installButton.count())) {
      throw new Error(
        `planning ${SOURCE} did not produce an install control — the review region says: ${(
          await review.innerText()
        )
          .replace(/\s+/g, ' ')
          .trim()}`,
      );
    }

    // --- what the review states before anything is written ---
    // The resolved commit is what the confirm names back to memory.
    const commit = (await page.locator('[data-testid="skill-import-commit"]').innerText()).trim();
    expect(commit).not.toMatch(/no commit/i);
    // The licence the source declares, never invented.
    await expect(page.locator('[data-testid="skill-import-license"]')).not.toBeEmpty();
    // The file table with a size and a mode per file — 0755 is the difference
    // between data and a script.
    await expect(review.getByRole('columnheader', { name: 'File' })).toBeVisible();
    await expect(review.getByRole('columnheader', { name: 'Size' })).toBeVisible();
    await expect(review.getByRole('columnheader', { name: 'Mode' })).toBeVisible();
    await expect(review).toContainText('SKILL.md');
    await expect(review).toContainText(/0[0-7]{3}/);
    // The per-candidate action uses the plan's own vocabulary.
    await expect(review).toContainText(/\b(create|replace|unchanged)\b/);
    // The sandbox disclosure, on every plan.
    await expect(review).toContainText('agent sandbox');

    // --- install: the one control that writes ---
    const confirm = page.waitForRequest(
      (req) => req.method() === 'POST' && new URL(req.url()).pathname.endsWith('/skills/install/confirm'),
    );
    await installButton.click();
    const confirmReq = await confirm;

    // The reviewed commit goes back on the confirm (design D3), and the token
    // is nowhere: this source needed none, and none is rendered.
    const form = new URLSearchParams(confirmReq.postData() ?? '');
    expect(form.get('commit')).toBe(commit);
    expect(form.get('source')).toBeTruthy();
    expect(form.get('token')).toBeNull();

    // PRG: the confirm redirects to the installed skill with the flash flag.
    await page.waitForURL(/\/skills\/[^/?]+\?installed=1$/);
    await expectAppPage(page, /pdf/);
    skillId = new URL(page.url()).pathname.split('/').pop()!;

    // --- provenance (5.4), next to the Files panel ---
    const provenance = page.locator('[data-testid="skill-provenance"]');
    await expect(provenance).toBeVisible();
    await expect(provenance).toContainText('GitHub');
    await expect(page.locator('[data-testid="skill-provenance-commit"]')).toContainText(commit);
    await expect(page.locator('[data-testid="skill-provenance-license"]')).not.toBeEmpty();
    await expect(page.locator('[data-testid="skill-provenance-sandbox"]')).toContainText(
      /agent sandbox|runs code/,
    );
  } finally {
    await deleteSkill(page, skillId);
  }
});

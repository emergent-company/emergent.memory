import { test, expect, type Locator, type Page } from '@playwright/test';
import path from 'node:path';

// Hermetic DOM-level wiring spec for the shipped A2UI card renderer.
//
// It loads `chat-components.js` (the exact file the browser receives) into a
// bare page and drives `renderA2UISurface` + its buttons. This is the automated
// guard for the #1216 regression: `a2uiButton` referenced a `surfaceId`
// identifier that was never a function parameter, so every card-button click
// threw `ReferenceError: surfaceId is not defined` and never dispatched the
// `a2ui:action` event. A syntax check cannot see that (it is a runtime
// ReferenceError), and the Go render/lint tests cannot see it either.
//
// No gateway, no memory API, no Zitadel, no `.env.e2e` — runs in CI.

const CHAT_COMPONENTS_JS = path.resolve(
  __dirname,
  '../../../../gateway/webui/static/js/chat-components.js',
);

const SURFACE_ID = 'js-dom-surface';

// Every A2UI card is `chat chat-start memory-rise > card > card-body`
// (chat-components.js `a2uiShell`).
const CARD_BODIES = '#chat-messages .chat.chat-start.memory-rise .card-body';

interface DispatchedAction {
  surfaceId: string;
  action: { componentId: string; response: unknown };
}

function card(page: Page, text: string): Locator {
  return page.locator(CARD_BODIES).filter({ hasText: text });
}

// The gateway passes the A2UI envelope array through verbatim; one
// `updateComponents` message is the shape `renderA2UISurface` consumes.
function uiMessages(components: unknown[]): unknown[] {
  return [{ updateComponents: { surfaceId: SURFACE_ID, components } }];
}

// Load the real JS into a bare document and capture `a2ui:action` events plus
// any uncaught page error. Returns the live error array so a test can assert it
// stayed empty (a ReferenceError in a click handler lands here, not in the
// dispatched-event list).
async function bootstrap(page: Page): Promise<string[]> {
  const errors: string[] = [];
  page.on('pageerror', (err) => errors.push(err.message));

  await page.setContent(
    '<!doctype html><html><body><div id="chat-messages"></div></body></html>',
  );
  await page.addScriptTag({ path: CHAT_COMPONENTS_JS });

  await page.evaluate(() => {
    const w = window as unknown as { __actions: unknown[] };
    w.__actions = [];
    document.addEventListener('a2ui:action', (e) => {
      w.__actions.push((e as CustomEvent).detail);
    });
  });
  return errors;
}

async function render(page: Page, components: unknown[]): Promise<void> {
  await page.evaluate(
    ({ surfaceId, messages }) => {
      const container = document.getElementById('chat-messages');
      const componentsApi = (
        window as unknown as {
          MemoryChatComponents: {
            renderA2UISurface: (
              surfaceId: string,
              msgs: unknown[],
              ctx: { messages: HTMLElement },
            ) => void;
          };
        }
      ).MemoryChatComponents;
      componentsApi.renderA2UISurface(surfaceId, messages, {
        messages: container as HTMLElement,
      });
    },
    { surfaceId: SURFACE_ID, messages: uiMessages(components) },
  );
}

async function dispatched(page: Page): Promise<DispatchedAction[]> {
  return (await page.evaluate(
    () => (window as unknown as { __actions: unknown[] }).__actions,
  )) as DispatchedAction[];
}

test.describe('A2UI action wiring (chat-components.js)', () => {
  test('card buttons dispatch a2ui:action carrying the surfaceId and action', async ({ page }) => {
    const errors = await bootstrap(page);

    await render(page, [
      {
        id: 'proposal-1',
        component: 'proposal',
        kind: 'deploy',
        summary: 'PROPOSAL_SENTINEL',
        body: { plan: 'ship it' },
      },
      {
        id: 'approval-1',
        component: 'approval',
        tool: 'APPROVAL_TOOL_SENTINEL',
        input: { path: '/tmp/x' },
      },
      {
        id: 'question-1',
        component: 'question',
        prompt: 'QUESTION_SENTINEL',
        options: [
          { label: 'Yes', value: 'yes' },
          { label: 'No', value: 'no' },
        ],
      },
    ]);

    await expect(page.locator(CARD_BODIES)).toHaveCount(3);

    // proposal action row → a2uiActions → a2uiButton
    const proposal = card(page, 'PROPOSAL_SENTINEL');
    await expect(proposal).toHaveCount(1);
    await proposal.getByRole('button', { name: 'Accept' }).click();
    await expect
      .poll(async () => (await dispatched(page)).length)
      .toBe(1);
    expect((await dispatched(page))[0]).toEqual({
      surfaceId: SURFACE_ID,
      action: { componentId: 'proposal-1', response: 'accept' },
    });

    // approval action row → a2uiActions → a2uiButton
    const approval = card(page, 'APPROVAL_TOOL_SENTINEL');
    await expect(approval).toHaveCount(1);
    await approval.getByRole('button', { name: 'Approve' }).click();
    await expect
      .poll(async () => (await dispatched(page)).length)
      .toBe(2);
    expect((await dispatched(page))[1]).toEqual({
      surfaceId: SURFACE_ID,
      action: { componentId: 'approval-1', response: 'approve' },
    });

    // question options use a separate a2uiButton call path (a2uiQuestion) —
    // click one and assert it also carries the surfaceId.
    const question = card(page, 'QUESTION_SENTINEL');
    await expect(question).toHaveCount(1);
    await question.getByRole('button', { name: 'Yes' }).click();
    await expect
      .poll(async () => (await dispatched(page)).length)
      .toBe(3);
    expect((await dispatched(page))[2]).toEqual({
      surfaceId: SURFACE_ID,
      action: { componentId: 'question-1', response: 'yes' },
    });

    // A ReferenceError inside a click handler never reaches the dispatch
    // assertions above silently — it surfaces here as a page error.
    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('structured props render as key/value rows, not raw JSON', async ({ page }) => {
    const errors = await bootstrap(page);

    await render(page, [
      {
        id: 'proposal-1',
        component: 'proposal',
        kind: 'deploy',
        summary: 'PROPOSAL_SENTINEL',
        body: { plan: 'ship it' },
      },
      {
        id: 'approval-1',
        component: 'approval',
        tool: 'APPROVAL_TOOL_SENTINEL',
        input: { path: '/tmp/x' },
      },
      {
        id: 'result-1',
        component: 'result',
        rows: [{ label: 'rows', value: 'RESULT_SENTINEL' }],
      },
    ]);

    await expect(page.locator(CARD_BODIES)).toHaveCount(3);

    // proposal body renders as key/value rows (label + value).
    await expect(card(page, 'PROPOSAL_SENTINEL').getByText('plan', { exact: true })).toBeVisible();
    await expect(card(page, 'PROPOSAL_SENTINEL').getByText('ship it', { exact: true })).toBeVisible();

    // approval input renders as key/value rows (label + value).
    await expect(card(page, 'APPROVAL_TOOL_SENTINEL').getByText('path', { exact: true })).toBeVisible();
    await expect(card(page, 'APPROVAL_TOOL_SENTINEL').getByText('/tmp/x', { exact: true })).toBeVisible();

    // result rows array expands into key/value rows (label + value).
    await expect(card(page, 'RESULT_SENTINEL').getByText('rows', { exact: true })).toBeVisible();
    await expect(card(page, 'RESULT_SENTINEL').getByText('RESULT_SENTINEL', { exact: true })).toBeVisible();

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('an unknown component degrades to a summary card without throwing', async ({ page }) => {
    const errors = await bootstrap(page);

    await render(page, [
      { id: 'mystery-1', component: 'future-card', someProp: 'FALLBACK_SENTINEL' },
    ]);

    const fallback = card(page, 'FALLBACK_SENTINEL');
    await expect(fallback).toHaveCount(1);
    await expect(fallback.getByText('future-card')).toBeVisible();

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('progressive frames update the same surface in place (one card, not N)', async ({ page }) => {
    const errors = await bootstrap(page);

    // First frame: a single proposal.
    await render(page, [
      {
        id: 'proposal-1',
        component: 'proposal',
        kind: 'deploy',
        summary: 'PROPOSAL_SENTINEL',
        body: { plan: 'ship it' },
      },
    ]);
    await expect(page.locator(CARD_BODIES)).toHaveCount(1);

    // Second frame for the SAME surface carries the cumulative set (proposal +
    // approval). It must replace the first card, not append a second instance.
    await render(page, [
      {
        id: 'proposal-1',
        component: 'proposal',
        kind: 'deploy',
        summary: 'PROPOSAL_SENTINEL',
        body: { plan: 'ship it' },
      },
      {
        id: 'approval-1',
        component: 'approval',
        tool: 'APPROVAL_TOOL_SENTINEL',
        input: { path: '/tmp/x' },
      },
    ]);
    await expect(page.locator(CARD_BODIES)).toHaveCount(2);
    await expect(card(page, 'PROPOSAL_SENTINEL')).toHaveCount(1);
    await expect(card(page, 'APPROVAL_TOOL_SENTINEL')).toHaveCount(1);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  test('deleteSurface tears a rendered card down', async ({ page }) => {
    const errors = await bootstrap(page);

    await render(page, [
      {
        id: 'proposal-1',
        component: 'proposal',
        kind: 'deploy',
        summary: 'PROPOSAL_SENTINEL',
        body: { plan: 'ship it' },
      },
    ]);
    await expect(page.locator(CARD_BODIES)).toHaveCount(1);

    // A deleteSurface message removes the surface's cards.
    await page.evaluate(
      ({ surfaceId }) => {
        const container = document.getElementById('chat-messages');
        const componentsApi = (
          window as unknown as {
            MemoryChatComponents: {
              renderA2UISurface: (
                surfaceId: string,
                msgs: unknown[],
                ctx: { messages: HTMLElement },
              ) => void;
            };
          }
        ).MemoryChatComponents;
        componentsApi.renderA2UISurface(
          surfaceId,
          [{ deleteSurface: { surfaceId } }],
          { messages: container as HTMLElement },
        );
      },
      { surfaceId: SURFACE_ID },
    );
    await expect(page.locator(CARD_BODIES)).toHaveCount(0);

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });

  // #1705: the catalog advertises interactionType text|choice|multi|bool, but
  // the renderer used to draw option rows and nothing else — a text/multi/bool
  // question, or a prompt-only one, was a card with no control. Every shape now
  // draws the same control the canonical question card uses, and an omitted
  // interactionType defaults to choice-with-options or free text.
  test('question cards draw a control for every interactionType', async ({ page }) => {
    const errors = await bootstrap(page);

    await render(page, [
      {
        id: 'q-choice',
        component: 'question',
        prompt: 'CHOICE_SENTINEL',
        interactionType: 'choice',
        options: [
          { label: 'Alpha', value: 'alpha' },
          { label: 'Beta', value: 'beta' },
        ],
      },
      {
        id: 'q-multi',
        component: 'question',
        prompt: 'MULTI_SENTINEL',
        interactionType: 'multi',
        options: [
          { label: 'One', value: 'one' },
          { label: 'Two', value: 'two' },
        ],
      },
      { id: 'q-text', component: 'question', prompt: 'TEXT_SENTINEL', interactionType: 'text' },
      { id: 'q-bool', component: 'question', prompt: 'BOOL_SENTINEL', interactionType: 'bool' },
      { id: 'q-default', component: 'question', prompt: 'DEFAULT_SENTINEL' },
    ]);

    await expect(page.locator(CARD_BODIES)).toHaveCount(5);

    // choice → option rows answer directly on click.
    const choice = card(page, 'CHOICE_SENTINEL');
    await expect(choice.getByRole('button', { name: 'Alpha' })).toBeVisible();
    await choice.getByRole('button', { name: 'Beta' }).click();
    await expect.poll(async () => (await dispatched(page)).length).toBe(1);
    expect((await dispatched(page))[0]).toEqual({
      surfaceId: SURFACE_ID,
      action: { componentId: 'q-choice', response: 'beta' },
    });

    // multi → checkbox rows plus a Submit that stays disabled until one is
    // picked; the response is the selection in option order.
    const multi = card(page, 'MULTI_SENTINEL');
    await expect(multi.getByRole('checkbox')).toHaveCount(2);
    const multiSubmit = multi.getByTestId('chat-question-submit');
    await expect(multiSubmit).toBeDisabled();
    await multi.getByRole('checkbox', { name: 'Two' }).click();
    await multi.getByRole('checkbox', { name: 'One' }).click();
    await expect(multiSubmit).toBeEnabled();
    await multiSubmit.click();
    await expect.poll(async () => (await dispatched(page)).length).toBe(2);
    expect((await dispatched(page))[1]).toEqual({
      surfaceId: SURFACE_ID,
      action: { componentId: 'q-multi', response: ['one', 'two'] },
    });

    // text → a field plus a Submit disabled while empty.
    const text = card(page, 'TEXT_SENTINEL');
    const field = text.getByTestId('chat-question-input');
    await expect(field).toBeVisible();
    const textSubmit = text.getByTestId('chat-question-submit');
    await expect(textSubmit).toBeDisabled();
    await field.fill('release/2.0');
    await expect(textSubmit).toBeEnabled();
    await textSubmit.click();
    await expect.poll(async () => (await dispatched(page)).length).toBe(3);
    expect((await dispatched(page))[2]).toEqual({
      surfaceId: SURFACE_ID,
      action: { componentId: 'q-text', response: 'release/2.0' },
    });

    // bool → a Yes/No pair answering directly.
    const bool = card(page, 'BOOL_SENTINEL');
    await expect(bool.getByRole('button', { name: 'Yes' })).toBeVisible();
    await bool.getByRole('button', { name: 'No' }).click();
    await expect.poll(async () => (await dispatched(page)).length).toBe(4);
    expect((await dispatched(page))[3]).toEqual({
      surfaceId: SURFACE_ID,
      action: { componentId: 'q-bool', response: 'no' },
    });

    // Omitted interactionType with no options → a free-text field, not an
    // unanswerable card.
    const fallback = card(page, 'DEFAULT_SENTINEL');
    await expect(fallback.getByTestId('chat-question-input')).toBeVisible();
    await expect(fallback.getByTestId('chat-question-submit')).toBeDisabled();

    expect(errors, `uncaught page errors: ${errors.join(' | ')}`).toEqual([]);
  });
});

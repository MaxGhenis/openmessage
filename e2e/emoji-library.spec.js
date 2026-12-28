const { test, expect } = require('@playwright/test');

async function openThread(page) {
  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
}

async function openReactionPicker(message) {
  await message.hover();
  await message.locator('.action-react').click();
  await message.locator('.emoji-plus').click();
  return message.locator('.emoji-full-panel');
}

// The original first category, in picker order.
const smileys = [
  '😀', '😃', '😄', '😁', '😆', '😅', '🤣', '😂', '🙂', '😊', '😇', '🥰',
  '😍', '🤩', '😘', '😗', '😚', '😙', '🥲', '😋', '😛', '😜', '🤪', '😝',
  '🤑', '🤗', '🤭', '🤫', '🤔', '🫡', '🤐', '🤨', '😐', '😑', '😶', '🫥',
  '😏', '😒', '🙄', '😬', '🤥', '😌', '😔', '😪', '🤤', '😴', '😷', '🤒',
  '🤕', '🤢', '🤮', '🥵', '🥶', '🥴', '😵', '🤯', '🤠', '🥳', '🥸', '😎',
  '🤓', '🧐', '😕', '🫤', '😟', '🙁', '😮', '😯', '😲', '😳', '🥺', '🥹',
  '😦', '😧', '😨', '😰', '😥', '😢', '😭', '😱', '😖', '😣', '😞', '😓',
  '😩', '😫', '🥱', '😤', '😡', '😠', '🤬', '😈', '👿', '💀', '☠️', '💩',
  '🤡', '👹', '👺', '👻', '👽', '👾', '🤖',
];

async function expectCatalog(grid) {
  const catalog = await grid.evaluate(grid => {
    const panel = grid.closest('.emoji-full-panel');
    const names = new Map(OPENMESSAGE_EMOJI_DATA.flatMap(group => group.emojis));
    const groups = [];
    const mislabeled = [];
    const menuByBase = new Map();
    const menuErrors = [];
    for (const el of grid.children) {
      if (el.matches('.emoji-cat-label')) {
        groups.push({ name: el.textContent, emojis: [] });
        continue;
      }
      const emoji = el.dataset.emoji;
      const base = el.dataset.base || emoji;
      groups.at(-1).emojis.push(emoji);
      if (el.title !== names.get(emoji) || el.getAttribute('aria-label') !== names.get(emoji)) {
        mislabeled.push(emoji);
      }
      if (el.classList.contains('has-variants') && !menuByBase.has(base)) {
        el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true }));
        const pop = panel.querySelector(':scope > .emoji-variant-popover.show');
        const entries = pop ? [...pop.querySelectorAll('button')].map(b => b.dataset.emoji) : [];
        if (entries.length < 2 || entries[0] !== base) {
          menuErrors.push({ base, count: entries.length, first: entries[0] || null });
        }
        menuByBase.set(base, entries);
      }
    }
    grid.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    const original = groups.slice(0, 10);
    const extra = groups.slice(10);
    const extraSet = new Set(extra.flatMap(group => group.emojis));
    const expectedExtra = OPENMESSAGE_EMOJI_DATA.map(({ name, emojis }) => ({
      name,
      emojis: emojis.map(([emoji]) => emoji).filter(emoji => extraSet.has(emoji)),
    })).filter(group => group.emojis.length);
    const uniqueTiles = [...new Set(groups.flatMap(group => group.emojis))];
    const reachable = [];
    for (const base of uniqueTiles) {
      const menu = menuByBase.get(base);
      if (menu) {
        reachable.push(...menu);
      } else {
        reachable.push(base);
      }
    }
    const allCatalog = OPENMESSAGE_EMOJI_DATA.flatMap(group => group.emojis.map(([emoji]) => emoji));
    const hasSkinToneTile = uniqueTiles.some(emoji => /[\u{1F3FB}-\u{1F3FF}]/u.test(emoji));
    return {
      original,
      extra,
      expectedExtra,
      mislabeled,
      menuErrors,
      reachableCount: reachable.length,
      reachableUniqueCount: new Set(reachable).size,
      matchesAllCatalog: reachable.length === allCatalog.length &&
        new Set(reachable).size === allCatalog.length &&
        allCatalog.every(emoji => new Set(reachable).has(emoji)),
      hasSkinToneTile,
      fits: grid.scrollWidth <= grid.clientWidth + 1,
    };
  });
  expect(catalog.original.map(group => group.name)).toEqual([
    'Smileys', 'Gestures', 'Hearts', 'Animals', 'Food', 'Activities', 'Travel', 'Objects', 'Symbols', 'Flags',
  ]);
  expect(catalog.original[0].emojis).toEqual(smileys);
  // The original 1,190 buttons include 19 hearts repeated in Symbols.
  const original = catalog.original.flatMap(group => group.emojis);
  expect(original).toHaveLength(1190);
  expect(new Set(original).size).toBe(1171);
  expect(original).not.toContain('🙃');
  expect(catalog.extra).toEqual(catalog.expectedExtra);
  const extra = catalog.extra.flatMap(group => group.emojis);
  expect(extra).toHaveLength(581);
  expect(new Set([...original, ...extra]).size).toBe(1752);
  expect(catalog.menuErrors).toEqual([]);
  expect(catalog.hasSkinToneTile).toBe(false);
  expect(catalog.reachableCount).toBe(3944);
  expect(catalog.reachableUniqueCount).toBe(3944);
  expect(catalog.matchesAllCatalog).toBe(true);
  expect(catalog.mislabeled).toEqual([]);
  expect(catalog.fits).toBe(true);
}

async function searchAndSelectOk(panel) {
  const grid = panel.locator('.emoji-grid');
  await expectCatalog(grid);
  const search = panel.locator('.emoji-search input');
  await search.fill('upside-down face');
  await expect(grid.locator('button:visible')).toHaveCount(1);
  const upsideDown = grid.locator('button[data-emoji="🙃"]');
  await expect(upsideDown).toBeVisible();
  await expect(upsideDown).toHaveAttribute('data-name', 'upside-down face');
  await expect(upsideDown).toHaveAttribute('title', 'upside-down face');
  await expect(upsideDown).toHaveAccessibleName('upside-down face');

  // Pasting an emoji finds it, though its names don't include it.
  await search.fill('🇵🇾');
  await expect(grid.locator('button:visible')).toHaveCount(1);
  await expect(grid.locator('button[data-emoji="🇵🇾"]')).toBeVisible();
  // Not an emoji that only contains it, such as ❤️‍🔥, which comes earlier in the list.
  await search.fill('🔥');
  await expect(grid.locator('button:visible').first()).toHaveAttribute('data-emoji', '🔥');

  await search.fill('applau');
  await expect(grid.locator('button[data-emoji="👏"]')).toBeVisible();
  for (const [words, emoji] of [['face palm', '🤦'], ['smh', '🤦'], ['idk', '🤷'], ['dunno', '🤷']]) {
    await search.fill(words);
    await expect(grid.locator('button:visible').first()).toHaveAttribute('data-emoji', emoji);
  }
  await search.fill('no-such-emoji');
  await expect(grid.locator('button:visible, .emoji-cat-label:visible')).toHaveCount(0);

  const first = grid.locator('button:visible').first();
  await search.fill('ski');
  await expect(first).toHaveAttribute('data-emoji', '🎿');
  await search.fill('raised hand');
  await expect(first).toHaveAttribute('data-emoji', '✋');
  await search.fill('skin tone');
  await expect(first).toHaveAttribute('data-emoji', '👋🏻');
  await search.fill('ok');
  await expect(first).toHaveAttribute('data-emoji', '👌');
  await expect(first).toHaveAttribute('data-name', 'ok okay perfect OK hand');
  await search.press('Enter');
}

test('compose keeps the original order and Enter inserts the first match at the cursor', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await openThread(page);
  const input = page.locator('#compose-input');
  await input.fill('Before after');
  await input.evaluate(el => el.setSelectionRange(7, 7));
  await expect(page.locator('#compose-emoji-grid button')).toHaveCount(0);
  await page.locator('#compose-emoji-btn').click();
  await searchAndSelectOk(page.locator('#compose-emoji-panel'));
  await expect(input).toHaveValue('Before 👌after');
  await expect(input).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
});

test('reactions keep the original order and Enter sends the first match once', async ({ page }) => {
  await openThread(page);
  const reactions = [];
  await page.route('**/api/react', async route => {
    reactions.push(route.request().postDataJSON());
    await route.fulfill({ json: { ok: true } });
  });
  // By ID, so a message that arrives meanwhile can't take its place.
  const messageID = await page.locator('#messages-area .msg').last().getAttribute('data-msg-id');
  const panel = await openReactionPicker(page.locator(`#messages-area .msg[data-msg-id="${messageID}"]`));
  await searchAndSelectOk(panel);
  await expect(panel).not.toHaveClass(/show/);
  await expect.poll(() => reactions.length).toBeGreaterThan(0);
  // Leave time for a second one.
  await page.waitForTimeout(500);
  expect(reactions).toHaveLength(1);
  expect(reactions[0]).toMatchObject({ message_id: messageID, emoji: '👌', action: 'add' });
});

test('Enter in both pickers uses the matched variant for gender queries and pasted skin tones', async ({ page }) => {
  await openThread(page);
  const reactions = [];
  await page.route('**/api/react', async route => {
    reactions.push(route.request().postDataJSON());
    await route.fulfill({ json: { ok: true } });
  });

  const input = page.locator('#compose-input');
  await page.locator('#compose-emoji-btn').click();
  const composeSearch = page.locator('#compose-emoji-search');
  await composeSearch.fill('woman facepalm');
  await composeSearch.press('Enter');
  await expect(input).toHaveValue('🤦‍♀️');

  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await composeSearch.fill('👍🏽');
  await composeSearch.press('Enter');
  await expect(input).toHaveValue('🤦‍♀️👍🏽');

  // Even when a tile displays a preferred variant, pasting the neutral emoji picks the neutral match.
  await page.locator('#compose-emoji-panel .emoji-grid button[data-base="👍"]').click({ button: 'right' });
  await page.locator('#compose-emoji-panel .emoji-variant-popover button[data-emoji="👍🏽"]').click();
  await expect(input).toHaveValue('🤦‍♀️👍🏽👍🏽');
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await composeSearch.fill('👍');
  await composeSearch.press('Enter');
  await expect(input).toHaveValue('🤦‍♀️👍🏽👍🏽👍');

  // Pasting a single-person skin-tone emoji picks that person, not an earlier multi-person emoji like 🤼.
  await composeSearch.fill('🧑🏿');
  await expect(page.locator('#compose-emoji-grid button:visible')).toHaveCount(1);
  await expect(page.locator('#compose-emoji-grid button:visible').first()).toHaveAttribute('data-base', '🧑');
  await composeSearch.press('Enter');
  await expect(input).toHaveValue('🤦‍♀️👍🏽👍🏽👍🧑🏿');

  await composeSearch.fill('👩🏽');
  await expect(page.locator('#compose-emoji-grid button:visible')).toHaveCount(1);
  await expect(page.locator('#compose-emoji-grid button:visible').first()).toHaveAttribute('data-base', '👩');
  await composeSearch.press('Enter');
  await expect(input).toHaveValue('🤦‍♀️👍🏽👍🏽👍🧑🏿👩🏽');

  // Phrase searches ("raised hand", "skin tone", "medium skin tone") match as on main and pick the matching variant.
  await composeSearch.fill('raised hand');
  await composeSearch.press('Enter');
  await expect(input).toHaveValue('🤦‍♀️👍🏽👍🏽👍🧑🏿👩🏽✋');

  await composeSearch.fill('medium skin tone');
  await composeSearch.press('Enter');
  await expect(input).toHaveValue('🤦‍♀️👍🏽👍🏽👍🧑🏿👩🏽✋👋🏽');
  await page.keyboard.press('Escape');

  const messageID = await page.locator('#messages-area .msg').last().getAttribute('data-msg-id');
  const targetMsg = page.locator(`#messages-area .msg[data-msg-id="${messageID}"]`);

  const panel1 = await openReactionPicker(targetMsg);
  await panel1.locator('.emoji-search input').fill('woman facepalm');
  await panel1.locator('.emoji-search input').press('Enter');
  await expect(panel1).not.toHaveClass(/show/);
  await expect.poll(() => reactions.length).toBe(1);
  expect(reactions[0]).toMatchObject({ message_id: messageID, emoji: '🤦‍♀️', action: 'add' });

  const panel2 = await openReactionPicker(targetMsg);
  await panel2.locator('.emoji-search input').fill('🧑🏿');
  await panel2.locator('.emoji-search input').press('Enter');
  await expect(panel2).not.toHaveClass(/show/);
  await expect.poll(() => reactions.length).toBe(2);
  expect(reactions[1]).toMatchObject({ message_id: messageID, emoji: '🧑🏿', action: 'add' });
});

test('pasting 👍🏽 updates the tile in both pickers so clicking sends 👍🏽 and clearing restores the chosen variant', async ({ page }) => {
  await openThread(page);
  const reactions = [];
  await page.route('**/api/react', async route => {
    reactions.push(route.request().postDataJSON());
    await route.fulfill({ json: { ok: true } });
  });

  const input = page.locator('#compose-input');
  await page.locator('#compose-emoji-btn').click();
  const composeSearch = page.locator('#compose-emoji-search');
  const composeThumbs = page.locator('#compose-emoji-grid button[data-base="👍"]');
  await expect(composeThumbs).toHaveAttribute('data-emoji', '👍');

  await composeSearch.fill('👍🏽');
  await expect(page.locator('#compose-emoji-grid button:visible')).toHaveCount(1);
  await expect(composeThumbs).toHaveAttribute('data-emoji', '👍🏽');
  await expect(composeThumbs).toHaveAttribute('title', 'thumbs up: medium skin tone');
  await expect(composeThumbs).toHaveAccessibleName('thumbs up: medium skin tone');
  await composeThumbs.click();
  await expect(input).toHaveValue('👍🏽');

  await composeSearch.fill('');
  await expect(composeThumbs).toHaveAttribute('data-emoji', '👍');
  await expect(composeThumbs).toHaveAttribute('title', 'thumbs up');
  await page.keyboard.press('Escape');

  const messageID = await page.locator('#messages-area .msg').last().getAttribute('data-msg-id');
  const targetMsg = page.locator(`#messages-area .msg[data-msg-id="${messageID}"]`);
  const panel = await openReactionPicker(targetMsg);
  const reactionThumbs = panel.locator('.emoji-grid button[data-base="👍"]');
  await expect(reactionThumbs).toHaveAttribute('data-emoji', '👍');
  await panel.locator('.emoji-search input').fill('👍🏽');
  await expect(panel.locator('.emoji-grid button:visible')).toHaveCount(1);
  await expect(reactionThumbs).toHaveAttribute('data-emoji', '👍🏽');
  await expect(reactionThumbs).toHaveAttribute('title', 'thumbs up: medium skin tone');
  await expect(reactionThumbs).toHaveAccessibleName('thumbs up: medium skin tone');
  await reactionThumbs.click();
  await expect(panel).not.toHaveClass(/show/);
  await expect.poll(() => reactions.length).toBe(1);
  expect(reactions[0]).toMatchObject({ message_id: messageID, emoji: '👍🏽', action: 'add' });
  await page.waitForTimeout(500);
  expect(reactions).toHaveLength(1);

  // When a chosen variant is stored, searching another variant shows it and clearing puts the chosen one back.
  await page.locator('#compose-emoji-btn').click();
  await composeThumbs.click({ button: 'right' });
  await page.locator('#compose-emoji-panel .emoji-variant-popover button[data-emoji="👍🏻"]').click();
  await expect(input).toHaveValue('👍🏽👍🏻');
  await composeSearch.fill('👍🏽');
  await expect(composeThumbs).toHaveAttribute('data-emoji', '👍🏽');
  await composeSearch.fill('');
  await expect(composeThumbs).toHaveAttribute('data-emoji', '👍🏻');
  await expect(composeThumbs).toHaveAttribute('title', 'thumbs up: light skin tone');
});

test('Enter picks the first match on screen after the list was scrolled', async ({ page }) => {
  await openThread(page);
  await page.locator('#compose-emoji-btn').click();
  const grid = page.locator('#compose-emoji-grid');
  const search = page.locator('#compose-emoji-search');
  await search.fill('a');
  const onScreen = await grid.evaluate(grid => {
    const matches = [...grid.querySelectorAll('button')].filter(btn => btn.style.display !== 'none');
    const rowTop = matches[80].getBoundingClientRect().top;
    const first = matches.find(btn => btn.getBoundingClientRect().top === rowTop);
    // Cut off the row's top 10 of 36 pixels: it still counts as on screen.
    grid.scrollTop += rowTop - grid.getBoundingClientRect().top + 10;
    return { emoji: first.dataset.emoji, isFirstMatch: first === matches[0] };
  });
  expect(onScreen.isFirstMatch).toBe(false);
  await search.press('Enter');
  await expect(page.locator('#compose-input')).toHaveValue(onScreen.emoji);

  // A new search starts at the top again.
  await search.fill('hand');
  expect(await grid.evaluate(grid => grid.scrollTop)).toBe(0);
});

for (const late of [false, true]) {
  test(`the reaction search stays in view when the ${late ? 'late ' : ''}list fills the panel`, async ({ page }) => {
    await page.setViewportSize({ width: 900, height: 520 });
    let release = () => {};
    if (late) {
      const arrived = new Promise(resolve => { release = resolve; });
      await page.route(/\/emoji-data\.js/, async route => {
        await arrived;
        await route.continue();
      });
    }
    await page.goto('/', { waitUntil: 'commit' });
    await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
    await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
    const panel = await openReactionPicker(page.locator('#messages-area .msg').last());
    const search = panel.locator('.emoji-search input');
    await expect(search).toBeFocused();
    release();
    await expect(panel.locator('.emoji-grid button').first()).toBeAttached();
    await expect.poll(() => search.evaluate(input => {
      const area = document.getElementById('messages-area').getBoundingClientRect();
      const box = input.getBoundingClientRect();
      return box.top >= area.top && box.bottom <= area.bottom;
    })).toBe(true);
  });
}

test('a slow catalog holds up neither the app nor an open picker', async ({ page }) => {
  let release;
  const arrived = new Promise(resolve => { release = resolve; });
  await page.route(/\/emoji-data\.js/, async route => {
    await arrived;
    await route.continue();
  });
  await page.goto('/', { waitUntil: 'commit' });
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await page.locator('#compose-emoji-btn').click();
  const search = page.locator('#compose-emoji-search');
  await search.fill('ok');
  await expect(page.locator('#compose-emoji-grid button')).toHaveCount(0);
  release();
  await expect(page.locator('#compose-emoji-grid button:visible').first()).toHaveAttribute('data-emoji', '👌');
  await search.press('Enter');
  await expect(page.locator('#compose-input')).toHaveValue('👌');
});

test('a catalog 404 leaves both grids empty and the composer can still send', async ({ page }) => {
  await page.route(/\/emoji-data\.js/, route => route.fulfill({ status: 404 }));
  await openThread(page);
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-search')).toBeFocused();
  await expect(page.locator('#compose-emoji-grid button')).toHaveCount(0);
  await page.keyboard.press('Escape');

  const panel = await openReactionPicker(page.locator('#messages-area .msg').last());
  await expect(panel.locator('.emoji-search input')).toBeFocused();
  await expect(panel.locator('.emoji-grid button')).toHaveCount(0);
  await page.keyboard.press('Escape');

  const text = `Without the emoji catalog ${Date.now()}`;
  await page.locator('#compose-input').fill(text);
  const sent = page.waitForResponse('**/api/v1/outbox/messages');
  await page.locator('#send-btn').click();
  const response = await sent;
  expect(response.ok()).toBe(true);
  expect(response.request().postDataJSON().body).toBe(text);
  await expect(page.locator('#messages-area')).toContainText(text);
});

test.describe('offline emoji catalog', () => {
  test.use({ serviceWorkers: 'allow' });

  test('loads the bundled catalog after an offline reload', async ({ page, context }) => {
    await page.goto('/');
    await page.evaluate(() => navigator.serviceWorker.ready);
    await expect.poll(() => page.evaluate(async () => {
      const response = await caches.match(document.querySelector('script[src^="/emoji-data.js"]').src);
      return !!response && response.ok;
    })).toBe(true);
    await context.setOffline(true);
    await page.reload();
    expect(await page.evaluate(() => OPENMESSAGE_EMOJI_DATA.flatMap(category => category.emojis)
      .some(([emoji, name]) => emoji === '🤦' && name === 'person facepalming'))).toBe(true);
  });
});

test('a reaction search keeps its matches and the search field on screen in a low window', async ({ page }) => {
  await page.setViewportSize({ width: 1024, height: 642 });
  await openThread(page);
  const panel = await openReactionPicker(page.locator('#messages-area .msg.received').last());
  const search = panel.locator('.emoji-search input');
  await expect(search).toBeFocused();

  // This also counts what the thread cuts off. Scrolling stops at whole pixels, so allow a sliver.
  const onScreen = { ratio: 0.95 };
  await search.fill('shrug');
  const shrug = panel.locator('.emoji-grid button[data-base="🤷"]');
  await expect(panel.locator('.emoji-grid button:visible')).toHaveCount(1);
  await expect(shrug).toBeInViewport(onScreen);
  await expect(search).toBeInViewport(onScreen);

  // Fewer letters bring back a tall list, which grows upward.
  await search.fill('s');
  await expect(search).toBeInViewport(onScreen);
  await expect(panel.locator('.emoji-grid button:visible').first()).toBeInViewport(onScreen);

  // Matches from two categories take two rows, and the panel gets shorter again.
  await search.fill('wave');
  await expect(panel.locator('.emoji-grid button[data-base="👋"]')).toBeInViewport(onScreen);
  await expect(panel.locator('.emoji-grid button[data-base="🌊"]')).toBeInViewport(onScreen);
  await expect(search).toBeInViewport(onScreen);
});

const { test, expect } = require('@playwright/test');

async function openThread(page) {
  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
}

test('searches common emoji and inserts a complete facepalm sequence at the cursor', async ({ page }) => {
  await openThread(page);
  const input = page.locator('#compose-input');
  await input.fill('Before after');
  await input.evaluate(el => el.setSelectionRange(7, 7));
  await page.locator('#compose-emoji-btn').click();

  const search = page.locator('#compose-emoji-search');
  const grid = page.locator('#compose-emoji-grid');
  for (const [query, emoji] of [
    ['facepalm', '🤦'], ['face palm', '🤦🏽‍♀️'], ['smh', '🤦‍♂️'],
    ['shrug', '🤷'], ['idk', '🤷🏿'], ['melting', '🫠'],
    ['pink heart', '🩷'], ['phoenix', '🐦‍🔥'], ['eyes', '👀'],
    ['party', '🎉'], ['usa', '🇺🇸'],
  ]) {
    await search.fill(query);
    await expect(grid.locator(`button[data-emoji="${emoji}"]`)).toBeVisible();
  }
  await search.fill('no-such-emoji');
  await expect(grid.locator('button:visible')).toHaveCount(0);
  await expect(grid.locator('.emoji-cat-label:visible')).toHaveCount(0);

  await search.fill('facepalm');
  await grid.locator('button[data-emoji="🤦🏽‍♀️"]').click();
  await expect(input).toHaveValue('Before 🤦🏽‍♀️after');
  await expect(input).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
});

test('finds whole words before parts of words', async ({ page }) => {
  await openThread(page);
  const input = page.locator('#compose-input');
  await page.locator('#compose-emoji-btn').click();
  const search = page.locator('#compose-emoji-search');
  const shown = page.locator('#compose-emoji-grid button:visible');
  for (const [query, first] of [
    ['ok', '👌'],               // not "broken heart"
    ['OK', '👌'],
    ['ski', '🎿'],              // not "skin tone"
    ['car', '🚃'],              // not "scared"
    ['light', '🩵'],            // not "light skin tone"
    ['book', '📕'],             // "closed book", and "books" with it
    ['face palm', '🤦'],
    ['🇵🇾', '🇵🇾'],
    ['Ⓜ️', 'Ⓜ️'],
    ['facepalmi', '🤦'],        // no whole word, so part of one
    ['dark skin', '👋🏾'],
  ]) {
    await search.fill(query);
    await expect(shown.first(), query).toHaveAttribute('data-emoji', first);
  }
  await search.fill('book');
  await expect(page.locator('#compose-emoji-grid button[data-emoji="📚"]')).toBeVisible();
  await search.fill('light');
  await expect(page.locator('#compose-emoji-grid button[data-emoji="👋🏻"]')).toBeHidden();
  await search.fill('ski');
  await expect(shown).toHaveCount(1);
  await search.press('Enter');
  await expect(input).toHaveValue('🎿');
  await search.fill('');
  await expect(shown).toHaveCount(3944);
  const blackHeart = page.locator('#compose-emoji-grid button[data-emoji="🖤"]');
  await expect(blackHeart).toHaveAttribute('title', 'black heart');
  await expect(blackHeart).toHaveAttribute('aria-label', 'black heart');
});

test('offers named emoji without duplicates in a narrow compose picker', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await openThread(page);
  await expect(page.locator('#compose-emoji-grid button')).toHaveCount(0);
  await page.locator('#compose-emoji-btn').click();
  const catalog = await page.locator('#compose-emoji-grid').evaluate(grid => {
    const buttons = Array.from(grid.querySelectorAll('button'));
    return {
      count: buttons.length,
      unique: new Set(buttons.map(button => button.dataset.emoji)).size,
      named: buttons.every(button => button.title && button.title === button.getAttribute('aria-label')),
      fits: grid.scrollWidth <= grid.clientWidth + 1,
    };
  });
  expect(catalog.count).toBe(3944);
  expect(catalog.unique).toBe(catalog.count);
  expect(catalog.named).toBe(true);
  expect(catalog.fits).toBe(true);
});

test('sends the selected facepalm skin-tone variant as a reaction', async ({ page }) => {
  await openThread(page);
  let reaction;
  await page.route('**/api/react', async route => {
    reaction = route.request().postDataJSON();
    await route.fulfill({ json: { ok: true } });
  });
  const message = page.locator('#messages-area .msg').last();
  const messageID = await message.getAttribute('data-msg-id');
  await message.hover();
  await message.locator('.action-react').click();
  await message.locator('.emoji-plus').click();
  const panel = message.locator('.emoji-full-panel');
  await panel.locator('input').fill('facepalm');
  const choice = panel.locator('button[data-emoji="🤦🏽‍♂️"]');
  await expect(choice).toHaveAttribute('aria-label', 'man facepalming: medium skin tone');
  await expect(choice).toHaveAttribute('title', 'man facepalming: medium skin tone');
  await choice.click();
  await expect.poll(() => reaction).toMatchObject({
    message_id: messageID,
    emoji: '🤦🏽‍♂️',
    action: 'add',
  });
  await expect(panel).not.toHaveClass(/show/);
});

test('opens conversations even when the emoji catalog fails to load', async ({ page }) => {
  await page.route('**/emoji-data.js', route => route.abort());
  await openThread(page);
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-search')).toBeVisible();
  await expect(page.locator('#compose-emoji-grid button')).toHaveCount(0);
});

test.describe('offline emoji catalog', () => {
  test.use({ serviceWorkers: 'allow' });

  test('loads the bundled catalog after an offline reload', async ({ page, context }) => {
    await page.goto('/');
    await page.evaluate(() => navigator.serviceWorker.ready);
    await expect.poll(() => page.evaluate(async () => {
      const response = await caches.match('/emoji-data.js');
      return !!response && response.ok;
    })).toBe(true);
    await context.setOffline(true);
    await page.reload();
    expect(await page.evaluate(() => OPENMESSAGE_EMOJI_DATA.flatMap(category => category.emojis)
      .some(([emoji, name]) => emoji === '🤦' && name === 'person facepalming'))).toBe(true);
  });
});

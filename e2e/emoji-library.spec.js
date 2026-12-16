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

test('puts first the emoji Enter inserts, the one it inserted before the full catalog', async ({ page }) => {
  await openThread(page);
  const input = page.locator('#compose-input');
  await page.locator('#compose-emoji-btn').click();
  const search = page.locator('#compose-emoji-search');
  const grid = page.locator('#compose-emoji-grid');
  // The first emoji on screen, by position, not by place in the page.
  const firstShown = () => grid.evaluate(el => {
    const shown = Array.from(el.querySelectorAll('button'))
      .filter(button => button.style.display !== 'none')
      .map(button => ({ emoji: button.dataset.emoji, box: button.getBoundingClientRect() }));
    shown.sort((a, b) => (a.box.top - b.box.top) || (a.box.left - b.box.left));
    return shown.length ? shown[0].emoji : null;
  });
  for (const [query, first] of [
    // What Enter inserted before the full catalog.
    ['mic', '🎤'],              // not "anatomical heart"
    ['air', '✈️'],              // not "blond hair"
    ['cla', '👏'],              // not "exclamation"
    ['right arrow', '➡️'],      // not "up-right arrow"
    ['down arrow', '⬇️'],
    ['open mouth', '😮'],
    ['kitt', '🐱'],             // not "St. Kitts & Nevis"
    ['ok', '👌'],               // not "broken heart"
    ['OK', '👌'],
    ['ski', '🎿'],
    ['cross mark', '❌'],
    ['smiling', '🙂'],          // an old keyword match, not just a name match
    // Only in the full catalog: the first match.
    ['melting', '🫠'],
    ['pink heart', '🩷'],
    ['facepalm', '🤦'],
    ['applau', '👏'],           // through an old keyword, "applause"
    ['☎', '☎️'],                // pasted without its variation selector
    ['Ⓜ', 'Ⓜ️'],
    ['😀\uFE0F', '😀'],         // pasted with a variation selector it doesn't have
    ['🇵🇾', '🇵🇾'],
  ]) {
    await search.fill(query);
    await expect(grid.locator('button.emoji-top-match'), query).toHaveAttribute('data-emoji', first);
    expect(await firstShown(), query).toBe(first);
  }
  // Skin tones aren't searched, so a short search doesn't show thousands of them.
  await search.fill('ski');
  await expect(grid.locator('button:visible')).toHaveCount(2);
  await search.fill('light');
  await expect(grid.locator('button[data-emoji="👋🏻"]')).toBeHidden();
  await search.fill('waving');
  await expect(grid.locator('button[data-emoji="👋🏻"]')).toBeVisible();

  await search.fill('mic');
  await search.press('Enter');
  await expect(input).toHaveValue('🎤');
  await search.fill('melting');
  await search.press('Enter');
  await expect(input).toHaveValue('🎤🫠');
  await search.fill('');
  await expect(grid.locator('button:visible')).toHaveCount(3944);
  await expect(grid.locator('button.emoji-top-match')).toHaveCount(0);
  const blackHeart = grid.locator('button[data-emoji="🖤"]');
  await expect(blackHeart).toHaveAttribute('title', 'black heart');
  await expect(blackHeart).toHaveAttribute('aria-label', 'black heart');
});

test('finds the same emoji in the reaction picker', async ({ page }) => {
  await openThread(page);
  const message = page.locator('#messages-area .msg').last();
  await message.hover();
  await message.locator('.action-react').click();
  await message.locator('.emoji-plus').click();
  const panel = message.locator('.emoji-full-panel');
  for (const [query, emoji] of [['applau', '👏'], ['☎', '☎️'], ['mic', '🎤']]) {
    await panel.locator('input').fill(query);
    await expect(panel.locator(`button[data-emoji="${emoji}"]`), query).toBeVisible();
    await expect(panel.locator('button.emoji-top-match'), query).toHaveAttribute('data-emoji', emoji);
  }
});

test('offers named emoji without duplicates in a narrow compose picker', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await openThread(page);
  await expect(page.locator('#compose-emoji-grid button')).toHaveCount(0);
  await page.locator('#compose-emoji-btn').click();
  const catalog = await page.locator('#compose-emoji-grid').evaluate(grid => {
    const names = new Map(OPENMESSAGE_EMOJI_DATA.flatMap(category => category.emojis));
    const buttons = Array.from(grid.querySelectorAll('button'));
    return {
      count: buttons.length,
      unique: new Set(buttons.map(button => button.dataset.emoji)).size,
      // Each button is labelled with its own catalog name, and only that.
      named: buttons.every(button => button.title === names.get(button.dataset.emoji)
        && button.getAttribute('aria-label') === names.get(button.dataset.emoji)),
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

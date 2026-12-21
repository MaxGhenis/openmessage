const { test, expect } = require('@playwright/test');
const { authenticatedStorageState } = require('./control-token');

const TOP_SIX_EMOJIS = ['😂', '❤️', '👍', '👎', '😮', '😢'];
const ALL_TWELVE_EMOJIS = [...TOP_SIX_EMOJIS, '😡', '🙏', '🔥', '🎉', '👀', '💯'];

function threadItem(page, name) {
  return page.locator('#conversation-list .convo-item').filter({ hasText: name }).first();
}

async function openThread(page, name) {
  await page.goto('/');
  const item = threadItem(page, name);
  await expect(item).toBeVisible();
  await item.click();
  await expect(page.locator('#chat-header-name')).toHaveText(name);
  await expect(page.locator('#messages-area .msg').first()).toBeVisible();
  // Let initial bottom-scroll and resize-observer RAFs settle before hovering messages.
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => requestAnimationFrame(resolve)))));
}

async function openQuickPicker(msg, { scrollIntoView = true } = {}) {
  const reactBtn = msg.locator(':scope > .msg-actions .action-react');
  const picker = msg.locator(':scope > .emoji-picker');
  await expect(async () => {
    if (scrollIntoView) await msg.scrollIntoViewIfNeeded();
    await msg.hover();
    await expect(reactBtn).toBeVisible({ timeout: 500 });
    await reactBtn.click({ timeout: 500 });
    await expect(picker).toHaveClass(/show/, { timeout: 500 });
  }).toPass({ timeout: 10_000 });
  return picker;
}

async function pickerLayoutMetrics(page, picker) {
  return picker.evaluate((el) => {
    const area = document.getElementById('messages-area');
    const areaRect = area.getBoundingClientRect();
    const pickerRect = el.getBoundingClientRect();
    const emojiButtons = Array.from(el.querySelectorAll('button[data-emoji]')).map((btn) => {
      const style = getComputedStyle(btn);
      const rect = btn.getBoundingClientRect();
      return {
        emoji: btn.dataset.emoji || '',
        visible: style.display !== 'none' && rect.width > 0 && rect.height > 0,
        left: rect.left,
        right: rect.right,
        top: rect.top,
        bottom: rect.bottom,
      };
    });
    const plusBtn = el.querySelector('.emoji-plus');
    const plusStyle = plusBtn ? getComputedStyle(plusBtn) : null;
    const plusRect = plusBtn ? plusBtn.getBoundingClientRect() : null;
    return {
      areaRect: {
        left: areaRect.left,
        right: areaRect.right,
        top: areaRect.top,
        bottom: areaRect.bottom,
      },
      pickerRect: {
        left: pickerRect.left,
        right: pickerRect.right,
        top: pickerRect.top,
        bottom: pickerRect.bottom,
      },
      flipBelow: el.classList.contains('flip-below'),
      visibleEmojis: emojiButtons.filter((b) => b.visible).map((b) => b.emoji),
      hiddenEmojis: emojiButtons.filter((b) => !b.visible).map((b) => b.emoji),
      visibleEmojiRects: emojiButtons.filter((b) => b.visible),
      plusVisible: !!(plusStyle && plusStyle.display !== 'none' && plusRect && plusRect.width > 0 && plusRect.height > 0),
      plusRect: plusRect ? {
        left: plusRect.left,
        right: plusRect.right,
        top: plusRect.top,
        bottom: plusRect.bottom,
      } : null,
    };
  });
}

function expectInsideHorizontalBounds(metrics, tolerance = 1) {
  expect(metrics.pickerRect.left).toBeGreaterThanOrEqual(metrics.areaRect.left - tolerance);
  expect(metrics.pickerRect.right).toBeLessThanOrEqual(metrics.areaRect.right + tolerance);
  for (const btn of metrics.visibleEmojiRects) {
    expect(btn.left).toBeGreaterThanOrEqual(metrics.areaRect.left - tolerance);
    expect(btn.right).toBeLessThanOrEqual(metrics.areaRect.right + tolerance);
  }
  expect(metrics.plusVisible).toBe(true);
  expect(metrics.plusRect.left).toBeGreaterThanOrEqual(metrics.areaRect.left - tolerance);
  expect(metrics.plusRect.right).toBeLessThanOrEqual(metrics.areaRect.right + tolerance);
}

test('desktop keeps 12 quick reactions while mobile shows 6 + "+" without clipping on sent or received bubbles', async ({ page }) => {
  let reactedEmoji = null;
  await page.route('**/api/react', async (route) => {
    const body = JSON.parse(route.request().postData() || '{}');
    reactedEmoji = body.emoji;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });

  await page.setViewportSize({ width: 1280, height: 800 });
  await openThread(page, 'Sarah Chen');

  const receivedMsg = page.locator('#messages-area .msg.received').last();
  const sentMsg = page.locator('#messages-area .msg.sent').last();

  const desktopPicker = await openQuickPicker(receivedMsg);
  const desktopMetrics = await pickerLayoutMetrics(page, desktopPicker);
  expect(desktopMetrics.visibleEmojis).toEqual(ALL_TWELVE_EMOJIS);
  expect(desktopMetrics.hiddenEmojis).toEqual([]);
  expectInsideHorizontalBounds(desktopMetrics);
  await page.keyboard.press('Escape');

  for (const viewport of [{ width: 375, height: 812 }, { width: 360, height: 780 }]) {
    await page.setViewportSize(viewport);
    for (const targetMsg of [receivedMsg, sentMsg]) {
      const picker = await openQuickPicker(targetMsg);
      const metrics = await pickerLayoutMetrics(page, picker);
      expect(metrics.visibleEmojis).toEqual(TOP_SIX_EMOJIS);
      expect(metrics.hiddenEmojis).toEqual(ALL_TWELVE_EMOJIS.slice(6));
      expectInsideHorizontalBounds(metrics);
      await page.keyboard.press('Escape');
    }
  }

  // Open "+" on received bubble at 360x780 and send a reaction outside the top 6.
  const mobilePicker = await openQuickPicker(receivedMsg);
  const plusBtn = mobilePicker.locator('.emoji-plus');
  await expect(plusBtn).toHaveAttribute('aria-label', 'More reactions');
  await plusBtn.click();

  const fullPanel = receivedMsg.locator(':scope > .emoji-full-panel');
  await expect(fullPanel).toHaveClass(/show/);
  const panelBounds = await fullPanel.evaluate((el) => {
    const areaRect = document.getElementById('messages-area').getBoundingClientRect();
    const rect = el.getBoundingClientRect();
    return {
      left: rect.left,
      right: rect.right,
      areaLeft: areaRect.left,
      areaRight: areaRect.right,
    };
  });
  expect(panelBounds.left).toBeGreaterThanOrEqual(panelBounds.areaLeft - 1);
  expect(panelBounds.right).toBeLessThanOrEqual(panelBounds.areaRight + 1);

  await fullPanel.locator('.emoji-search input').fill('tada');
  const partyBtn = fullPanel.locator('.emoji-grid button[data-emoji="🎉"]');
  await expect(partyBtn).toBeVisible();
  await partyBtn.click();
  await expect.poll(() => reactedEmoji).toBe('🎉');
});

test('coarse-pointer touch device in wide landscape keeps 6 quick reactions + "+"', async ({ browser }) => {
  const context = await browser.newContext({
    storageState: authenticatedStorageState,
    viewport: { width: 844, height: 390 },
    isMobile: true,
    hasTouch: true,
  });
  try {
    const page = await context.newPage();
    await openThread(page, 'Sarah Chen');
    const receivedMsg = page.locator('#messages-area .msg.received').last();
    const picker = await openQuickPicker(receivedMsg);
    const metrics = await pickerLayoutMetrics(page, picker);
    expect(metrics.visibleEmojis).toEqual(TOP_SIX_EMOJIS);
    expect(metrics.hiddenEmojis).toEqual(ALL_TWELVE_EMOJIS.slice(6));
    expectInsideHorizontalBounds(metrics);
  } finally {
    await context.close();
  }
});

test('group chat avatar offset and topmost message clamp reaction popovers inside #messages-area', async ({ page }) => {
  await page.setViewportSize({ width: 360, height: 780 });
  await openThread(page, 'Strategy Lab');

  const groupReceivedMsg = page.locator('#messages-area .msg-row.received .msg').first();
  await expect(groupReceivedMsg).toBeVisible();

  for (const viewport of [{ width: 360, height: 780 }, { width: 310, height: 700 }, { width: 290, height: 700 }]) {
    await page.setViewportSize(viewport);
    const picker = await openQuickPicker(groupReceivedMsg);
    const metrics = await pickerLayoutMetrics(page, picker);
    expect(metrics.visibleEmojis).toEqual(TOP_SIX_EMOJIS);
    expectInsideHorizontalBounds(metrics);
    if (viewport.width <= 300) {
      expect(metrics.plusRect.right - metrics.plusRect.left).toBeLessThanOrEqual(33);
    }

    await picker.locator('.emoji-plus').click();
    const fullPanel = groupReceivedMsg.locator(':scope > .emoji-full-panel');
    await expect(fullPanel).toHaveClass(/show/);
    const panelBounds = await fullPanel.evaluate((el) => {
      const areaRect = document.getElementById('messages-area').getBoundingClientRect();
      const rect = el.getBoundingClientRect();
      return {
        left: rect.left,
        right: rect.right,
        areaLeft: areaRect.left,
        areaRight: areaRect.right,
      };
    });
    expect(panelBounds.left).toBeGreaterThanOrEqual(panelBounds.areaLeft - 1);
    expect(panelBounds.right).toBeLessThanOrEqual(panelBounds.areaRight + 1);
    await page.keyboard.press('Escape');
  }

  // Position the message right at the top edge of a scrolled #messages-area so both popovers flip below without jumping scrollTop.
  await page.setViewportSize({ width: 360, height: 780 });
  await page.waitForTimeout(250);
  const initialScrollTop = await page.evaluate(async () => {
    const area = document.getElementById('messages-area');
    const topPad = document.createElement('div');
    topPad.style.height = '600px';
    topPad.style.flexShrink = '0';
    area.insertBefore(topPad, area.firstChild);
    const bottomPad = document.createElement('div');
    bottomPad.style.height = '1200px';
    bottomPad.style.flexShrink = '0';
    area.appendChild(bottomPad);
    await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
    area.dispatchEvent(new WheelEvent('wheel', { deltaY: -500 }));
    const msg = area.querySelector('.msg-row.received .msg');
    const areaTop = area.getBoundingClientRect().top;
    const msgTop = msg.getBoundingClientRect().top;
    // Leave 20px above .msg so .action-react (top: -16px) is already inside #messages-area
    // and Playwright doesn't auto-scroll the message to the center, while .emoji-picker (~44px) still clips.
    area.scrollTop += (msgTop - areaTop - 20);
    area.dispatchEvent(new Event('scroll'));
    await new Promise(r => requestAnimationFrame(r));
    return area.scrollTop;
  });
  expect(initialScrollTop).toBeGreaterThan(100);

  const flippedPicker = await openQuickPicker(groupReceivedMsg, { scrollIntoView: false });
  const flippedMetrics = await pickerLayoutMetrics(page, flippedPicker);
  expect(flippedMetrics.flipBelow).toBe(true);
  expect(flippedMetrics.pickerRect.top).toBeGreaterThanOrEqual(flippedMetrics.areaRect.top - 1);
  expectInsideHorizontalBounds(flippedMetrics);

  await flippedPicker.locator('.emoji-plus').click();
  const flippedFullPanel = groupReceivedMsg.locator(':scope > .emoji-full-panel');
  await expect(flippedFullPanel).toHaveClass(/show/);
  await expect(flippedFullPanel.locator('.emoji-search input')).toBeFocused();
  const fullFlipMetrics = await flippedFullPanel.evaluate((el) => {
    const area = document.getElementById('messages-area');
    const areaRect = area.getBoundingClientRect();
    const rect = el.getBoundingClientRect();
    return {
      flipBelow: el.classList.contains('flip-below'),
      top: rect.top,
      areaTop: areaRect.top,
      scrollTop: area.scrollTop,
    };
  });
  expect(fullFlipMetrics.flipBelow).toBe(true);
  expect(fullFlipMetrics.top).toBeGreaterThanOrEqual(fullFlipMetrics.areaTop - 1);
  expect(Math.abs(fullFlipMetrics.scrollTop - initialScrollTop)).toBeLessThanOrEqual(2);
});

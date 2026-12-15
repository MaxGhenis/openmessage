const { test, expect } = require('@playwright/test');

test.use({
  colorScheme: 'dark',
  viewport: { width: 1280, height: 800 },
});

function makeMessages(startIndex, count, conversationID = 'conv1') {
  return Array.from({ length: count }, (_, idx) => {
    const num = startIndex + idx;
    return {
      MessageID: `scroll-msg-${num}`,
      ConversationID: conversationID,
      SenderName: num % 2 === 1 ? 'Sarah Chen' : 'You',
      SenderNumber: num % 2 === 1 ? '+15550000001' : '+15550000000',
      Body: `Scroll test message ${num} with enough text to ensure the thread overflows vertically.`,
      TimestampMS: 1700000000000 + num * 60000,
      Status: num % 2 === 1 ? 'RECEIVED' : 'SENT',
      IsFromMe: num % 2 === 0,
      SourcePlatform: 'sms',
    };
  });
}

async function expectSettledAtBottom(page, expectedLatestBody) {
  const messagesArea = page.locator('#messages-area');
  const scrollBtn = page.locator('#scroll-to-bottom-btn');

  await expect(scrollBtn).toBeHidden();
  await expect(messagesArea.locator('.msg').last()).toContainText(expectedLatestBody);
  await expect
    .poll(async () => messagesArea.evaluate(
      el => Math.max(0, el.scrollHeight - el.scrollTop - el.clientHeight)
    ))
    .toBeLessThanOrEqual(2);
  await expect
    .poll(async () => messagesArea.evaluate(container => {
      const messages = container.querySelectorAll('.msg');
      const last = messages[messages.length - 1];
      if (!last) return false;
      const containerRect = container.getBoundingClientRect();
      const lastRect = last.getBoundingClientRect();
      return lastRect.bottom <= containerRect.bottom + 1 && lastRect.top >= containerRect.top;
    }))
    .toBe(true);
}

test('scroll-to-bottom button appears when scrolled up, jumps to end of chat, and avoids header overlap at 340x200', async ({ page }) => {
  const messages = makeMessages(1, 60);

  await page.route(/\/api\/conversations\/[^/]+\/messages(\?|$)/, async route => {
    const url = new URL(route.request().url());
    const before = Number(url.searchParams.get('before') || '0');
    if (before > 0) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([]),
      });
    }
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(messages.slice().reverse()),
    });
  });

  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

  const messagesArea = page.locator('#messages-area');
  const scrollBtn = page.locator('#scroll-to-bottom-btn');

  await expect(messagesArea.locator('.msg')).toHaveCount(60);
  await expect(scrollBtn).toBeHidden();
  // Let initial holdThreadBottomFollow(180ms) settle so user wheel intent isn't ignored.
  await page.waitForTimeout(250);

  // Scroll up far enough that we are no longer near the bottom.
  await messagesArea.evaluate(el => {
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -500 }));
    el.scrollTop = 0;
    el.dispatchEvent(new Event('scroll'));
  });

  await expect(scrollBtn).toBeVisible();

  const [areaBox, btnBox] = await Promise.all([
    messagesArea.boundingBox(),
    scrollBtn.boundingBox(),
  ]);
  expect(areaBox).not.toBeNull();
  expect(btnBox).not.toBeNull();
  expect(btnBox.y + btnBox.height).toBeLessThanOrEqual(areaBox.y + areaBox.height);
  expect(btnBox.y).toBeGreaterThan(areaBox.y + areaBox.height - 90);
  const areaCenterX = areaBox.x + areaBox.width / 2;
  const btnCenterX = btnBox.x + btnBox.width / 2;
  expect(Math.abs(btnCenterX - areaCenterX)).toBeLessThanOrEqual(2);

  // Narrow short viewport (340x200) hides the button instead of letting it overlap #thread-search-input.
  await page.setViewportSize({ width: 340, height: 200 });
  const searchInput = page.locator('#thread-search-input');
  await expect(searchInput).toBeVisible();
  await messagesArea.evaluate(el => {
    el.scrollTop = 0;
    el.dispatchEvent(new Event('scroll'));
  });
  await expect(scrollBtn).toBeHidden();

  // At 340x360 (narrow short viewport) the pane is tall enough to show the button below the header search input.
  await page.setViewportSize({ width: 340, height: 360 });
  await expect(scrollBtn).toBeVisible();
  const [searchBox360, btnBox360] = await Promise.all([
    searchInput.boundingBox(),
    scrollBtn.boundingBox(),
  ]);
  expect(btnBox360.y).toBeGreaterThanOrEqual(searchBox360.y + searchBox360.height);

  await page.setViewportSize({ width: 1280, height: 800 });
  await expect(scrollBtn).toBeVisible();

  // Clicking the button settles tightly at the bottom with the latest message visible.
  await scrollBtn.click();
  await expectSettledAtBottom(page, 'Scroll test message 60 ');
});

test('scroll-to-bottom jump stays at bottom when a pending older-page load completes', async ({ page }) => {
  const latestPage = makeMessages(101, 100);
  const olderPage = makeMessages(1, 100);

  let markOlderStarted;
  const olderStarted = new Promise(resolve => { markOlderStarted = resolve; });
  let releaseOlder;
  const olderGate = new Promise(resolve => { releaseOlder = resolve; });

  await page.route(/\/api\/conversations\/[^/]+\/messages(\?|$)/, async route => {
    const url = new URL(route.request().url());
    const before = Number(url.searchParams.get('before') || '0');
    if (before > 0) {
      markOlderStarted();
      await olderGate;
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(olderPage.slice().reverse()),
      });
    }
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(latestPage.slice().reverse()),
    });
  });

  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

  const messagesArea = page.locator('#messages-area');
  const scrollBtn = page.locator('#scroll-to-bottom-btn');
  await expect(messagesArea.locator('.msg')).toHaveCount(100);

  // Scroll to top to kick off an older-page fetch, then jump to bottom while it is still pending.
  await messagesArea.evaluate(el => {
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -500 }));
    el.scrollTop = 0;
    el.dispatchEvent(new Event('scroll'));
  });
  await olderStarted;
  await expect(scrollBtn).toBeVisible();

  await scrollBtn.click();
  await expectSettledAtBottom(page, 'Scroll test message 200 ');

  // Completing the older-page fetch must merge older messages without pulling the viewport back up.
  releaseOlder();
  await expect
    .poll(async () => page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages))
    .toBe(200);
  await expectSettledAtBottom(page, 'Scroll test message 200 ');
});

test('scroll-to-bottom from centered search preserves AI draft edits and ignores stale search errors', async ({ page }) => {
  const allMessages = makeMessages(1, 40);
  const olderHit = allMessages[0];
  const centeredSlice = allMessages.slice(0, 15);
  const draftBody = 'Original AI draft reply';

  let failPendingSearch = false;
  let markPendingSearchStarted;
  const pendingSearchStarted = new Promise(resolve => { markPendingSearchStarted = resolve; });
  let releasePendingSearch;
  const pendingSearchGate = new Promise(resolve => { releasePendingSearch = resolve; });

  await page.route(/\/api\/conversations\/[^/]+\/messages(\?|$)/, async route => {
    const url = new URL(route.request().url());
    const before = Number(url.searchParams.get('before') || '0');
    if (before > 0) {
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([]),
      });
    }
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(allMessages.slice().reverse()),
    });
  });

  await page.route(/\/api\/conversations\/[^/]+\/search(\?|$)/, async route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify([olderHit]),
  }));

  await page.route(/\/api\/conversations\/[^/]+\/messages-around(\?|$)/, async route => {
    if (failPendingSearch) {
      markPendingSearchStarted();
      await pendingSearchGate;
      return route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'boom' }),
      });
    }
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(centeredSlice),
    });
  });

  await page.route(/\/api\/drafts(\?|$)/, async route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify([{
      DraftID: 'draft-scroll-1',
      ConversationID: 'conv1',
      Body: draftBody,
    }]),
  }));

  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

  const draftTextarea = page.locator('#messages-area textarea.draft-text');
  await expect(draftTextarea).toHaveValue(draftBody);
  await draftTextarea.fill('Draft edited before search');

  // Enter centered search mode and keep editing the AI draft.
  await page.locator('#thread-search-input').fill('message 1');
  await expect(page.locator('#thread-search-results .thread-search-result').first()).toBeVisible();
  await page.locator('#thread-search-results .thread-search-result').first().click();

  await expect(page.locator('#messages-area .msg').filter({ hasText: 'Scroll test message 40 ' })).toHaveCount(0);
  await expect(draftTextarea).toHaveValue('Draft edited before search');
  await draftTextarea.fill('Draft edited inside search view');

  const scrollBtn = page.locator('#scroll-to-bottom-btn');
  await expect(scrollBtn).toBeVisible();
  await scrollBtn.click();

  await expectSettledAtBottom(page, 'Scroll test message 40 ');
  await expect(draftTextarea).toHaveValue('Draft edited inside search view');

  // If a pending centered-search request fails after jumping back to latest, latest stays intact.
  failPendingSearch = true;
  await page.locator('#thread-search-input').fill('message 1');
  await expect(page.locator('#thread-search-results .thread-search-result').first()).toBeVisible();
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await pendingSearchStarted;
  await expect(scrollBtn).toBeVisible();
  await scrollBtn.click();
  await expectSettledAtBottom(page, 'Scroll test message 40 ');

  releasePendingSearch();
  await page.waitForTimeout(100);
  await expectSettledAtBottom(page, 'Scroll test message 40 ');
  await expect(page.locator('#messages-area .thread-placeholder.is-error')).toHaveCount(0);
  await expect(draftTextarea).toHaveValue('Draft edited inside search view');
});

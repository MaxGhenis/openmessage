const { test, expect } = require('@playwright/test');

test.use({
  colorScheme: 'dark',
  viewport: { width: 1280, height: 800 },
});

test('scroll-to-bottom button appears when scrolled up and jumps to end of chat', async ({ page }) => {
  const messages = Array.from({ length: 60 }, (_, idx) => ({
    MessageID: `scroll-msg-${idx + 1}`,
    ConversationID: 'conv1',
    SenderName: idx % 2 === 0 ? 'Sarah Chen' : 'You',
    SenderNumber: idx % 2 === 0 ? '+15550000001' : '+15550000000',
    Body: `Scroll test message ${idx + 1} with enough text to ensure the thread overflows vertically.`,
    TimestampMS: 1700000000000 + idx * 60000,
    Status: idx % 2 === 0 ? 'RECEIVED' : 'SENT',
    IsFromMe: idx % 2 !== 0,
    SourcePlatform: 'sms',
  }));

  await page.route('**/api/conversations/*/messages*', async route => {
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
      body: JSON.stringify(messages),
    });
  });

  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

  const messagesArea = page.locator('#messages-area');
  const scrollBtn = page.locator('#scroll-to-bottom-btn');

  await expect(messagesArea.locator('.msg')).toHaveCount(60);
  await expect(scrollBtn).toBeHidden();

  // Scroll up far enough that we are no longer near the bottom.
  await messagesArea.evaluate(el => {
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

  // Clicking the button scrolls back to the end and hides the button.
  await scrollBtn.click();

  await expect(scrollBtn).toBeHidden();
  const distanceFromBottom = await messagesArea.evaluate(
    el => Math.max(0, el.scrollHeight - el.scrollTop - el.clientHeight)
  );
  expect(distanceFromBottom).toBeLessThanOrEqual(72);
});

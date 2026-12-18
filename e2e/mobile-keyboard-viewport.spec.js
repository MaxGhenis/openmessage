const { test, expect } = require('@playwright/test');

async function readMobileThreadMetrics(page) {
  return page.evaluate(() => {
    const html = document.documentElement;
    const htmlStyle = window.getComputedStyle(html);
    const bodyStyle = window.getComputedStyle(document.body);
    const app = document.getElementById('app').getBoundingClientRect();
    const header = document.getElementById('chat-header').getBoundingClientRect();
    const msgArea = document.getElementById('messages-area');
    const msgRect = msgArea.getBoundingClientRect();
    const composeEl = document.getElementById('compose-bar');
    const compose = composeEl.getBoundingClientRect();
    const input = document.getElementById('compose-input');
    const inputRect = input.getBoundingClientRect();
    const inputStyle = window.getComputedStyle(input);
    const emojiPanelEl = document.getElementById('compose-emoji-panel');
    const emojiPanelRect = emojiPanelEl && emojiPanelEl.classList.contains('show')
      ? emojiPanelEl.getBoundingClientRect()
      : null;
    const viewportMeta = document.querySelector('meta[name="viewport"]');
    return {
      viewportMeta: viewportMeta ? viewportMeta.getAttribute('content') : '',
      overscrollX: htmlStyle.overscrollBehaviorX,
      overscrollY: htmlStyle.overscrollBehaviorY,
      bodyOverscrollX: bodyStyle.overscrollBehaviorX,
      bodyOverscrollY: bodyStyle.overscrollBehaviorY,
      vvh: html.style.getPropertyValue('--vvh'),
      vvTop: html.style.getPropertyValue('--vv-top'),
      app: { top: app.top, bottom: app.bottom, height: app.height },
      header: { top: header.top, bottom: header.bottom, height: header.height },
      messages: {
        top: msgRect.top,
        bottom: msgRect.bottom,
        height: msgRect.height,
        scrollTop: msgArea.scrollTop,
        scrollHeight: msgArea.scrollHeight,
        clientHeight: msgArea.clientHeight,
      },
      compose: {
        top: compose.top,
        bottom: compose.bottom,
        height: compose.height,
      },
      input: {
        top: inputRect.top,
        bottom: inputRect.bottom,
        fontSize: inputStyle.fontSize,
      },
      emojiPanel: emojiPanelRect
        ? { top: emojiPanelRect.top, bottom: emojiPanelRect.bottom, height: emojiPanelRect.height }
        : null,
    };
  });
}

test.describe('Mobile software keyboard and visualViewport fit', () => {
  test.use({ viewport: { width: 390, height: 844 } });

  test('keeps compose box visible above overlay keyboards via visualViewport listeners, avoids viewport-fit=cover and horizontal overscroll lock, keeps 16px inputs, clears state on zoom, and does not jump scroll on close', async ({ page }) => {
    await page.goto('/');
    const sarahRow = page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first();
    await expect(sarahRow).toBeVisible();
    const convoId = await sarahRow.evaluate((el) => el.dataset.id);

    const baseTs = Date.now() - 60_000;
    await page.route(
      (url) => /^\/api\/conversations\/[^/]+\/messages$/.test(url.pathname) && decodeURIComponent(url.pathname.split('/')[3]) === convoId,
      async (route) => {
        const response = await route.fetch();
        const payload = await response.json();
        const list = Array.isArray(payload) ? payload : (payload.messages || []);
        const synthetic = [];
        for (let i = 0; i < 24; i++) {
          synthetic.push({
            MessageID: `mobile-kb-anchor-${i + 1}`,
            ConversationID: convoId,
            SenderName: 'Sarah Chen',
            SenderNumber: '+14155550101',
            Body: `Mobile keyboard scroll anchor line ${i + 1}`,
            TimestampMS: baseTs + i * 1000,
            Status: 'RECEIVED',
            IsFromMe: false,
            SourcePlatform: 'sms',
          });
        }
        const next = [...synthetic.reverse(), ...list];
        if (Array.isArray(payload)) {
          await route.fulfill({ response, json: next });
        } else {
          payload.messages = next;
          await route.fulfill({ response, json: payload });
        }
      },
    );

    await page.route('**/api/drafts?*', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([{
          DraftID: 'mobile-kb-draft-1',
          ConversationID: convoId,
          Body: 'Draft reply text',
          CreatedAt: Date.now(),
        }]),
      });
    });

    await sarahRow.click();
    await expect(page.locator('#compose-input')).toBeVisible();
    await expect(page.locator('#messages-area')).toContainText('Mobile keyboard scroll anchor line 24');

    const before = await readMobileThreadMetrics(page);
    expect(before.viewportMeta).toContain('interactive-widget=resizes-content');
    expect(before.viewportMeta).not.toContain('viewport-fit=cover');
    expect(before.overscrollY).toBe('none');
    expect(before.overscrollX).toBe('auto');
    expect(before.bodyOverscrollY).toBe('none');
    expect(before.bodyOverscrollX).toBe('auto');
    expect(before.input.fontSize).toBe('16px');
    expect(before.compose.bottom).toBeLessThanOrEqual(844);

    // Emoji search box and real draft textarea must be 16px on mobile to prevent iOS focus zoom.
    await page.locator('#compose-emoji-btn').click();
    const emojiSearch = page.locator('#compose-emoji-search');
    await expect(emojiSearch).toBeVisible();
    expect(await emojiSearch.evaluate((el) => window.getComputedStyle(el).fontSize)).toBe('16px');
    await page.locator('#compose-emoji-btn').click();

    const draftTextarea = page.locator('#messages-area textarea.draft-text');
    await expect(draftTextarea).toBeVisible();
    expect(await draftTextarea.evaluate((el) => window.getComputedStyle(el).fontSize)).toBe('16px');

    // Scroll 120px above the bottom so we can verify closing the keyboard does not subtract height delta on top of clamping.
    await expect.poll(async () => (await readMobileThreadMetrics(page)).messages.scrollTop).toBeGreaterThan(200);
    const nearBottomBefore = await page.evaluate(() => {
      const area = document.getElementById('messages-area');
      area.dispatchEvent(new WheelEvent('wheel', { deltaY: -500, bubbles: true }));
      const maxScroll = Math.max(0, area.scrollHeight - area.clientHeight);
      const target = Math.max(0, maxScroll - 120);
      area.scrollTop = target;
      area.dispatchEvent(new Event('scroll'));
      return { maxScroll, scrollTop: area.scrollTop };
    });
    expect(nearBottomBefore.maxScroll).toBeGreaterThan(200);

    await page.locator('#compose-input').focus();
    await expect(page.locator('#compose-input')).toBeFocused();
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('844px');

    // Open overlay keyboard via visualViewport resize (with offsetTop = 0 first).
    await page.evaluate(() => {
      window.__vvHeightVal = 490;
      window.__vvOffsetTopVal = 0;
      window.__vvScaleVal = 1;
      Object.defineProperty(VisualViewport.prototype, 'height', {
        configurable: true,
        get: () => window.__vvHeightVal,
      });
      Object.defineProperty(VisualViewport.prototype, 'offsetTop', {
        configurable: true,
        get: () => window.__vvOffsetTopVal,
      });
      Object.defineProperty(VisualViewport.prototype, 'scale', {
        configurable: true,
        get: () => window.__vvScaleVal,
      });
      window.visualViewport.dispatchEvent(new Event('resize'));
    });

    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('490px');
    const duringKeyboardResize = await readMobileThreadMetrics(page);
    expect(duringKeyboardResize.vvTop).toBe('0px');
    expect(Math.round(duringKeyboardResize.app.top)).toBe(0);
    expect(Math.round(duringKeyboardResize.app.height)).toBe(490);
    expect(duringKeyboardResize.compose.bottom).toBeLessThanOrEqual(490);
    expect(duringKeyboardResize.input.bottom).toBeLessThanOrEqual(490);
    expect(duringKeyboardResize.messages.bottom).toBeLessThanOrEqual(duringKeyboardResize.compose.top + 1);

    // Open emoji picker at 350px visible height, let focus/focusout sync timers settle,
    // then dispatch an offset-only visualViewport scroll to 250px and verify app + picker stay sized and inside the visible area.
    await page.evaluate(() => {
      window.__vvHeightVal = 350;
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('350px');
    await page.locator('#compose-emoji-btn').click();
    await expect(page.locator('#compose-emoji-panel')).toBeVisible();
    await page.waitForTimeout(400);

    await page.evaluate(() => {
      window.__vvOffsetTopVal = 250;
      window.visualViewport.dispatchEvent(new Event('scroll'));
    });
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));

    const duringOffsetPan = await readMobileThreadMetrics(page);
    expect(duringOffsetPan.vvTop).toBe('250px');
    expect(Math.round(duringOffsetPan.app.top)).toBe(250);
    expect(Math.round(duringOffsetPan.app.height)).toBe(350);
    expect(duringOffsetPan.header.top).toBeGreaterThanOrEqual(249);
    expect(duringOffsetPan.compose.bottom).toBeLessThanOrEqual(250 + 350);
    expect(duringOffsetPan.input.bottom).toBeLessThanOrEqual(250 + 350);
    expect(duringOffsetPan.emojiPanel).not.toBeNull();
    expect(duringOffsetPan.emojiPanel.height).toBeGreaterThan(100);
    expect(duringOffsetPan.emojiPanel.top).toBeGreaterThanOrEqual(250);
    expect(duringOffsetPan.emojiPanel.bottom).toBeLessThanOrEqual(250 + 350);
    await page.locator('#compose-emoji-btn').click();

    // Zooming in clears --vvh and --vv-top instead of leaving stale viewport vars.
    await page.evaluate(() => {
      window.__vvScaleVal = 1.5;
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('');
    const whileZoomed = await readMobileThreadMetrics(page);
    expect(whileZoomed.vvTop).toBe('');

    // Unzoom with keyboard still open, then close keyboard via visualViewport resize and verify scrollTop does not jump away.
    await page.evaluate(() => {
      window.__vvScaleVal = 1;
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('350px');

    await page.evaluate(() => {
      window.__vvHeightVal = 844;
      window.__vvOffsetTopVal = 0;
      window.visualViewport.dispatchEvent(new Event('resize'));
      window.visualViewport.dispatchEvent(new Event('scroll'));
    });

    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('844px');
    const restored = await readMobileThreadMetrics(page);
    expect(restored.vvTop).toBe('0px');
    expect(Math.round(restored.app.height)).toBe(844);
    expect(Math.abs(restored.messages.scrollTop - nearBottomBefore.scrollTop)).toBeLessThanOrEqual(4);
  });

  test('tracks viewport resizes, handles resizes-content, and cleans up on desktop', async ({ page }) => {
    await page.goto('/');
    await page.locator('#conversation-list .convo-item').first().click();
    await expect(page.locator('#compose-input')).toBeVisible();

    await page.setViewportSize({ width: 390, height: 480 });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('480px');
    await page.locator('#compose-input').focus();
    await expect(page.locator('#compose-input')).toBeFocused();
    await expect.poll(async () => (await readMobileThreadMetrics(page)).compose.bottom).toBeLessThanOrEqual(480);

    // Reset to full mobile height unfocused, then focus and shrink to simulate interactive-widget=resizes-content.
    await page.evaluate(() => document.getElementById('compose-input').blur());
    await page.setViewportSize({ width: 390, height: 844 });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('844px');

    await page.locator('#compose-input').focus();
    await page.setViewportSize({ width: 390, height: 480 });

    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('480px');
    const resized = await readMobileThreadMetrics(page);
    expect(resized.compose.bottom).toBeLessThanOrEqual(480);
    expect(resized.input.bottom).toBeLessThanOrEqual(480);
    expect(resized.header.top).toBeGreaterThanOrEqual(0);

    // Expanding to a desktop viewport clears mobile CSS variables.
    await page.setViewportSize({ width: 1280, height: 800 });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('');
    const desktop = await readMobileThreadMetrics(page);
    expect(desktop.vvTop).toBe('');
  });
});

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
    const composeStyle = window.getComputedStyle(composeEl);
    const input = document.getElementById('compose-input');
    const inputRect = input.getBoundingClientRect();
    const inputStyle = window.getComputedStyle(input);
    const viewportMeta = document.querySelector('meta[name="viewport"]');
    return {
      viewportMeta: viewportMeta ? viewportMeta.getAttribute('content') : '',
      overscrollX: htmlStyle.overscrollBehaviorX,
      overscrollY: htmlStyle.overscrollBehaviorY,
      bodyOverscrollX: bodyStyle.overscrollBehaviorX,
      bodyOverscrollY: bodyStyle.overscrollBehaviorY,
      keyboardOpen: html.classList.contains('keyboard-open'),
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
        marginTop: composeStyle.marginTop,
        marginBottom: composeStyle.marginBottom,
        paddingTop: composeStyle.paddingTop,
        paddingLeft: composeStyle.paddingLeft,
        rowGap: composeStyle.rowGap,
      },
      input: {
        top: inputRect.top,
        bottom: inputRect.bottom,
        fontSize: inputStyle.fontSize,
        maxHeight: inputStyle.maxHeight,
      },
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

    await sarahRow.click();
    await expect(page.locator('#compose-input')).toBeVisible();
    await expect(page.locator('#messages-area')).toContainText('Mobile keyboard scroll anchor line 24');

    const before = await readMobileThreadMetrics(page);
    expect(before.viewportMeta).toContain('interactive-widget=resizes-content');
    expect(before.viewportMeta).not.toContain('viewport-fit=cover');
    expect(before.overscrollY).toBe('none');
    expect(before.overscrollX).not.toBe('none');
    expect(before.bodyOverscrollY).toBe('none');
    expect(before.bodyOverscrollX).not.toBe('none');
    expect(before.keyboardOpen).toBe(false);
    expect(before.input.fontSize).toBe('16px');
    expect(before.compose.marginBottom).toBe('12px');
    expect(before.compose.bottom).toBeLessThanOrEqual(844);

    // Emoji search box and draft box must be 16px on mobile to prevent iOS focus zoom.
    await page.locator('#compose-emoji-btn').click();
    const emojiSearch = page.locator('#compose-emoji-search');
    await expect(emojiSearch).toBeVisible();
    expect(await emojiSearch.evaluate((el) => window.getComputedStyle(el).fontSize)).toBe('16px');
    await page.locator('#compose-emoji-btn').click();

    const draftFontSize = await page.evaluate(() => {
      const ta = document.createElement('textarea');
      ta.className = 'draft-text';
      document.body.appendChild(ta);
      const fs = window.getComputedStyle(ta).fontSize;
      ta.remove();
      return fs;
    });
    expect(draftFontSize).toBe('16px');

    // Scroll 120px above the bottom so we can verify closing the keyboard does not subtract height delta on top of clamping.
    await page.waitForTimeout(220);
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

    // Focus and wait past the 100ms/280ms focusin timers so only visualViewport listeners can detect the keyboard below.
    await page.locator('#compose-input').focus();
    await page.waitForTimeout(350);
    expect((await readMobileThreadMetrics(page)).keyboardOpen).toBe(false);

    await page.evaluate(() => {
      window.__origVVHeight = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'height');
      window.__origVVOffsetTop = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'offsetTop');
      window.__origVVScale = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'scale');
      window.__vvHeightVal = 490;
      window.__vvOffsetTopVal = 24;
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
      window.visualViewport.dispatchEvent(new Event('scroll'));
    });

    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(true);
    const duringOverlayKeyboard = await readMobileThreadMetrics(page);
    expect(duringOverlayKeyboard.vvh).toBe('490px');
    expect(duringOverlayKeyboard.vvTop).toBe('24px');
    expect(Math.round(duringOverlayKeyboard.app.top)).toBe(24);
    expect(Math.round(duringOverlayKeyboard.app.height)).toBe(490);
    expect(duringOverlayKeyboard.compose.marginTop).toBe('6px');
    expect(duringOverlayKeyboard.compose.marginBottom).toBe('6px');
    expect(duringOverlayKeyboard.compose.paddingTop).toBe('8px');
    expect(duringOverlayKeyboard.compose.paddingLeft).toBe('10px');
    expect(duringOverlayKeyboard.compose.rowGap).toBe('6px');
    expect(parseFloat(duringOverlayKeyboard.input.maxHeight)).toBeLessThanOrEqual(96);
    expect(duringOverlayKeyboard.header.top).toBeGreaterThanOrEqual(23);
    expect(duringOverlayKeyboard.compose.bottom).toBeLessThanOrEqual(24 + 490);
    expect(duringOverlayKeyboard.input.bottom).toBeLessThanOrEqual(24 + 490);
    expect(duringOverlayKeyboard.messages.bottom).toBeLessThanOrEqual(duringOverlayKeyboard.compose.top + 1);

    // Zooming in clears keyboard state instead of leaving stale --vvh / keyboard-open.
    await page.evaluate(() => {
      window.__vvScaleVal = 1.5;
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(false);
    const whileZoomed = await readMobileThreadMetrics(page);
    expect(whileZoomed.vvh).toBe('');
    expect(whileZoomed.vvTop).toBe('');

    // Unzoom with keyboard still open, then close keyboard via visualViewport resize (without blur) to prove listener closes it and scrollTop does not jump away.
    await page.evaluate(() => {
      window.__vvScaleVal = 1;
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(true);

    await page.evaluate(() => {
      window.__vvHeightVal = 844;
      window.__vvOffsetTopVal = 0;
      window.visualViewport.dispatchEvent(new Event('resize'));
      window.visualViewport.dispatchEvent(new Event('scroll'));
    });

    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(false);
    const restored = await readMobileThreadMetrics(page);
    expect(restored.vvh).toBe('844px');
    expect(restored.vvTop).toBe('0px');
    expect(Math.round(restored.app.height)).toBe(844);
    expect(Math.abs(restored.messages.scrollTop - nearBottomBefore.scrollTop)).toBeLessThanOrEqual(4);
  });

  test('ignores unfocused window resize, preserves baseline across rotation, handles resizes-content, and cleans up on desktop', async ({ page }) => {
    await page.goto('/');
    await page.locator('#conversation-list .convo-item').first().click();
    await expect(page.locator('#compose-input')).toBeVisible();

    // Shortening an unfocused window updates the baseline instead of falsely triggering keyboard-open on focus.
    await page.setViewportSize({ width: 390, height: 480 });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('480px');
    await page.locator('#compose-input').focus();
    await page.waitForTimeout(320);
    expect((await readMobileThreadMetrics(page)).keyboardOpen).toBe(false);

    // Reset to full mobile height unfocused, then focus and shrink to simulate interactive-widget=resizes-content.
    await page.evaluate(() => document.getElementById('compose-input').blur());
    await page.setViewportSize({ width: 390, height: 844 });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).vvh).toBe('844px');

    await page.locator('#compose-input').focus();
    await page.setViewportSize({ width: 390, height: 480 });

    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(true);
    const resized = await readMobileThreadMetrics(page);
    expect(resized.compose.bottom).toBeLessThanOrEqual(480);
    expect(resized.input.bottom).toBeLessThanOrEqual(480);
    expect(resized.header.top).toBeGreaterThanOrEqual(0);

    // Orientationchange does not wipe the portrait baseline.
    await page.evaluate(() => window.dispatchEvent(new Event('orientationchange')));
    await page.waitForTimeout(300);
    expect((await readMobileThreadMetrics(page)).keyboardOpen).toBe(true);

    // Expanding to a desktop viewport clears mobile CSS variables and keyboard-open class.
    await page.setViewportSize({ width: 1280, height: 800 });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(false);
    const desktop = await readMobileThreadMetrics(page);
    expect(desktop.vvh).toBe('');
    expect(desktop.vvTop).toBe('');
  });
});

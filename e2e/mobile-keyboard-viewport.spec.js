const { test, expect } = require('@playwright/test');

async function readMobileThreadMetrics(page) {
  return page.evaluate(() => {
    const html = document.documentElement;
    const app = document.getElementById('app').getBoundingClientRect();
    const header = document.getElementById('chat-header').getBoundingClientRect();
    const msgArea = document.getElementById('messages-area');
    const msgRect = msgArea.getBoundingClientRect();
    const compose = document.getElementById('compose-bar').getBoundingClientRect();
    const input = document.getElementById('compose-input');
    const inputRect = input.getBoundingClientRect();
    const inputStyle = window.getComputedStyle(input);
    const viewportMeta = document.querySelector('meta[name="viewport"]');
    return {
      viewportMeta: viewportMeta ? viewportMeta.getAttribute('content') : '',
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
      compose: { top: compose.top, bottom: compose.bottom, height: compose.height },
      input: {
        top: inputRect.top,
        bottom: inputRect.bottom,
        fontSize: inputStyle.fontSize,
      },
    };
  });
}

test.describe('Mobile software keyboard and visualViewport fit', () => {
  test.use({ viewport: { width: 390, height: 844 } });

  test('keeps compose box visible above overlay software keyboards (visualViewport shrink without layout resize) and preserves message scroll position', async ({ page, request }) => {
    // Seed enough messages in conv1 so #messages-area has scrollable overflow.
    const baseTs = Date.now() - 60_000;
    for (let i = 0; i < 14; i++) {
      await request.post('/_e2e/messages', {
        data: {
          conversation_id: 'conv1',
          body: `Mobile keyboard scroll anchor line ${i + 1}`,
          sender_name: 'Sarah Chen',
          sender_number: '+14155550101',
          timestamp_ms: baseTs + i * 1000,
        },
      });
    }

    await page.goto('/');
    await page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first().click();
    await expect(page.locator('#compose-input')).toBeVisible();
    await expect(page.locator('#messages-area')).toContainText('Mobile keyboard scroll anchor line 14');

    const before = await readMobileThreadMetrics(page);
    expect(before.viewportMeta).toContain('interactive-widget=resizes-content');
    expect(before.viewportMeta).toContain('viewport-fit=cover');
    expect(before.keyboardOpen).toBe(false);
    expect(before.input.fontSize).toBe('16px');
    expect(before.compose.bottom).toBeLessThanOrEqual(844);

    // Ensure #messages-area is scrolled to the bottom before focusing #compose-input.
    await page.evaluate(() => {
      const area = document.getElementById('messages-area');
      area.scrollTop = area.scrollHeight;
    });

    // Focus #compose-input and simulate an iOS/PWA overlay keyboard covering the bottom 354px
    // (window.innerHeight remains 844 while visualViewport.height shrinks to 490 with offsetTop=24).
    await page.locator('#compose-input').focus();
    await page.evaluate(() => {
      window.__origVVHeight = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'height');
      window.__origVVOffsetTop = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'offsetTop');
      window.__vvHeightVal = 490;
      window.__vvOffsetTopVal = 24;
      Object.defineProperty(VisualViewport.prototype, 'height', {
        configurable: true,
        get: () => window.__vvHeightVal,
      });
      Object.defineProperty(VisualViewport.prototype, 'offsetTop', {
        configurable: true,
        get: () => window.__vvOffsetTopVal,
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
    // Both chat header and compose input remain completely inside the visible [24, 514] viewport above the keyboard.
    expect(duringOverlayKeyboard.header.top).toBeGreaterThanOrEqual(23);
    expect(duringOverlayKeyboard.compose.bottom).toBeLessThanOrEqual(24 + 490);
    expect(duringOverlayKeyboard.input.bottom).toBeLessThanOrEqual(24 + 490);
    expect(duringOverlayKeyboard.messages.bottom).toBeLessThanOrEqual(duringOverlayKeyboard.compose.top + 1);
    // Scroll anchor keeps the bottom of the thread pinned right above the compose box.
    const distFromBottom =
      duringOverlayKeyboard.messages.scrollHeight -
      duringOverlayKeyboard.messages.scrollTop -
      duringOverlayKeyboard.messages.clientHeight;
    expect(distFromBottom).toBeLessThanOrEqual(16);

    // Dismissing the keyboard restores the full 844px mobile layout.
    await page.evaluate(() => {
      document.getElementById('compose-input').blur();
      if (window.__origVVHeight) Object.defineProperty(VisualViewport.prototype, 'height', window.__origVVHeight);
      if (window.__origVVOffsetTop) Object.defineProperty(VisualViewport.prototype, 'offsetTop', window.__origVVOffsetTop);
      window.visualViewport.dispatchEvent(new Event('resize'));
    });

    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(false);
    const restored = await readMobileThreadMetrics(page);
    expect(restored.vvh).toBe('844px');
    expect(restored.vvTop).toBe('0px');
    expect(Math.round(restored.app.height)).toBe(844);
  });

  test('adapts cleanly when interactive-widget=resizes-content shrinks both layout and visual viewport, and cleans up on desktop', async ({ page }) => {
    await page.goto('/');
    await page.locator('#conversation-list .convo-item').first().click();
    await expect(page.locator('#compose-input')).toBeVisible();

    await page.locator('#compose-input').focus();
    await page.setViewportSize({ width: 390, height: 480 });

    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(true);
    const resized = await readMobileThreadMetrics(page);
    expect(resized.compose.bottom).toBeLessThanOrEqual(480);
    expect(resized.input.bottom).toBeLessThanOrEqual(480);
    expect(resized.header.top).toBeGreaterThanOrEqual(0);

    // Expanding to a desktop viewport clears mobile CSS variables and keyboard-open class.
    await page.setViewportSize({ width: 1280, height: 800 });
    await expect.poll(async () => (await readMobileThreadMetrics(page)).keyboardOpen).toBe(false);
    const desktop = await readMobileThreadMetrics(page);
    expect(desktop.vvh).toBe('');
    expect(desktop.vvTop).toBe('');
  });
});

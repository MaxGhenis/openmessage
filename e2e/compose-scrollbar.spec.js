const { test, expect } = require('@playwright/test');

test.use({
  launchOptions: { ignoreDefaultArgs: ['--hide-scrollbars'] },
  colorScheme: 'dark',
  viewport: { width: 1280, height: 800 },
});

test('compose and draft textareas use themed scrollbars without resize loops or spurious overflow', async ({ page }) => {
  const pageErrors = [];
  page.on('pageerror', err => pageErrors.push(err.message));
  await page.addInitScript(() => {
    window.__resizeErrors = [];
    window.addEventListener('error', event => {
      window.__resizeErrors.push(event.message || String(event.error || 'error'));
    });
  });

  const draftBody = 'Draft reply line one.\nDraft reply line two that wraps cleanly when the pane narrows.';
  await page.route('**/api/drafts?*', async route => {
    const url = new URL(route.request().url());
    const convoId = url.searchParams.get('conversation_id') || 'conv1';
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([{ DraftID: 'draft-theme-1', ConversationID: convoId, Body: draftBody, CreatedAt: Date.now() }]),
    });
  });

  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

  const input = page.locator('#compose-input');
  const draftTextarea = page.locator('#messages-area textarea.draft-text');
  await expect(input).toBeVisible();
  await expect(draftTextarea).toHaveValue(draftBody);

  const readComposeState = () => page.evaluate(() => {
    const root = getComputedStyle(document.documentElement);
    const el = document.getElementById('compose-input');
    const cs = getComputedStyle(el);
    const draftEl = document.querySelector('#messages-area textarea.draft-text');
    const draftCs = draftEl ? getComputedStyle(draftEl) : null;
    const borderX = (parseFloat(cs.borderLeftWidth) || 0) + (parseFloat(cs.borderRightWidth) || 0);
    const selectors = [];
    const collectRules = (rules) => {
      for (const rule of rules) {
        if (rule.selectorText) selectors.push(rule.selectorText);
        if (rule.cssRules) collectRules(rule.cssRules);
      }
    };
    for (const sheet of document.styleSheets) {
      try {
        collectRules(sheet.cssRules);
      } catch {}
    }
    return {
      rootColorScheme: root.colorScheme,
      inputColorScheme: cs.colorScheme,
      draftColorScheme: draftCs ? draftCs.colorScheme : null,
      thumb: root.getPropertyValue('--scrollbar-thumb').trim(),
      thumbHover: root.getPropertyValue('--scrollbar-thumb-hover').trim(),
      scrollbarWidth: cs.scrollbarWidth,
      scrollbarColor: cs.scrollbarColor,
      supportsWebkitScrollbar: CSS.supports('selector(::-webkit-scrollbar)'),
      overflowY: cs.overflowY,
      scrollbarWidthPx: el.offsetWidth - el.clientWidth - borderX,
      offsetHeight: el.offsetHeight,
      scrollHeight: el.scrollHeight,
      clientHeight: el.clientHeight,
      scrollWidth: el.scrollWidth,
      clientWidth: el.clientWidth,
      draftHeight: draftEl ? draftEl.clientHeight : 0,
      draftScrollHeight: draftEl ? draftEl.scrollHeight : 0,
      hasComposeScrollbarRules:
        selectors.some(s => s.includes('.compose-input::-webkit-scrollbar-thumb')) &&
        selectors.some(s => s.includes('.compose-input::-webkit-scrollbar-track')),
      hasDraftScrollbarRules:
        selectors.some(s => s.includes('.draft-text::-webkit-scrollbar-thumb')) &&
        selectors.some(s => s.includes('.draft-text::-webkit-scrollbar-track')),
    };
  });

  // Short multi-line draft below max-height must not trigger a spurious scrollbar or 2px border-box overflow.
  await input.fill('Line 1\nLine 2\nLine 3');
  const shortDesktop = await readComposeState();
  expect(shortDesktop.overflowY).toBe('hidden');
  expect(shortDesktop.scrollbarWidthPx).toBe(0);
  expect(shortDesktop.scrollHeight).toBeLessThanOrEqual(shortDesktop.clientHeight);

  // Crossing the 160px threshold (6 <-> 7 lines) toggles the scrollbar cleanly without hysteresis.
  const sixLines = Array.from({ length: 6 }, (_, i) => `Line ${i + 1}`).join('\n');
  await input.fill(sixLines);
  const atSixLines = await readComposeState();
  expect(atSixLines.offsetHeight).toBeLessThan(160);
  expect(atSixLines.overflowY).toBe('hidden');
  expect(atSixLines.scrollbarWidthPx).toBe(0);

  await input.fill(`${sixLines}\nLine 7`);
  const atSevenLines = await readComposeState();
  expect(atSevenLines.offsetHeight).toBe(160);
  expect(atSevenLines.overflowY).toBe('auto');
  if (atSevenLines.supportsWebkitScrollbar) {
    expect(atSevenLines.scrollbarWidthPx).toBe(8);
  }

  await input.fill(sixLines);
  const backToSixLines = await readComposeState();
  expect(backToSixLines.offsetHeight).toBe(atSixLines.offsetHeight);
  expect(backToSixLines.overflowY).toBe('hidden');
  expect(backToSixLines.scrollbarWidthPx).toBe(0);

  // Long draft beyond max-height enables the themed 8px scrollbar on desktop (>560px container).
  const longMessage = Array.from({ length: 16 }, (_, i) => `Line ${i + 1}: Multi-line compose draft exceeding max-height.`).join('\n');
  await input.fill(longMessage);
  await input.focus();

  const dark = await readComposeState();
  expect(dark.rootColorScheme).toBe('dark');
  expect(dark.inputColorScheme).toBe('dark');
  expect(dark.draftColorScheme).toBe('dark');
  expect(dark.thumb).not.toBe('');
  expect(dark.thumbHover).not.toBe('');
  expect(dark.overflowY).toBe('auto');
  expect(dark.offsetHeight).toBe(160);
  expect(dark.scrollHeight).toBeGreaterThan(dark.clientHeight);
  expect(dark.scrollWidth).toBeLessThanOrEqual(dark.clientWidth + 1);
  expect(dark.draftScrollHeight).toBeLessThanOrEqual(dark.draftHeight);
  if (dark.supportsWebkitScrollbar) {
    // Chromium 121+ disables ::-webkit-scrollbar* when scrollbar-width/color are set.
    expect(dark.scrollbarWidthPx).toBe(8);
    expect(dark.scrollbarWidth).toBe('auto');
    expect(dark.scrollbarColor).toBe('auto');
    expect(dark.hasComposeScrollbarRules).toBe(true);
    expect(dark.hasDraftScrollbarRules).toBe(true);
  }

  // Light mode updates color-scheme and scrollbar tokens.
  await page.emulateMedia({ colorScheme: 'light' });
  const light = await readComposeState();
  expect(light.rootColorScheme).toBe('light');
  expect(light.inputColorScheme).toBe('light');
  expect(light.draftColorScheme).toBe('light');
  expect(light.thumb).not.toBe('');
  expect(light.thumbHover).not.toBe('');
  expect(light.thumb).not.toBe(dark.thumb);
  expect(light.thumbHover).not.toBe(dark.thumbHover);
  if (light.supportsWebkitScrollbar) {
    expect(light.scrollbarWidthPx).toBe(8);
  }

  // Narrow sidecar-width viewport and widening back update draft and compose heights without ResizeObserver errors.
  await page.setViewportSize({ width: 380, height: 700 });
  await expect.poll(async () => (await readComposeState()).draftHeight).toBeGreaterThan(dark.draftHeight);
  const narrow = await readComposeState();
  expect(narrow.offsetHeight).toBe(160);
  expect(narrow.scrollHeight).toBeGreaterThan(narrow.clientHeight);
  expect(narrow.scrollWidth).toBeLessThanOrEqual(narrow.clientWidth + 1);
  expect(narrow.draftScrollHeight).toBeLessThanOrEqual(narrow.draftHeight);

  await page.setViewportSize({ width: 1280, height: 800 });
  await expect.poll(async () => (await readComposeState()).draftHeight).toBe(dark.draftHeight);
  const widened = await readComposeState();
  expect(widened.draftScrollHeight).toBeLessThanOrEqual(widened.draftHeight);

  // Clearing the compose input resets inline overflow-y and height cleanly.
  await input.fill('');
  const cleared = await readComposeState();
  expect(cleared.scrollbarWidthPx).toBe(0);
  expect(cleared.scrollHeight).toBeLessThanOrEqual(cleared.clientHeight);

  // Let any deferred requestAnimationFrame ResizeObserver work flush before checking error logs.
  await page.waitForTimeout(100);
  expect(pageErrors).toEqual([]);
  expect(await page.evaluate(() => window.__resizeErrors)).toEqual([]);
});

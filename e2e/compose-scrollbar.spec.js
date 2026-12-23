const { test, expect } = require('@playwright/test');

test.use({
  launchOptions: { ignoreDefaultArgs: ['--hide-scrollbars'] },
  colorScheme: 'dark',
  viewport: { width: 1280, height: 800 },
});

// The window widths below were picked for a 336px sidebar.
test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem('openmessage:sidebar-width', '336'));
});

async function waitAnimationFrames(page, count = 2) {
  await page.evaluate(n => new Promise(resolve => {
    const step = remaining => (remaining <= 0 ? resolve() : requestAnimationFrame(() => step(remaining - 1)));
    step(n);
  }), count);
}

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
    const parseColor = (str) => {
      const m = String(str).match(/rgba?\(([\d.]+),\s*([\d.]+),\s*([\d.]+)(?:,\s*([\d.]+))?\)/);
      return m ? [Number(m[1]), Number(m[2]), Number(m[3]), m[4] !== undefined ? Number(m[4]) : 1] : null;
    };
    const contrastOverSurface = (fgStr, bgStr) => {
      const fg = parseColor(fgStr);
      const bg = parseColor(bgStr);
      if (!fg || !bg) return 0;
      const a = fg[3];
      const blended = [fg[0] * a + bg[0] * (1 - a), fg[1] * a + bg[1] * (1 - a), fg[2] * a + bg[2] * (1 - a)];
      const lum = ([r, g, b]) => {
        const c = [r, g, b].map(v => {
          const n = v / 255;
          return n <= 0.03928 ? n / 12.92 : Math.pow((n + 0.055) / 1.055, 2.4);
        });
        return 0.2126 * c[0] + 0.7152 * c[1] + 0.0722 * c[2];
      };
      const l1 = lum(blended);
      const l2 = lum(bg);
      return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
    };
    const emojiPanel = document.getElementById('compose-emoji-panel');
    const emojiGrid = document.getElementById('compose-emoji-grid');
    const emojiPanelCs = emojiPanel ? getComputedStyle(emojiPanel) : null;
    const emojiGridCs = emojiGrid ? getComputedStyle(emojiGrid) : null;
    const emojiBorderX = emojiGridCs ? (parseFloat(emojiGridCs.borderLeftWidth) || 0) + (parseFloat(emojiGridCs.borderRightWidth) || 0) : 0;
    const thumb = root.getPropertyValue('--scrollbar-thumb').trim();
    const thumbHover = root.getPropertyValue('--scrollbar-thumb-hover').trim();
    const composeBarBg = getComputedStyle(document.getElementById('compose-bar')).backgroundColor;
    const parsedInputBg = parseColor(cs.backgroundColor);
    const surfaceBg = parsedInputBg && parsedInputBg[3] > 0 ? cs.backgroundColor : composeBarBg;
    const emojiPanelBg = emojiPanelCs ? emojiPanelCs.backgroundColor : null;
    return {
      rootColorScheme: root.colorScheme,
      inputColorScheme: cs.colorScheme,
      draftColorScheme: draftCs ? draftCs.colorScheme : null,
      emojiColorScheme: emojiGridCs ? emojiGridCs.colorScheme : null,
      thumb,
      thumbHover,
      thumbContrast: contrastOverSurface(thumb, surfaceBg),
      thumbHoverContrast: contrastOverSurface(thumbHover, surfaceBg),
      emojiThumbContrast: emojiPanelBg ? contrastOverSurface(thumb, emojiPanelBg) : 0,
      scrollbarWidth: cs.scrollbarWidth,
      scrollbarColor: cs.scrollbarColor,
      emojiScrollbarWidth: emojiGridCs ? emojiGridCs.scrollbarWidth : null,
      emojiScrollbarColor: emojiGridCs ? emojiGridCs.scrollbarColor : null,
      emojiScrollbarWidthPx: emojiGrid ? emojiGrid.offsetWidth - emojiGrid.clientWidth - emojiBorderX : 0,
      emojiScrollHeight: emojiGrid ? emojiGrid.scrollHeight : 0,
      emojiClientHeight: emojiGrid ? emojiGrid.clientHeight : 0,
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
      hasEmojiScrollbarRules:
        selectors.some(s => s.includes('.emoji-full-panel .emoji-grid::-webkit-scrollbar-thumb')) &&
        selectors.some(s => s.includes('.emoji-full-panel .emoji-grid::-webkit-scrollbar-track')),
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
  expect(dark.thumbContrast).toBeGreaterThanOrEqual(3);
  expect(dark.thumbHoverContrast).toBeGreaterThanOrEqual(3);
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

  // Open the emoji picker and verify its scrolling grid shares the themed scrollbar in dark and light modes.
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-panel.show')).toBeVisible();
  const darkEmoji = await readComposeState();
  expect(darkEmoji.emojiColorScheme).toBe('dark');
  expect(darkEmoji.emojiScrollHeight).toBeGreaterThan(darkEmoji.emojiClientHeight);
  expect(darkEmoji.emojiThumbContrast).toBeGreaterThanOrEqual(3);
  if (darkEmoji.supportsWebkitScrollbar) {
    expect(darkEmoji.emojiScrollbarWidthPx).toBe(8);
    expect(darkEmoji.emojiScrollbarWidth).toBe('auto');
    expect(darkEmoji.emojiScrollbarColor).toBe('auto');
    expect(darkEmoji.hasEmojiScrollbarRules).toBe(true);
  }

  // Light mode updates color-scheme and scrollbar tokens (both focused #compose-input and #compose-emoji-panel).
  await page.emulateMedia({ colorScheme: 'light' });
  const lightEmoji = await readComposeState();
  expect(lightEmoji.emojiColorScheme).toBe('light');
  expect(lightEmoji.emojiThumbContrast).toBeGreaterThanOrEqual(3);
  if (lightEmoji.supportsWebkitScrollbar) {
    expect(lightEmoji.emojiScrollbarWidthPx).toBe(8);
  }
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-panel')).toBeHidden();
  await input.focus();
  const light = await readComposeState();
  expect(light.rootColorScheme).toBe('light');
  expect(light.inputColorScheme).toBe('light');
  expect(light.draftColorScheme).toBe('light');
  expect(light.thumb).not.toBe('');
  expect(light.thumbHover).not.toBe('');
  expect(light.thumbContrast).toBeGreaterThanOrEqual(3);
  expect(light.thumbHoverContrast).toBeGreaterThanOrEqual(3);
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

test('messages-area observer preserves scrollTop, catches scrollbar width changes, and re-measures after fonts.ready', async ({ page }) => {
  await page.addInitScript(() => {
    window.__resolveTestFonts = null;
    const ready = new Promise(resolve => {
      window.__resolveTestFonts = resolve;
    });
    Object.defineProperty(document, 'fonts', {
      configurable: true,
      value: { ready },
    });
  });

  const longDraft = Array.from({ length: 28 }, (_, i) => `Draft paragraph ${i + 1}: wrapping text to test scroll preservation across resize.`).join('\n');
  await page.route('**/api/drafts?*', async route => {
    const url = new URL(route.request().url());
    const convoId = url.searchParams.get('conversation_id') || 'conv1';
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([{ DraftID: 'draft-scroll-1', ConversationID: convoId, Body: longDraft, CreatedAt: Date.now() }]),
    });
  });

  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

  const input = page.locator('#compose-input');
  const draftTextarea = page.locator('#messages-area textarea.draft-text');
  await expect(draftTextarea).toHaveValue(longDraft);

  // Wait for initial renderThread bottom-scroll, its queued rAF scroll frames,
  // and its 180ms holdThreadBottomFollow settle window before sending real wheel
  // input so user scroll intent disables bottom-follow deterministically.
  await expect.poll(async () => page.evaluate(() => {
    const area = document.getElementById('messages-area');
    return Math.max(0, area.scrollHeight - area.clientHeight - area.scrollTop);
  })).toBeLessThanOrEqual(2);
  await page.evaluate(() => new Promise(resolve => {
    requestAnimationFrame(() => requestAnimationFrame(() => requestAnimationFrame(resolve)));
  }));
  await page.waitForTimeout(260);

  // Scroll partway up inside #messages-area via real wheel input so bottom-follow turns off,
  // then resize and verify scrollTop stays within a two-sided tolerance (neither jumped to bottom nor clamped).
  const initialDraftHeight = await draftTextarea.evaluate(el => el.clientHeight);
  const areaBox = await page.locator('#messages-area').boundingBox();
  await page.mouse.move(areaBox.x + areaBox.width / 2, areaBox.y + areaBox.height / 2);
  await page.mouse.wheel(0, -180);
  await expect.poll(async () => page.evaluate(() => {
    const area = document.getElementById('messages-area');
    return (area.scrollHeight - area.clientHeight) - area.scrollTop;
  })).toBeGreaterThanOrEqual(80);
  await page.waitForTimeout(50);
  const beforeResize = await page.evaluate(() => {
    const area = document.getElementById('messages-area');
    return {
      scrollTop: area.scrollTop,
      maxScroll: area.scrollHeight - area.clientHeight,
    };
  });
  expect(beforeResize.scrollTop).toBeGreaterThan(0);
  expect(beforeResize.scrollTop).toBeLessThan(beforeResize.maxScroll - 40);

  await page.setViewportSize({ width: 920, height: 800 });
  await expect.poll(() => draftTextarea.evaluate(el => el.clientHeight)).toBeGreaterThan(initialDraftHeight);
  const afterNarrow = await page.evaluate(() => {
    const area = document.getElementById('messages-area');
    return {
      scrollTop: area.scrollTop,
      maxScroll: area.scrollHeight - area.clientHeight,
    };
  });
  expect(afterNarrow.scrollTop).toBeGreaterThanOrEqual(beforeResize.scrollTop - 2);
  expect(afterNarrow.scrollTop).toBeLessThanOrEqual(beforeResize.scrollTop + 2);
  expect(afterNarrow.scrollTop).toBeLessThan(afterNarrow.maxScroll - 40);

  // Resizing near the bottom of a thread with a tall draft must neither clamp scrollTop
  // during textarea collapse nor write scrollTop redundantly (which cancels smooth scrollIntoView).
  await page.evaluate(() => {
    const area = document.getElementById('messages-area');
    const desc = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollTop');
    area.scrollTop = Math.max(0, area.scrollHeight - area.clientHeight - 100);
    area.dispatchEvent(new Event('scroll'));
    window.__areaScrollTopWrites = 0;
    Object.defineProperty(area, 'scrollTop', {
      configurable: true,
      get() { return desc.get.call(this); },
      set(v) {
        window.__areaScrollTopWrites += 1;
        return desc.set.call(this, v);
      },
    });
  });
  const narrowDraftHeight = await draftTextarea.evaluate(el => el.clientHeight);
  await page.setViewportSize({ width: 800, height: 800 });
  await expect.poll(() => draftTextarea.evaluate(el => el.clientHeight)).toBeGreaterThan(narrowDraftHeight);
  await page.setViewportSize({ width: 1400, height: 800 });
  await expect.poll(() => draftTextarea.evaluate(el => el.clientHeight)).toBeLessThan(narrowDraftHeight - 100);
  const scrollTopWrites = await page.evaluate(() => {
    const area = document.getElementById('messages-area');
    delete area.scrollTop;
    return window.__areaScrollTopWrites;
  });
  expect(scrollTopWrites).toBe(0);

  // Verify content-box observer reacts when #messages-area loses its 4px vertical scrollbar without outer box change,
  // and that a long draft sole-causing #messages-area overflow keeps its 4px scrollbar width during measurement.
  const scrollbarProbe = await page.evaluate(() => {
    const area = document.getElementById('messages-area');
    const draft = area.querySelector('textarea.draft-text');
    draft.value = 'Single line draft';
    draft.style.height = '123px';
    const beforeOffsetW = area.offsetWidth;
    const beforeAreaScrollbar = area.offsetWidth - area.clientWidth;

    const msgs = Array.from(area.children).filter(el => !el.classList.contains('draft-banner'));
    msgs.forEach(el => { el.style.display = 'none'; });
    const afterOffsetW = area.offsetWidth;
    const afterAreaScrollbar = area.offsetWidth - area.clientWidth;
    return {
      beforeOffsetW,
      afterOffsetW,
      beforeAreaScrollbar,
      afterAreaScrollbar,
    };
  });
  expect(scrollbarProbe.beforeAreaScrollbar).toBe(4);
  expect(scrollbarProbe.afterAreaScrollbar).toBe(0);
  expect(scrollbarProbe.afterOffsetW).toBe(scrollbarProbe.beforeOffsetW);
  await expect.poll(() => draftTextarea.evaluate(el => el.style.height)).toBe('42px');

  // Re-expanding a wrap-sensitive draft that alone triggers #messages-area's 4px scrollbar must fit in a single
  // input pass (without needing a second pass or losing the 4px scrollbar during measurement).
  const wrapSensitiveOverflow = await page.evaluate(() => {
    const area = document.getElementById('messages-area');
    const draft = area.querySelector('textarea.draft-text');
    // Seed enough lines so #messages-area already overflows solely from the draft, then type a wrap-boundary line.
    const fillerLines = Array.from({ length: 34 }, (_, i) => `Filler line ${i + 1}`).join('\n');
    draft.value = `i\n${fillerLines}`;
    draft.dispatchEvent(new Event('input', { bubbles: true }));
    const areaScrollbarBefore = area.offsetWidth - area.clientWidth;
    const singleLineClientHeight = draft.clientHeight;

    let probeLine = 'i';
    let sawLineWrap = false;
    let postWrapSteps = 0;
    while (probeLine.length < 600) {
      const next = probeLine + 'i';
      draft.value = `${next}\n${fillerLines}`;
      draft.dispatchEvent(new Event('input', { bubbles: true }));
      if (draft.scrollHeight > draft.clientHeight) break;
      if (draft.clientHeight > singleLineClientHeight) {
        sawLineWrap = true;
        postWrapSteps += 1;
        if (postWrapSteps >= 5) break;
      }
      probeLine = next;
    }
    return {
      areaScrollbarBefore,
      areaScrollbarAfter: area.offsetWidth - area.clientWidth,
      sawLineWrap,
      draftScrollHeight: draft.scrollHeight,
      draftClientHeight: draft.clientHeight,
    };
  });
  expect(wrapSensitiveOverflow.areaScrollbarBefore).toBe(4);
  expect(wrapSensitiveOverflow.areaScrollbarAfter).toBe(4);
  expect(wrapSensitiveOverflow.draftScrollHeight).toBeLessThanOrEqual(wrapSensitiveOverflow.draftClientHeight);
  expect(wrapSensitiveOverflow.sawLineWrap).toBe(true);

  // Simulate webfont load widening #compose-input glyphs after initial autoResize: document.fonts.ready re-measures and enables scrolling.
  await page.setViewportSize({ width: 920, height: 800 });
  await waitAnimationFrames(page, 2);
  await input.fill('Line 1\nLine 2\nLine 3\nLine 4\nLine 5\nLine 6 with enough words to wrap when metrics widen.');
  const beforeFont = await input.evaluate(el => ({
    height: el.offsetHeight,
    overflowY: getComputedStyle(el).overflowY,
    scrollHeight: el.scrollHeight,
    clientHeight: el.clientHeight,
  }));
  expect(beforeFont.height).toBeLessThan(160);
  expect(beforeFont.overflowY).toBe('hidden');

  await page.evaluate(async () => {
    const el = document.getElementById('compose-input');
    el.style.letterSpacing = '6px';
    window.__resolveTestFonts();
    await document.fonts.ready;
  });
  await expect.poll(() => input.evaluate(el => getComputedStyle(el).overflowY)).toBe('auto');
  const afterFont = await input.evaluate(el => ({
    height: el.offsetHeight,
    overflowY: getComputedStyle(el).overflowY,
    scrollHeight: el.scrollHeight,
    clientHeight: el.clientHeight,
  }));
  expect(afterFont.height).toBe(160);
  expect(afterFont.scrollHeight).toBeGreaterThan(afterFont.clientHeight);
});

test('chat-pane 580px breakpoint resize re-measures compose and draft even when element box width stays constant', async ({ page }) => {
  await page.route('**/api/drafts?*', async route => {
    const url = new URL(route.request().url());
    const convoId = url.searchParams.get('conversation_id') || 'conv1';
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([{ DraftID: 'draft-bp-1', ConversationID: convoId, Body: 'i', CreatedAt: Date.now() }]),
    });
  });

  await page.setViewportSize({ width: 850, height: 800 });
  await page.goto('/');
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

  const input = page.locator('#compose-input');
  const draftTextarea = page.locator('#messages-area textarea.draft-text');
  await expect(input).toBeVisible();
  await expect(draftTextarea).toBeVisible();

  // Measure the exact wide viewport width where #compose-input keeps the same border-box width
  // as at narrow desktop (850px, chat-pane <= 580px) while chat-pane crosses above 580px.
  const narrowComposeWidth = await input.evaluate(el => el.offsetWidth);
  await page.setViewportSize({ width: 1200, height: 800 });
  await expect.poll(() => page.evaluate(() => document.querySelector('.chat-pane').offsetWidth)).toBeGreaterThan(580);
  // The first measurement can come before the layout has settled, so correct it until it holds.
  let matchedWideViewport = 1200;
  await expect(async () => {
    matchedWideViewport += narrowComposeWidth - await input.evaluate(el => el.offsetWidth);
    await page.setViewportSize({ width: matchedWideViewport, height: 800 });
    await waitAnimationFrames(page, 2);
    expect(await input.evaluate(el => el.offsetWidth)).toBe(narrowComposeWidth);
  }).toPass({ timeout: 10_000 });

  // Build a compose line that stays on 1 line at 850px (padding 10px 12px) and wraps when
  // widened to matchedWideViewport (padding 12px 14px) with identical border-box width.
  await page.setViewportSize({ width: 850, height: 800 });
  await expect.poll(() => input.evaluate(el => el.offsetWidth)).toBe(narrowComposeWidth);
  await waitAnimationFrames(page, 2);
  const composeBoundary = await page.evaluate(() => {
    const el = document.getElementById('compose-input');
    el.value = 'a';
    el.dispatchEvent(new Event('input', { bubbles: true }));
    const baseHeight = el.clientHeight;
    let text = 'a';
    while (text.length < 400) {
      const next = text + 'i';
      el.value = next;
      el.dispatchEvent(new Event('input', { bubbles: true }));
      if (el.clientHeight > baseHeight) {
        el.value = text;
        el.dispatchEvent(new Event('input', { bubbles: true }));
        return { text, narrowHeight: el.clientHeight };
      }
      text = next;
    }
    throw new Error('compose input did not wrap within 400 chars');
  });

  await page.setViewportSize({ width: matchedWideViewport, height: 800 });
  await expect.poll(() => page.evaluate(() => {
    const el = document.getElementById('compose-input');
    const pane = document.querySelector('.chat-pane');
    return {
      inputWidth: el.offsetWidth,
      paneWidth: pane.offsetWidth,
      grew: el.clientHeight > 50,
      fits: el.scrollHeight <= el.clientHeight,
    };
  })).toMatchObject({
    inputWidth: narrowComposeWidth,
    grew: true,
    fits: true,
  });
  const composePaneWidth = await page.evaluate(() => document.querySelector('.chat-pane').offsetWidth);
  expect(composePaneWidth).toBeGreaterThan(580);

  // Widening chat-pane from 578px to 582px keeps #messages-area content-box width unchanged (550px)
  // while .draft-banner margins/padding grow and narrow textarea.draft-text by 12px.
  // (.app has a 1px border on each side, so viewport 580->584 maps to chat-pane 578->582.)
  await page.setViewportSize({ width: 580, height: 800 });
  await expect.poll(() => page.evaluate(() => document.querySelector('.chat-pane').offsetWidth)).toBe(578);
  await waitAnimationFrames(page, 2);
  const draftBoundary = await page.evaluate(() => {
    const area = document.getElementById('messages-area');
    const draft = area.querySelector('textarea.draft-text');
    draft.value = 'i';
    draft.dispatchEvent(new Event('input', { bubbles: true }));
    const baseHeight = draft.clientHeight;
    let text = 'i';
    while (text.length < 400) {
      const next = text + 'i';
      draft.value = next;
      draft.dispatchEvent(new Event('input', { bubbles: true }));
      if (draft.clientHeight > baseHeight) {
        draft.value = text;
        draft.dispatchEvent(new Event('input', { bubbles: true }));
        return {
          textLen: text.length,
          draftClientWidth: draft.clientWidth,
          areaContentWidth: area.clientWidth - parseFloat(getComputedStyle(area).paddingLeft) - parseFloat(getComputedStyle(area).paddingRight),
          narrowHeight: draft.clientHeight,
        };
      }
      text = next;
    }
    throw new Error('draft textarea did not wrap within 400 chars');
  });

  await page.setViewportSize({ width: 584, height: 800 });
  await expect.poll(() => page.evaluate(() => {
    const area = document.getElementById('messages-area');
    const draft = area.querySelector('textarea.draft-text');
    const pane = document.querySelector('.chat-pane');
    const cs = getComputedStyle(area);
    return {
      paneWidth: pane.offsetWidth,
      areaContentWidth: area.clientWidth - parseFloat(cs.paddingLeft) - parseFloat(cs.paddingRight),
      draftClientWidth: draft.clientWidth,
      grew: draft.clientHeight > 42,
      fits: draft.scrollHeight <= draft.clientHeight,
    };
  })).toEqual({
    paneWidth: 582,
    areaContentWidth: draftBoundary.areaContentWidth,
    draftClientWidth: draftBoundary.draftClientWidth - 12,
    grew: true,
    fits: true,
  });
});

test.describe('fractional DPR scrollTop clamping', () => {
  test.use({ deviceScaleFactor: 1.5 });

  test('autosizeMountedDrafts skips scrollTop writes within 1px of fractional clamped bottom', async ({ page }) => {
    const longDraft = Array.from({ length: 24 }, (_, i) => `Draft paragraph ${i + 1}: wrapping text to test fractional scrollTop clamping.`).join('\n');
    await page.route('**/api/drafts?*', async route => {
      const url = new URL(route.request().url());
      const convoId = url.searchParams.get('conversation_id') || 'conv1';
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([{ DraftID: 'draft-frac-1', ConversationID: convoId, Body: longDraft, CreatedAt: Date.now() }]),
      });
    });

    await page.setViewportSize({ width: 1000, height: 1000 });
    await page.goto('/');
    await page.evaluate(() => { document.documentElement.style.zoom = '1.25'; });
    await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
    await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

    const draftTextarea = page.locator('#messages-area textarea.draft-text');
    await expect(draftTextarea).toHaveValue(longDraft);

    await expect.poll(async () => page.evaluate(() => {
      const area = document.getElementById('messages-area');
      return Math.max(0, area.scrollHeight - area.clientHeight - area.scrollTop);
    })).toBeLessThanOrEqual(2);
    await page.evaluate(() => new Promise(resolve => {
      requestAnimationFrame(() => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    }));
    await page.waitForTimeout(260);

    const narrowDraftHeight = await draftTextarea.evaluate(el => el.clientHeight);
    const areaBox = await page.locator('#messages-area').boundingBox();
    await page.mouse.move(areaBox.x + areaBox.width / 2, areaBox.y + areaBox.height / 2);
    await page.mouse.wheel(0, -180);
    await expect.poll(async () => page.evaluate(() => {
      const area = document.getElementById('messages-area');
      return (area.scrollHeight - area.clientHeight) - area.scrollTop;
    })).toBeGreaterThanOrEqual(80);
    // Wait past armThreadUserScrollIntent(400ms) so clamping scrollTop to bottom does not re-enable bottom-follow.
    await page.waitForTimeout(450);

    await page.evaluate(() => {
      const area = document.getElementById('messages-area');
      const desc = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollTop');
      area.scrollTop = Math.max(0, area.scrollHeight - area.clientHeight - 100);
      area.dispatchEvent(new Event('scroll'));
      window.__fracScrollTopWrites = 0;
      Object.defineProperty(area, 'scrollTop', {
        configurable: true,
        get() { return desc.get.call(this); },
        set(v) {
          window.__fracScrollTopWrites += 1;
          return desc.set.call(this, v);
        },
      });
    });

    // Widen across multiple widths under page zoom so the draft shrinks >100px and Chrome clamps scrollTop to fractional bottoms.
    let sawFractionalClamp = false;
    for (const width of [1151, 1253, 1597]) {
      await page.setViewportSize({ width, height: 1000 });
      await expect.poll(() => draftTextarea.evaluate(el => el.clientHeight)).toBeLessThan(narrowDraftHeight);
      await waitAnimationFrames(page, 2);
      const clampGap = await page.evaluate(() => {
        const area = document.getElementById('messages-area');
        const maxScroll = Math.max(0, area.scrollHeight - area.clientHeight);
        return Math.abs(maxScroll - area.scrollTop);
      });
      if (clampGap > 0 && clampGap <= 1) {
        sawFractionalClamp = true;
      }
    }
    await expect.poll(() => draftTextarea.evaluate(el => el.clientHeight)).toBeLessThan(narrowDraftHeight - 100);
    expect(sawFractionalClamp).toBe(true);

    const scrollTopWrites = await page.evaluate(() => {
      const area = document.getElementById('messages-area');
      delete area.scrollTop;
      return window.__fracScrollTopWrites;
    });
    expect(scrollTopWrites).toBe(0);
  });
});

const { test, expect } = require('@playwright/test');

async function readTypographyMetrics(page) {
  return page.evaluate(() => {
    const cs = (el) => {
      if (!el) return null;
      const s = window.getComputedStyle(el);
      const r = el.getBoundingClientRect();
      return {
        fontSize: s.fontSize,
        lineHeight: s.lineHeight,
        fontFamily: s.fontFamily,
        width: Math.round(r.width * 100) / 100,
        height: Math.round(r.height * 100) / 100,
      };
    };

    const hasIosOnlyDynamicTypeRule = Array.from(document.styleSheets).some((sheet) => {
      let rules;
      try {
        rules = sheet.cssRules;
      } catch {
        return false;
      }
      for (const rule of rules) {
        if (rule instanceof CSSMediaRule && rule.conditionText.includes('max-width: 768px')) {
          for (const inner of rule.cssRules) {
            if (
              inner instanceof CSSSupportsRule &&
              inner.conditionText.includes('-apple-system-body') &&
              inner.conditionText.includes('-webkit-touch-callout: none')
            ) {
              return true;
            }
          }
        }
      }
      return false;
    });

    return {
      hasTextScaleMeta: !!document.querySelector('meta[name="text-scale"]'),
      hasIosOnlyDynamicTypeRule,
      html: cs(document.documentElement),
      body: cs(document.body),
      convoName: cs(document.querySelector('#conversation-list .convo-name')),
      convoPreview: cs(document.querySelector('#conversation-list .convo-preview')),
      convoTime: cs(document.querySelector('#conversation-list .convo-time')),
      receivedMsg: cs(document.querySelector('#messages-area .msg.received')),
      receivedBody: cs(document.querySelector('#messages-area .msg.received .msg-body')),
      receivedTime: cs(document.querySelector('#messages-area .msg.received .msg-time')),
      sentMsg: cs(document.querySelector('#messages-area .msg.sent')),
      sentTime: cs(document.querySelector('#messages-area .msg.sent .msg-time')),
      sentStatus: cs(document.querySelector('#messages-area .msg.sent .msg-status')),
      sender: cs(document.querySelector('#messages-area .msg-sender')),
      replyAuthor: cs(document.querySelector('#messages-area .msg-reply-preview .reply-author')),
      replyBody: cs(document.querySelector('#messages-area .msg-reply-preview .reply-body')),
      composeInput: cs(document.getElementById('compose-input')),
      searchInput: cs(document.getElementById('search-input')),
    };
  });
}

test.describe('Mobile native typography and OS root font scaling', () => {
  test('uses native-scaled typography on mobile, scales with root font-size while clamping inputs >= 16px, and preserves desktop density', async ({ page, request }) => {
    // Chromium drops the system font line, so read it from the page's source.
    const source = await (await request.get('/')).text();
    expect(source).toMatch(/@supports \(font: -apple-system-body\) and \(-webkit-touch-callout: none\) \{\s*html \{\s*font: -apple-system-body;/);

    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/');

    const sarahRow = page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first();
    await expect(sarahRow).toBeVisible();
    const convoId = await sarahRow.evaluate((el) => el.dataset.id);

    const now = Date.now() - 30_000;
    await page.route(
      (url) => /^\/api\/conversations\/[^/]+\/messages$/.test(url.pathname) && decodeURIComponent(url.pathname.split('/')[3]) === convoId,
      async (route) => {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify([
            {
              MessageID: 'typo-sent-1',
              ConversationID: convoId,
              SenderName: 'Me',
              SenderNumber: '+14155550100',
              Body: 'Outgoing message body',
              ReplyToID: 'typo-recv-1',
              TimestampMS: now + 1000,
              Status: 'OUTGOING_DELIVERED',
              IsFromMe: true,
              SourcePlatform: 'sms',
            },
            {
              MessageID: 'typo-recv-1',
              ConversationID: convoId,
              SenderName: 'Sarah Chen',
              SenderNumber: '+14155550101',
              Body: 'Incoming message body for mobile typography check',
              TimestampMS: now,
              Status: 'INCOMING_COMPLETE',
              IsFromMe: false,
              SourcePlatform: 'sms',
            },
          ]),
        });
      },
    );

    // Check conversation list typography before opening thread (while sidebar is visible on mobile).
    const listMetrics = await readTypographyMetrics(page);
    expect(listMetrics.hasTextScaleMeta).toBe(false);
    expect(listMetrics.hasIosOnlyDynamicTypeRule).toBe(true);
    expect(listMetrics.html.fontSize).toBe('16px');
    expect(listMetrics.body.fontSize).toBe('16px');
    expect(listMetrics.body.fontFamily).toContain('Public Sans');
    expect(listMetrics.convoName.fontSize).toBe('16px');
    expect(listMetrics.convoPreview.fontSize).toBe('14px');
    expect(listMetrics.convoTime.fontSize).toBe('12px');
    expect(listMetrics.searchInput.fontSize).toBe('16px');

    await sarahRow.click();
    await expect(page.locator('#messages-area .msg.received .msg-body')).toContainText('Incoming message body');
    await expect(page.locator('#messages-area .msg.sent .msg-body')).toContainText('Outgoing message body');

    const mobile = await readTypographyMetrics(page);
    expect(mobile.receivedMsg.fontSize).toBe('16px');
    expect(mobile.receivedBody.fontSize).toBe('16px');
    expect(parseFloat(mobile.receivedBody.lineHeight)).toBeCloseTo(22.4, 1);
    expect(mobile.receivedTime.fontSize).toBe('12px');
    expect(parseFloat(mobile.receivedTime.lineHeight)).toBeCloseTo(16.2, 1);
    expect(mobile.sentMsg.fontSize).toBe('16px');
    expect(mobile.sentTime.fontSize).toBe('12px');
    expect(mobile.replyAuthor.fontSize).toBe('12px');
    expect(mobile.replyBody.fontSize).toBe('13px');
    expect(mobile.composeInput.fontSize).toBe('16px');

    // Status indicator box dimensions must remain identical across send states on mobile to avoid promotion jitter.
    const statusBoxes = await page.evaluate(() => {
      const el = document.querySelector('#messages-area .msg.sent .msg-status');
      const states = ['status-sending', 'status-sent', 'status-delivered', 'status-read', 'status-failed'];
      return states.map((cls) => {
        el.className = `msg-status ${cls}`;
        const r = el.getBoundingClientRect();
        return { cls, w: r.width, h: r.height };
      });
    });
    for (const box of statusBoxes) {
      expect(box.w).toBeCloseTo(20, 1);
      expect(box.h).toBeCloseTo(16, 1);
    }

    // Simulating larger OS root font size (e.g., iOS Dynamic Type 20px) scales all rem typography and inputs proportionally.
    await page.evaluate(() => {
      document.documentElement.style.fontSize = '20px';
    });
    const scaledUp = await readTypographyMetrics(page);
    expect(scaledUp.receivedBody.fontSize).toBe('20px');
    expect(parseFloat(scaledUp.receivedBody.lineHeight)).toBeCloseTo(28, 1);
    expect(scaledUp.receivedTime.fontSize).toBe('15px');
    expect(scaledUp.sentTime.fontSize).toBe('15px');
    expect(scaledUp.replyAuthor.fontSize).toBe('15px');
    expect(scaledUp.replyBody.fontSize).toBe('16.25px');
    expect(scaledUp.composeInput.fontSize).toBe('20px');
    expect(scaledUp.searchInput.fontSize).toBe('16px');

    // The largest accessibility size stops at the largest ordinary one.
    await page.evaluate(() => {
      document.documentElement.style.fontSize = '53px';
    });
    const largest = await readTypographyMetrics(page);
    expect(largest.receivedBody.fontSize).toBe('23px');
    expect(largest.receivedTime.fontSize).toBe('17.25px');
    expect(largest.composeInput.fontSize).toBe('23px');

    // Simulating smaller OS root font size (14px) scales bubbles down while clamping inputs at 16px to prevent iOS focus zoom.
    await page.evaluate(() => {
      document.documentElement.style.fontSize = '14px';
    });
    const scaledDown = await readTypographyMetrics(page);
    expect(scaledDown.receivedBody.fontSize).toBe('14px');
    expect(scaledDown.receivedTime.fontSize).toBe('10.5px');
    expect(scaledDown.composeInput.fontSize).toBe('16px');

    await page.evaluate(() => {
      document.documentElement.style.fontSize = '';
    });

    // Desktop (> 768px) preserves its existing compact typography unchanged.
    await page.setViewportSize({ width: 1280, height: 800 });
    const desktop = await readTypographyMetrics(page);
    expect(desktop.html.fontSize).toBe('15px');
    expect(desktop.body.fontSize).toBe('15px');
    expect(desktop.convoName.fontSize).toBe('15px');
    expect(desktop.convoPreview.fontSize).toBe('13px');
    expect(desktop.convoTime.fontSize).toBe('10px');
    expect(desktop.receivedMsg.fontSize).toBe('14.5px');
    expect(parseFloat(desktop.receivedBody.lineHeight)).toBeCloseTo(22.475, 2);
    expect(desktop.receivedTime.fontSize).toBe('10px');
    expect(desktop.sentTime.fontSize).toBe('10px');
  });

  test('the largest text size leaves room for names, long sender names and a line of text', async ({ page }) => {
    await page.setViewportSize({ width: 375, height: 667 });
    await page.goto('/');
    await page.evaluate(() => { document.documentElement.style.fontSize = '53px'; });
    const row = page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first();
    await expect(row).toBeVisible();
    // Set the date and measure in one step: the list can redraw at any time.
    const measure = () => row.evaluate((el) => {
      el.querySelector('.convo-time').textContent = 'Yesterday';
      if (!el.querySelector('.convo-unread')) {
        const badge = document.createElement('div');
        badge.className = 'convo-unread';
        badge.textContent = '3';
        el.append(badge);
      }
      return { name: el.querySelector('.convo-name').clientWidth, overflow: el.scrollWidth - el.clientWidth };
    });
    const list = await measure();
    expect(list.name).toBeGreaterThan(70);
    expect(list.overflow).toBeLessThanOrEqual(0);

    // On the narrowest phones, choosing chats leaves names as much room as before.
    await page.setViewportSize({ width: 320, height: 568 });
    const narrow = await measure();
    expect(narrow.name).toBeGreaterThan(50);
    await page.locator('#select-toggle-btn').click();
    await expect(row.locator('.convo-select-box')).toBeVisible();
    const choosing = await measure();
    expect(choosing.name).toBeGreaterThanOrEqual(narrow.name - 3);
    expect(choosing.overflow).toBeLessThanOrEqual(0);
    await page.locator('#bulk-cancel-btn').click();
    await expect(row.locator('.convo-select-box')).toHaveCount(0);

    await page.setViewportSize({ width: 375, height: 667 });
    await row.click();
    const received = page.locator('#messages-area .msg.received').first();
    await expect(received).toBeVisible();
    const sender = await received.evaluate((el) => {
      const label = document.createElement('div');
      label.className = 'msg-sender';
      label.textContent = 'Averylongsinglewordnamewithoutanyspaces';
      el.prepend(label);
      return { text: label.scrollWidth, room: el.clientWidth };
    });
    expect(sender.text).toBeGreaterThan(0);
    expect(sender.text).toBeLessThanOrEqual(sender.room);

    await page.setViewportSize({ width: 568, height: 320 });
    const compose = page.locator('#compose-input');
    await compose.fill('One line');
    await expect.poll(() => compose.evaluate(el => el.scrollHeight - el.clientHeight)).toBeLessThanOrEqual(0);
  });

  test('changing the text size with a chat open resizes the message box and a draft', async ({ page }) => {
    const text = 'This is long enough to need more lines when the text gets bigger, so both boxes have to grow.';
    await page.route('**/api/drafts?*', route => route.fulfill({
      json: [{ DraftID: 'draft-text-size', ConversationID: new URL(route.request().url()).searchParams.get('conversation_id'), Body: text, CreatedAt: Date.now() }],
    }));
    await page.setViewportSize({ width: 375, height: 667 });
    await page.goto('/');
    await page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first().click();
    const compose = page.locator('#compose-input');
    const draft = page.locator('#messages-area textarea.draft-text');
    await expect(draft).toBeVisible();
    await compose.fill(text);
    const size = el => ({ height: el.clientHeight, hidden: Math.max(0, el.scrollHeight - el.clientHeight) });
    // Let the resizing that follows opening the chat and loading the fonts finish.
    await page.evaluate(async () => {
      await document.fonts.ready;
      for (let i = 0; i < 3; i++) await new Promise(requestAnimationFrame);
    });
    const before = { compose: await compose.evaluate(size), draft: await draft.evaluate(size) };
    expect([before.compose.hidden, before.draft.hidden]).toEqual([0, 0]);

    await page.evaluate(() => { document.documentElement.style.fontSize = '20px'; });
    await expect.poll(() => compose.evaluate(size).then(s => s.hidden === 0 && s.height > before.compose.height)).toBe(true);
    await expect.poll(() => draft.evaluate(size).then(s => s.hidden === 0 && s.height > before.draft.height)).toBe(true);
  });
});

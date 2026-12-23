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
  test('uses native-scaled rem typography on mobile, scales with root font-size while clamping inputs >= 16px, and preserves desktop density', async ({ page }) => {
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
});

const { test, expect } = require('@playwright/test');

const ONE_PIXEL_PNG_BASE64 =
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==';

async function openConversation(page, name) {
  await page.locator('#conversation-list .convo-name').getByText(name, { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText(name);
}

test.beforeEach(async ({ page, request }) => {
  await request.post('/_e2e/read-receipt-settings-error', { data: { fail: false } });
  // Pause during initial navigation so auto-selecting the top sidebar thread
  // never fires receipts for messages left behind by earlier tests.
  await request.post('/api/settings', { data: { send_read_receipts: false } });
  await request.post('/_e2e/account', {
    data: { platform: 'whatsapp', receiving_account: '15550000001@s.whatsapp.net' },
  });
  await request.post('/_e2e/account', {
    data: { platform: 'signal', receiving_account: '+15551234567' },
  });

  await page.goto('/');
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  await request.delete('/_e2e/read-receipts');
  await request.post('/api/settings', { data: { send_read_receipts: true } });
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
});

test('sends WhatsApp and Signal read receipts when shown, and skips Google SMS in Stage 1', async ({ page, request }) => {
  const now = Date.now();
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv1',
      body: `Google SMS check ${now}`,
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
      timestamp_ms: now,
    },
  });
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv5',
      body: `WhatsApp shown check ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now + 1,
    },
  });
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'signal:+14155550115',
      body: `Signal shown check ${now}`,
      sender_name: 'Taylor Price',
      sender_number: '+14155550115',
      timestamp_ms: now + 2,
    },
  });

  // Google SMS thread must never send an outbound receipt in Stage 1.
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#messages-area')).toContainText(`Google SMS check ${now}`);
  await page.waitForTimeout(250);
  let calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'google')).toHaveLength(0);

  // WhatsApp thread sends receipt when text is visible and focused.
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`WhatsApp shown check ${now}`);
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').length;
    })
    .toBeGreaterThan(0);

  // Signal thread sends receipt when text is visible and focused.
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#messages-area')).toContainText(`Signal shown check ${now}`);
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'signal').length;
    })
    .toBeGreaterThan(0);

  // Re-verify Google still had 0 calls.
  calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'google')).toHaveLength(0);
});

test('never sends receipts for unrendered placeholders or blank-line slice of a tall message', async ({ page, request }) => {
  const baseTS = Date.now() + 10000;

  // 1. Signal [Sticker] with no media (unrendered placeholder)
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'signal-group:4E8CCQ1ArzxJpbH53gUdo7SyJ/3d7wXnjOW/nTUdqDw=',
      body: '[Sticker]',
      sender_name: 'Devon Hart',
      sender_number: 'a1a98e48-7fa6-402e-9f62-b687098fed68',
      timestamp_ms: baseTS,
    },
  });

  await openConversation(page, 'Strategy Lab');
  await expect(page.locator('#messages-area')).toContainText('[Sticker]');
  await page.waitForTimeout(250);
  let calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'signal')).toHaveLength(0);

  // 2. WhatsApp uncaptioned [Video] (deferred), unavailable [Photo], and pending/unhydrated [Document] PDF
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv3',
      body: '[Video]',
      sender_name: 'Emily Park',
      sender_number: '+13105550107',
      timestamp_ms: baseTS + 1,
      media_mime: 'video/mp4',
    },
  });
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv3',
      body: '[Photo]',
      sender_name: 'Emily Park',
      sender_number: '+13105550107',
      timestamp_ms: baseTS + 2,
      media_mime: 'image/png',
      media_unavailable: true,
    },
  });
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv3',
      body: '[Document]',
      sender_name: 'Emily Park',
      sender_number: '+13105550107',
      timestamp_ms: baseTS + 3,
      media_mime: 'application/pdf',
    },
  });

  await openConversation(page, 'Weekend Hiking Group');
  await expect(page.locator('#messages-area')).toContainText('Load video');
  await expect(page.locator('#messages-area')).toContainText('PDF preview unavailable');
  await page.waitForTimeout(250);
  calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'whatsapp')).toHaveLength(0);

  // 3. WhatsApp [Photo] with actual rendered PNG earns a receipt once loaded.
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv3',
      body: '[Photo]',
      sender_name: 'Emily Park',
      sender_number: '+13105550107',
      timestamp_ms: baseTS + 4,
      media_mime: 'image/png',
      media_base64: ONE_PIXEL_PNG_BASE64,
    },
  });
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').length;
    })
    .toBe(1);

  // Opening fullscreen image blocks receipts for new incoming messages until fullscreen closes.
  await request.delete('/_e2e/read-receipts');
  await page.locator('#messages-area .msg-media img').last().click();
  await expect(page.locator('.msg-image-fullscreen')).toBeVisible();
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv3',
      body: `Behind fullscreen ${baseTS}`,
      sender_name: 'Emily Park',
      sender_number: '+13105550107',
      timestamp_ms: baseTS + 5,
    },
  });
  await expect(page.locator('#messages-area')).toContainText(`Behind fullscreen ${baseTS}`);
  await page.waitForTimeout(250);
  calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'whatsapp')).toHaveLength(0);

  await page.keyboard.press('Escape');
  await expect(page.locator('.msg-image-fullscreen')).toHaveCount(0);
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').length;
    })
    .toBe(1);

  await request.delete('/_e2e/read-receipts');

  // 4. Tall WhatsApp message with 80 blank lines between top and bottom text.
  // Scroll so ONLY the blank middle slice is in the viewport -> 0 receipts!
  // Then scroll down so the bottom text enters the viewport -> 1 receipt!
  const blankMiddle = '\n'.repeat(80);
  const tallBody = `TALL-TOP-${baseTS}${blankMiddle}TALL-BOTTOM-${baseTS}`;
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv5',
      body: tallBody,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: baseTS + 4,
    },
  });
  // Add an already-sent-from-me filler below so we can position the tall message cleanly.
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv5',
      body: `FILLER-${baseTS}`,
      is_from_me: true,
      timestamp_ms: baseTS + 5,
    },
  });

  // Open while paused so initial stick-to-bottom doesn't immediately see bottom text,
  // scroll into the blank-line middle, then re-enable and verify 0 receipts!
  await request.post('/api/settings', { data: { send_read_receipts: false } });
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`TALL-BOTTOM-${baseTS}`);

  // Position #messages-area so the viewport sits strictly inside the blank lines of tallBody.
  const blankPositioned = await page.locator('#messages-area').evaluate((container, marker) => {
    const msgs = Array.from(container.querySelectorAll('.msg'));
    const tall = msgs.find(m => m.textContent && m.textContent.includes(marker));
    if (!tall) return false;
    const bodyEl = tall.querySelector('.msg-body');
    if (!bodyEl) return false;
    const walker = document.createTreeWalker(bodyEl, NodeFilter.SHOW_TEXT);
    let firstNode = null;
    let lastNode = null;
    let cur;
    while ((cur = walker.nextNode())) {
      if (!/\S/.test(cur.nodeValue || '')) continue;
      if (!firstNode) firstNode = cur;
      lastNode = cur;
    }
    if (!firstNode || !lastNode || firstNode === lastNode) return false;
    const topRange = document.createRange();
    topRange.selectNodeContents(firstNode);
    const bottomRange = document.createRange();
    bottomRange.selectNodeContents(lastNode);
    const topRect = topRange.getBoundingClientRect();
    const cRect = container.getBoundingClientRect();
    // Place top text above cRect.top and bottom text below cRect.bottom.
    container.scrollTop += (topRect.bottom - cRect.top) + 40;
    const newTop = topRange.getBoundingClientRect();
    const newBottom = bottomRange.getBoundingClientRect();
    return newTop.bottom < cRect.top && newBottom.top > cRect.bottom;
  }, `TALL-TOP-${baseTS}`);
  expect(blankPositioned).toBe(true);

  await request.post('/api/settings', { data: { send_read_receipts: true } });
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  // Trigger a tiny scroll within the blank region.
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop += 5; });
  await page.waitForTimeout(250);
  calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'whatsapp')).toHaveLength(0);

  // Now scroll down so TALL-BOTTOM enters the viewport -> receipt must fire.
  await page.locator('#messages-area').evaluate((el) => {
    el.scrollTop = el.scrollHeight;
  });
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').length;
    })
    .toBe(1);
});

test('receipt bookkeeping does not bump data_version or snap a slightly scrolled-up thread to the bottom', async ({ page, request }) => {
  const baseTS = Date.now() + 20000;
  // Seed enough messages in conv5 (Lisa Rodriguez) so the thread scrolls.
  for (let i = 0; i < 16; i++) {
    await request.post('/_e2e/messages', {
      data: {
        conversation_id: 'conv5',
        body: `Scroll stability line ${i} (${baseTS})`,
        sender_name: 'Lisa Rodriguez',
        sender_number: '+12025550109',
        timestamp_ms: baseTS + i,
      },
    });
  }

  // Open while paused, scroll 24px above bottom (inside 72px threshold!), then enable receipts & scroll 2px.
  await request.post('/api/settings', { data: { send_read_receipts: false } });
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`Scroll stability line 15 (${baseTS})`);

  await page.locator('#messages-area').evaluate((el) => {
    el.scrollTop = Math.max(0, el.scrollHeight - el.clientHeight - 24);
  });
  const scrollBefore = await page.locator('#messages-area').evaluate(el => el.scrollTop);
  const distBefore = await page.locator('#messages-area').evaluate(el => el.scrollHeight - el.scrollTop - el.clientHeight);
  expect(distBefore).toBeGreaterThanOrEqual(20);

  const versionsBefore = await (await request.get('/_e2e/data-versions')).json();

  await request.post('/api/settings', { data: { send_read_receipts: true } });
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  // Trigger scroll event to run receipt bookkeeping while still scrolled up 24px.
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop -= 2; });

  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').length;
    })
    .toBeGreaterThan(0);

  // Wait past PrimaryNotifier's 5s fallback interval to prove data_version stayed flat and no snap occurred.
  await page.waitForTimeout(5500);
  const versionsAfter = await (await request.get('/_e2e/data-versions')).json();
  expect(versionsAfter).toEqual(versionsBefore);

  const scrollAfter = await page.locator('#messages-area').evaluate(el => el.scrollTop);
  expect(Math.abs(scrollAfter - (scrollBefore - 2))).toBeLessThanOrEqual(2);
});

test('never sends receipts from a newly re-paired account for retained old-account messages', async ({ page, request }) => {
  const baseTS = Date.now() + 30000;
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv5',
      body: `Retained old WA account msg ${baseTS}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: baseTS,
      receiving_account: '15550000001@s.whatsapp.net',
    },
  });

  // Unpair and re-pair WhatsApp with a second account before viewing conv5.
  await request.post('/_e2e/account', {
    data: { platform: 'whatsapp', receiving_account: '15550009999@s.whatsapp.net' },
  });

  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`Retained old WA account msg ${baseTS}`);
  await page.waitForTimeout(250);
  let calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'whatsapp')).toHaveLength(0);

  // A new message received by the second account IS acknowledged.
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv5',
      body: `New WA account msg ${baseTS}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: baseTS + 1,
      receiving_account: '15550009999@s.whatsapp.net',
    },
  });
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').length;
    })
    .toBe(1);
});

test('durable cross-tab opt-out syncs immediately and fails closed on persistence failure', async ({ context, page, request }) => {
  const baseTS = Date.now() + 40000;
  const pageB = await context.newPage();
  await pageB.goto(page.url());
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');

  // Turn off in Tab A -> Tab B syncs immediately via SSE/BroadcastChannel.
  await page.bringToFront();
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  // Reloading Tab A preserves opt-out.
  await page.reload();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  // Viewing a message in Tab B while opted out sends 0 receipts.
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv5',
      body: `Paused opt-out msg ${baseTS}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: baseTS,
    },
  });
  await pageB.bringToFront();
  await openConversation(pageB, 'Lisa Rodriguez');
  await expect(pageB.locator('#messages-area')).toContainText(`Paused opt-out msg ${baseTS}`);
  await pageB.waitForTimeout(250);
  let calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'whatsapp')).toHaveLength(0);

  // Re-enable, then simulate persistence failure when attempting to opt out.
  await page.bringToFront();
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');

  await request.post('/_e2e/read-receipt-settings-error', { data: { fail: true } });
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(page.locator('#thread-feedback')).toContainText('Failed to save read-receipt opt-out');

  // Must fail closed after reload AND in Tab B!
  await page.reload();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'signal:+14155550115',
      body: `Fail-closed signal msg ${baseTS}`,
      sender_name: 'Taylor Price',
      sender_number: '+14155550115',
      timestamp_ms: baseTS + 1,
    },
  });
  await page.bringToFront();
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#messages-area')).toContainText(`Fail-closed signal msg ${baseTS}`);
  await page.waitForTimeout(250);
  calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls).toHaveLength(0);

  // Clicking #read-receipts-btn to re-enable while focused on an unread thread
  // must dispatch receipts without requiring a manual scroll.
  await request.post('/_e2e/read-receipt-settings-error', { data: { fail: false } });
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'signal').length;
    })
    .toBeGreaterThan(0);

  await pageB.close();
});

const { test, expect } = require('@playwright/test');

const ONE_PIXEL_PNG_BASE64 =
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==';

async function openConversation(page, name) {
  await page.locator('#conversation-list .convo-name').getByText(name, { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText(name);
}

async function captureReadReceiptRequests(page) {
  const captured = [];
  await page.route('**/api/read-receipts', async (route) => {
    const req = route.request();
    if (req.method() === 'POST') {
      try {
        captured.push(req.postDataJSON());
      } catch {
        captured.push({ raw: req.postData() });
      }
    }
    await route.continue();
  });
  return captured;
}

function askedMessageIDs(captured) {
  return captured.flatMap(req => (req.messages || []).map(m => m.message_id));
}

function askedSourceIDs(captured) {
  return captured.flatMap(req => (req.messages || []).map(m => m.source_id));
}

async function setLocalReadReceipts(page, enabled) {
  const res = await page.request.post('/api/settings', {
    data: { read_receipts: { global_default: enabled } },
  });
  expect(res.ok()).toBe(true);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', enabled ? 'true' : 'false');
}

async function postSyntheticMessage(request, data) {
  const res = await request.post('/_e2e/messages', { data });
  expect(res.ok()).toBe(true);
  return res.json();
}

test.beforeEach(async ({ page, request }) => {
  await request.post('/_e2e/account', {
    data: { platform: 'whatsapp', receiving_account: '15550000001@s.whatsapp.net' },
  });
  await request.post('/_e2e/account', {
    data: { platform: 'signal', receiving_account: '+15551234567' },
  });

  const resetRes = await request.post('/api/settings', {
    data: { read_receipts: { global_default: false } },
  });
  expect(resetRes.ok()).toBe(true);
  const statusLoaded = page.waitForResponse(res => res.url().endsWith('/api/status') && res.ok());
  await page.goto('/');
  await statusLoaded;
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await request.delete('/_e2e/read-receipts');
});

// Every test file shares one server, so leave the setting off for the next.
test.afterEach(async ({ request }) => {
  const statusRes = await request.get('/api/status');
  if (statusRes.ok()) {
    const status = await statusRes.json();
    const overrides = (status && status.read_receipts && status.read_receipts.overrides) || {};
    for (const convoId of Object.keys(overrides)) {
      await request.post('/api/settings', { data: { read_receipts: { conversation_id: convoId, mode: 'default' } } });
    }
  }
  const res = await request.post('/api/settings', { data: { read_receipts: { global_default: false } } });
  expect(res.ok()).toBe(true);
});

test('defaults off, sends WhatsApp and Signal text/caption receipts with exact IDs, and skips Google SMS and history sync', async ({ page, request }) => {
  const captured = await captureReadReceiptRequests(page);
  const now = Date.now();

  const googleMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv1',
    body: `Google SMS check ${now}`,
    sender_name: 'Sarah Chen',
    sender_number: '+14155550105',
    timestamp_ms: now,
  });
  const waMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `WhatsApp shown check ${now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: now + 1,
  });
  const waCaptionMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `WhatsApp caption ${now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: now + 2,
    media_mime: 'image/png',
    media_base64: ONE_PIXEL_PNG_BASE64,
  });
  const waHistoryMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `WhatsApp history sync ${now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: now + 3,
    history_sync: true,
  });
  const sigMsg = await postSyntheticMessage(request, {
    conversation_id: 'signal:+14155550115',
    body: `Signal shown check ${now}`,
    sender_name: 'Taylor Price',
    sender_number: '+14155550115',
    timestamp_ms: now + 4,
  });

  // Switch is off by default: viewing WhatsApp makes 0 /api/read-receipts requests.
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`WhatsApp shown check ${now}`);
  await page.waitForTimeout(250);
  expect(captured).toHaveLength(0);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  // Enable via the toolbar button: immediately asks for exact live + captioned messages,
  // and history sync receives no fake-bridge receipt.
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect
    .poll(() => askedMessageIDs(captured))
    .toEqual(expect.arrayContaining([waMsg.v2_message_id, waCaptionMsg.v2_message_id]));
  expect(askedSourceIDs(captured)).toEqual(expect.arrayContaining([waMsg.source_id, waCaptionMsg.source_id]));

  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
    })
    .toEqual(expect.arrayContaining([waMsg.source_id, waCaptionMsg.source_id]));
  const waBridgeCalls = (await (await request.get('/_e2e/read-receipts')).json()).filter(c => c.platform === 'whatsapp');
  expect(waBridgeCalls.flatMap(c => c.message_ids)).not.toContain(waHistoryMsg.source_id);

  // Google SMS thread must never even ask /api/read-receipts.
  const beforeGoogleCount = captured.length;
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#messages-area')).toContainText(`Google SMS check ${now}`);
  await page.waitForTimeout(250);
  const googleReceipts = (await (await request.get('/_e2e/read-receipts')).json()).filter(r => r.platform === 'google');
  expect(googleReceipts).toHaveLength(0);

  // Signal thread sends exact message_id + source_id.
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#messages-area')).toContainText(`Signal shown check ${now}`);
  await expect.poll(() => askedMessageIDs(captured)).toContain(sigMsg.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(sigMsg.source_id);
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'signal').flatMap(c => c.message_ids);
    })
    .toContain(sigMsg.source_id);
});

test('never asks for media-only placeholders, unfocused page, covered message, or out-of-view message', async ({ context, page, request }) => {
  const captured = await captureReadReceiptRequests(page);
  await setLocalReadReceipts(page, true);
  const baseTS = Date.now() + 10000;

  // 1. Media-only placeholders (text-only policy) -> page must never ask for those message IDs.
  const stickerMsg = await postSyntheticMessage(request, {
    conversation_id: 'signal-group:4E8CCQ1ArzxJpbH53gUdo7SyJ/3d7wXnjOW/nTUdqDw=',
    body: '[Sticker]',
    sender_name: 'Devon Hart',
    sender_number: 'a1a98e48-7fa6-402e-9f62-b687098fed68',
    timestamp_ms: baseTS,
  });
  await openConversation(page, 'Strategy Lab');
  await expect(page.locator('#messages-area')).toContainText('[Sticker]');
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(stickerMsg.v2_message_id);

  // Even a loaded [Photo] without caption, [Video], unavailable [Photo], and [Document] PDF are never asked for.
  captured.length = 0;
  const videoMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv3',
    body: '[Video]',
    sender_name: 'Emily Park',
    sender_number: '+13105550107',
    timestamp_ms: baseTS + 1,
    media_mime: 'video/mp4',
  });
  const photoMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv3',
    body: '[Photo]',
    sender_name: 'Emily Park',
    sender_number: '+13105550107',
    timestamp_ms: baseTS + 2,
    media_mime: 'image/png',
    media_base64: ONE_PIXEL_PNG_BASE64,
  });
  const docMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv3',
    body: '[Document]',
    sender_name: 'Emily Park',
    sender_number: '+13105550107',
    timestamp_ms: baseTS + 3,
    media_mime: 'application/pdf',
  });
  await openConversation(page, 'Weekend Hiking Group');
  await expect(page.locator('#messages-area .msg-media img').last()).toBeVisible();
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(videoMsg.v2_message_id);
  expect(askedMessageIDs(captured)).not.toContain(photoMsg.v2_message_id);
  expect(askedMessageIDs(captured)).not.toContain(docMsg.v2_message_id);

  // 2. Covered message: fullscreen image blocks requests until Escape closes it.
  // Use a freshly posted photo at the bottom of conv3 so Escape's focus restoration
  // keeps the subsequent message visible in the viewport.
  const imgCountBefore = await page.locator('#messages-area .msg-media img').count();
  await postSyntheticMessage(request, {
    conversation_id: 'conv3',
    body: '[Photo]',
    sender_name: 'Emily Park',
    sender_number: '+13105550107',
    timestamp_ms: baseTS + 4,
    media_mime: 'image/png',
    media_base64: ONE_PIXEL_PNG_BASE64,
  });
  await expect(page.locator('#messages-area .msg-media img')).toHaveCount(imgCountBefore + 1);
  captured.length = 0;
  await page.locator('#messages-area .msg-media img').last().click();
  await expect(page.locator('.msg-image-fullscreen')).toBeVisible();
  const behindFullscreen = await postSyntheticMessage(request, {
    conversation_id: 'conv3',
    body: `Behind fullscreen ${baseTS}`,
    sender_name: 'Emily Park',
    sender_number: '+13105550107',
    timestamp_ms: baseTS + 5,
  });
  await expect(page.locator('#messages-area')).toContainText(`Behind fullscreen ${baseTS}`);
  await page.waitForTimeout(250);
  expect(captured).toHaveLength(0);

  await page.keyboard.press('Escape');
  await expect(page.locator('.msg-image-fullscreen')).toHaveCount(0);
  await expect.poll(() => askedMessageIDs(captured)).toContain(behindFullscreen.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(behindFullscreen.source_id);

  // 3. Covered message: open compose emoji panel covering the bottom message's text -> 0 requests until closed.
  captured.length = 0;
  await request.delete('/_e2e/read-receipts');
  await setLocalReadReceipts(page, false);
  const coveredByEmoji = await postSyntheticMessage(request, {
    conversation_id: 'conv3',
    body: `Covered by emoji ${baseTS}`,
    sender_name: 'Emily Park',
    sender_number: '+13105550107',
    timestamp_ms: baseTS + 6,
  });
  await expect(page.locator('#messages-area')).toContainText(`Covered by emoji ${baseTS}`);
  await page.waitForTimeout(250);

  await page.locator('#compose-emoji-btn').click();
  const emojiPanel = page.locator('#compose-emoji-panel.show');
  await expect(emojiPanel).toBeVisible();

  const coveredCenter = await page.evaluate((id) => {
    const bodyEl = document.querySelector(`.msg[data-msg-id="${id}"] > .msg-body`);
    if (!bodyEl) return null;
    const r = bodyEl.getBoundingClientRect();
    const x = r.left + r.width / 2;
    const y = r.top + r.height / 2;
    const topEl = document.elementFromPoint(x, y);
    return {
      isCovered: !topEl || (topEl !== bodyEl && !bodyEl.contains(topEl)),
    };
  }, coveredByEmoji.v2_message_id);
  expect(coveredCenter && coveredCenter.isCovered).toBe(true);

  await setLocalReadReceipts(page, true);
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(coveredByEmoji.v2_message_id);

  await page.keyboard.press('Escape');
  await expect(emojiPanel).toHaveCount(0);
  await expect.poll(() => askedMessageIDs(captured)).toContain(coveredByEmoji.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(coveredByEmoji.source_id);

  // 4. Page without focus: blurred page blocks requests until focus returns.
  captured.length = 0;
  await request.delete('/_e2e/read-receipts');
  await page.evaluate(() => {
    window.__origHasFocus = document.hasFocus.bind(document);
    Object.defineProperty(document, 'hasFocus', {
      configurable: true,
      value: () => false,
    });
  });

  const unfocusedMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv3',
    body: `While unfocused ${baseTS}`,
    sender_name: 'Emily Park',
    sender_number: '+13105550107',
    timestamp_ms: baseTS + 8,
  });
  await expect(page.locator('#messages-area')).toContainText(`While unfocused ${baseTS}`);
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(unfocusedMsg.v2_message_id);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  await page.evaluate(() => {
    if (window.__origHasFocus) {
      Object.defineProperty(document, 'hasFocus', {
        configurable: true,
        value: window.__origHasFocus,
      });
    } else {
      delete document.hasFocus;
    }
    window.dispatchEvent(new Event('focus'));
  });
  await expect.poll(() => askedMessageIDs(captured)).toContain(unfocusedMsg.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(unfocusedMsg.source_id);
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
    })
    .toContain(unfocusedMsg.source_id);

  // 4b. Hidden page with focus: visibilityState === 'hidden' blocks requests even when hasFocus() is true.
  captured.length = 0;
  await request.delete('/_e2e/read-receipts');
  await page.evaluate(() => {
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => 'hidden',
    });
  });

  const hiddenWithFocusMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv3',
    body: `Hidden with focus ${baseTS}`,
    sender_name: 'Emily Park',
    sender_number: '+13105550107',
    timestamp_ms: baseTS + 9,
  });
  await expect(page.locator('#messages-area')).toContainText(`Hidden with focus ${baseTS}`);
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(hiddenWithFocusMsg.v2_message_id);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  await page.evaluate(() => {
    delete document.visibilityState;
    document.dispatchEvent(new Event('visibilitychange'));
  });
  await expect.poll(() => askedMessageIDs(captured)).toContain(hiddenWithFocusMsg.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(hiddenWithFocusMsg.source_id);
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
    })
    .toContain(hiddenWithFocusMsg.source_id);

  // 5. Scrolled out of view + blank-line slice of a tall message.
  captured.length = 0;
  await request.delete('/_e2e/read-receipts');
  await setLocalReadReceipts(page, false);
  const seeded = [];
  for (let i = 0; i < 18; i++) {
    seeded.push(await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Offscreen line ${i} (${baseTS})`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: baseTS + 10 + i,
    }));
  }
  const blankMiddle = '\n'.repeat(80);
  const tallMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `TALL-TOP-${baseTS}${blankMiddle}TALL-BOTTOM-${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS + 40,
  });
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `FILLER-${baseTS}`,
    is_from_me: true,
    timestamp_ms: baseTS + 41,
  });

  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`TALL-BOTTOM-${baseTS}`);
  await page.waitForTimeout(250);
  await page.evaluate(() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r))));

  // Scroll up to the blank-line middle so TALL-BOTTOM and everything below are scrolled out of view.
  const blankPositioned = await page.locator('#messages-area').evaluate((container, marker) => {
    container.dispatchEvent(new WheelEvent('wheel', { deltaY: -100 }));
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
    container.scrollTop += (topRect.bottom - cRect.top) + 40;
    const newTop = topRange.getBoundingClientRect();
    const newBottom = bottomRange.getBoundingClientRect();
    return newTop.bottom < cRect.top && newBottom.top > cRect.bottom;
  }, `TALL-TOP-${baseTS}`);
  expect(blankPositioned).toBe(true);

  await setLocalReadReceipts(page, true);
  // While scrolled to the blank slice, tallMsg and the offscreen top messages are NOT asked for.
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop += 5; });
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(tallMsg.v2_message_id);
  expect(askedMessageIDs(captured)).not.toContain(seeded[0].v2_message_id);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  // Scroll all the way down so TALL-BOTTOM enters view -> exact tallMsg ID requested & dispatched.
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop = el.scrollHeight; });
  await expect.poll(() => askedMessageIDs(captured)).toContain(tallMsg.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(tallMsg.source_id);
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
    })
    .toContain(tallMsg.source_id);
});

test('receipt bookkeeping does not bump data_version or snap a slightly scrolled-up thread to the bottom', async ({ page, request }) => {
  const captured = await captureReadReceiptRequests(page);
  const baseTS = Date.now() + 20000;
  const seeded = [];
  for (let i = 0; i < 16; i++) {
    seeded.push(await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Scroll stability line ${i} (${baseTS})`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: baseTS + i,
    }));
  }

  // Opening a chat marks it read only if the list shows it as unread.
  const lisaRow = page.locator('#conversation-list .convo-item')
    .filter({ has: page.getByText('Lisa Rodriguez', { exact: true }) }).first();
  await expect(lisaRow.locator('.convo-unread')).toBeVisible();
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`Scroll stability line 15 (${baseTS})`);
  // Marking the chat read is a write of its own. Let it land before the versions are read.
  await expect.poll(async () => {
    const conversations = await (await request.get('/api/conversations?limit=200')).json();
    return conversations.find(conversation => conversation.Name === 'Lisa Rodriguez').UnreadCount;
  }).toBe(0);
  await page.evaluate(() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r))));

  await page.locator('#messages-area').evaluate((el) => {
    el.scrollTop = Math.max(0, el.scrollHeight - el.clientHeight - 24);
  });
  const scrollBefore = await page.locator('#messages-area').evaluate(el => el.scrollTop);
  const distBefore = await page.locator('#messages-area').evaluate(el => el.scrollHeight - el.scrollTop - el.clientHeight);
  expect(distBefore).toBeGreaterThanOrEqual(20);

  const versionsBefore = await (await request.get('/_e2e/data-versions')).json();

  await setLocalReadReceipts(page, true);
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop -= 2; });

  await expect.poll(() => askedMessageIDs(captured)).toContain(seeded[15].v2_message_id);
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
    })
    .toContain(seeded[15].source_id);

  await page.waitForTimeout(5500);
  const versionsAfter = await (await request.get('/_e2e/data-versions')).json();
  expect(versionsAfter).toEqual(versionsBefore);

  const scrollAfter = await page.locator('#messages-area').evaluate(el => el.scrollTop);
  expect(Math.abs(scrollAfter - (scrollBefore - 2))).toBeLessThanOrEqual(2);
});

test('a refresh that changes nothing asks again for a receipt that was not sent', async ({ page, request }) => {
  let asked = 0;
  await page.route('**/api/read-receipts', route => {
    asked += 1;
    return route.fulfill({ json: { status: 'ok', sent: 0, done_ids: [] } });
  });
  const body = `Receipt not sent ${Date.now()}`;
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
  });
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(body);
  await setLocalReadReceipts(page, true);
  await expect.poll(() => asked).toBeGreaterThan(0);
  // Let the checks that opening the chat started finish.
  await page.waitForTimeout(500);

  const before = asked;
  await postSyntheticMessage(request, {
    conversation_id: 'conv2',
    body: 'A message in another chat',
    sender_name: 'Marcus Johnson',
    sender_number: '+12125550106',
    timestamp_ms: 1738956601000,
  });
  await expect.poll(() => asked).toBeGreaterThan(before);
});

test('never sends receipts from a newly re-paired client for old-client messages', async ({ page, request }) => {
  await setLocalReadReceipts(page, true);
  const baseTS = Date.now() + 30000;
  const oldMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Retained old WA account msg ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS,
  });

  // Unpair and re-pair WhatsApp with a new client before viewing conv5.
  await request.post('/_e2e/account', {
    data: { platform: 'whatsapp', receiving_account: '15550009999@s.whatsapp.net' },
  });

  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`Retained old WA account msg ${baseTS}`);
  await page.waitForTimeout(250);
  let calls = await (await request.get('/_e2e/read-receipts')).json();
  expect(calls.filter(c => c.platform === 'whatsapp')).toHaveLength(0);

  // A new message received by the new client IS acknowledged with its exact source_id.
  const newMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `New WA account msg ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS + 1,
  });
  await expect
    .poll(async () => {
      const list = await (await request.get('/_e2e/read-receipts')).json();
      return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
    })
    .toEqual([newMsg.source_id]);
  expect(calls.flatMap(c => c.message_ids)).not.toContain(oldMsg.source_id);
});

test('server-persisted global switch syncs across tabs/reloads, ignores stale localStorage, and enforces off on server', async ({ context, page, request }) => {
  const baseTS = Date.now() + 40000;
  const pageB = await context.newPage();
  const capturedB = await captureReadReceiptRequests(pageB);
  const statusLoadedB = pageB.waitForResponse(res => res.url().endsWith('/api/status') && res.ok());
  await pageB.goto(page.url());
  await statusLoadedB;
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  // Enable in Tab A -> Tab B syncs immediately via SSE settings event.
  await page.bringToFront();
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');

  // Turn off in Tab A -> Tab B syncs immediately and makes 0 requests.
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  capturedB.length = 0;

  const pausedMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Paused opt-out msg ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS,
  });
  await pageB.bringToFront();
  await openConversation(pageB, 'Lisa Rodriguez');
  await expect(pageB.locator('#messages-area')).toContainText(`Paused opt-out msg ${baseTS}`);
  await pageB.waitForTimeout(250);
  expect(capturedB).toHaveLength(0);

  // Even if a client sends POST /api/read-receipts directly while paused, the server refuses to send.
  const directRes = await request.post('/api/read-receipts', {
    data: {
      conversation_id: pausedMsg.conversation_id,
      messages: [{ message_id: pausedMsg.v2_message_id, source_id: pausedMsg.source_id, timestamp_ms: baseTS }],
    },
  });
  expect(directRes.ok()).toBe(true);
  expect(await directRes.json()).toEqual({ status: 'ok', disabled: true, sent: 0, done_ids: [] });
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  // Reloading Tab A preserves server-persisted choice; switch to Sarah Chen before re-enabling
  // so conv5's earlier paused message isn't immediately dispatched on toggle.
  await page.bringToFront();
  await page.reload();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await openConversation(page, 'Sarah Chen');
  await request.delete('/_e2e/read-receipts');
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.reload();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.waitForTimeout(250);
  await request.delete('/_e2e/read-receipts');

  // Disable again, inject stale localStorage key, and fail /api/status on reload -> remains fail-closed off.
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  const capturedA = await captureReadReceiptRequests(page);
  await page.evaluate(() => {
    window.localStorage.setItem('openmessage:send-read-receipts', 'true');
  });
  await page.route('**/api/status', route => route.abort());
  await page.reload();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(await page.evaluate(() => window.localStorage.getItem('openmessage:send-read-receipts'))).toBeNull();
  await postSyntheticMessage(request, {
    conversation_id: 'signal:+14155550115',
    body: `Failed status signal msg ${baseTS}`,
    sender_name: 'Taylor Price',
    sender_number: '+14155550115',
    timestamp_ms: baseTS + 1,
  });
  await page.unroute('**/api/status');
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#messages-area')).toContainText(`Failed status signal msg ${baseTS}`);
  await page.waitForTimeout(250);
  expect(capturedA).toHaveLength(0);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  await pageB.close();
});

test('ignores a message peeking 3px into the pane until its middle half is visible', async ({ page, request }) => {
  const captured = await captureReadReceiptRequests(page);
  const baseTS = Date.now() + 50000;
  for (let i = 0; i < 18; i++) {
    await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Peek seed ${i} (${baseTS})`,
      is_from_me: true,
      timestamp_ms: baseTS + i,
    });
  }
  const peekMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `PEEK-LINE-${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS + 30,
  });

  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`PEEK-LINE-${baseTS}`);
  await page.evaluate(() => new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r))));

  // Scroll slightly up so only the top ~3px of PEEK-LINE's text rect overlaps the bottom of #messages-area.
  const peeked = await page.locator('#messages-area').evaluate((container, marker) => {
    const msgs = Array.from(container.querySelectorAll('.msg'));
    const target = msgs.find(m => m.textContent && m.textContent.includes(marker));
    if (!target) return null;
    const bodyEl = target.querySelector('.msg-body');
    if (!bodyEl) return null;
    const walker = document.createTreeWalker(bodyEl, NodeFilter.SHOW_TEXT);
    let node;
    while ((node = walker.nextNode())) {
      if (/\S/.test(node.nodeValue || '')) break;
    }
    if (!node) return null;
    const range = document.createRange();
    range.selectNodeContents(node);
    const rect = range.getClientRects()[0];
    if (!rect) return null;
    const cRect = container.getBoundingClientRect();
    container.scrollTop -= (cRect.bottom - 3) - rect.top;
    const newRect = range.getClientRects()[0];
    return {
      overlap: cRect.bottom - newRect.top,
      height: newRect.height,
    };
  }, `PEEK-LINE-${baseTS}`);
  expect(peeked).not.toBeNull();
  expect(peeked.overlap).toBeGreaterThan(1);
  expect(peeked.overlap).toBeLessThan(6);
  expect(peeked.height).toBeGreaterThanOrEqual(12);

  await setLocalReadReceipts(page, true);
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(peekMsg.v2_message_id);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  // Scroll down so the middle half of the line is inside #messages-area -> receipt is sent.
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop = el.scrollHeight; });
  await expect.poll(() => askedMessageIDs(captured)).toContain(peekMsg.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(peekMsg.source_id);
});

test('opening Platforms keeps the switch as it was set', async ({ page }) => {
  const button = page.locator('#read-receipts-btn');
  await button.click();
  await expect(button).toHaveAttribute('aria-pressed', 'true');
  await page.evaluate(() => window.openWhatsAppOverlay().catch(() => {}));
  await expect(page.locator('#wa-overlay')).toHaveClass(/show/);
  expect(await button.getAttribute('aria-pressed')).toBe('true');
});

test('a status reply from before a click does not undo it', async ({ page }) => {
  let release;
  const released = new Promise(resolve => { release = resolve; });
  let read = 0;
  let answered = 0;
  await page.route('**/api/status', async (route) => {
    const response = await route.fetch();
    read++;
    await released;
    await route.fulfill({ response });
    answered++;
  });
  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await expect.poll(() => read).toBeGreaterThan(0);

  const button = page.locator('#read-receipts-btn');
  await button.click();
  await expect(button).toHaveAttribute('aria-pressed', 'true');
  release();
  await expect.poll(() => answered === read).toBe(true);
  await page.waitForTimeout(250);
  expect(await button.getAttribute('aria-pressed')).toBe('true');
});

test('pausing aborts an in-flight read-receipt request and failed /api/settings writes keep server state', async ({ page, request }) => {
  const baseTS = Date.now() + 60000;
  const inflightMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `In-flight abort check ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS,
  });

  // 1. Hold /api/read-receipts open, enable, open conversation, then pause while the fetch is in flight.
  let releaseRoute;
  let routeSeen;
  const routeSeenPromise = new Promise(resolve => { routeSeen = resolve; });
  const routeGate = new Promise(resolve => { releaseRoute = resolve; });
  await page.route('**/api/read-receipts', async (route) => {
    if (route.request().method() === 'POST') {
      routeSeen();
      await routeGate;
    }
    await route.abort().catch(() => {});
  });

  const failedRequests = [];
  page.on('requestfailed', (req) => {
    if (req.url().includes('/api/read-receipts')) {
      failedRequests.push(req.failure()?.errorText || '');
    }
  });

  await setLocalReadReceipts(page, true);
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`In-flight abort check ${baseTS}`);
  await routeSeenPromise;

  // Pause while the POST /api/read-receipts request is still pending.
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect.poll(() => failedRequests.length).toBeGreaterThan(0);
  expect(failedRequests[0]).toContain('ERR_ABORTED');
  releaseRoute();
  await page.unroute('**/api/read-receipts');

  // 2. If POST /api/settings fails, the UI reports an error and stays aligned with server state (off).
  const captured = await captureReadReceiptRequests(page);
  await request.delete('/_e2e/read-receipts');
  await openConversation(page, 'Sarah Chen');
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'persist failed' }),
      });
      return;
    }
    await route.continue();
  });

  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(page.locator('#thread-feedback')).toHaveAttribute('data-tone', 'error');
  await page.unroute('**/api/settings');

  // 3. If /api/settings cannot reach the server at all, report that the setting is unchanged.
  await page.route('**/api/settings', async (route) => {
    await route.abort();
  });
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(page.locator('#thread-feedback')).toHaveAttribute('data-tone', 'error');
  await expect(page.locator('#thread-feedback')).toContainText('unchanged');
  await page.unroute('**/api/settings');

  const afterFailedEnableMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `After failed enable ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS + 1,
  });
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`After failed enable ${baseTS}`);
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop = Math.max(0, el.scrollTop - 10); });
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(inflightMsg.v2_message_id);
  expect(askedMessageIDs(captured)).not.toContain(afterFailedEnableMsg.v2_message_id);
  expect(captured).toHaveLength(0);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);
});

test('keeps all five 44px sidebar header buttons unclipped at 390px width and gates receipts by visualViewport', async ({ page, request }) => {
  // 1. Desktop sidebar is 390px wide with all five 44px action buttons visible: none may clip.
  const sidebarLayout = await page.evaluate(() => {
    const sidebar = document.getElementById('sidebar').getBoundingClientRect();
    const header = document.querySelector('.sidebar-header').getBoundingClientRect();
    const title = document.querySelector('.sidebar-header h1').getBoundingClientRect();
    const ids = ['contacts-btn', 'read-receipts-btn', 'notif-btn', 'theme-toggle-btn', 'new-msg-btn'];
    const buttons = ids.map((id) => {
      const el = document.getElementById(id);
      const r = el.getBoundingClientRect();
      const style = window.getComputedStyle(el);
      return {
        id,
        display: style.display,
        width: r.width,
        height: r.height,
        left: r.left,
        right: r.right,
        top: r.top,
        bottom: r.bottom,
      };
    });
    return { sidebar, header, title, buttons };
  });
  expect(Math.round(sidebarLayout.sidebar.width)).toBe(390);
  expect(sidebarLayout.header.height).toBeLessThanOrEqual(72);
  let previousRight = sidebarLayout.title.right;
  for (const btn of sidebarLayout.buttons) {
    expect(btn.display).not.toBe('none');
    expect(Math.round(btn.width)).toBe(44);
    expect(Math.round(btn.height)).toBe(44);
    expect(btn.left).toBeGreaterThanOrEqual(previousRight);
    expect(btn.left).toBeGreaterThanOrEqual(sidebarLayout.sidebar.left);
    expect(btn.right).toBeLessThanOrEqual(sidebarLayout.sidebar.right);
    expect(btn.top).toBeGreaterThanOrEqual(sidebarLayout.header.top);
    expect(btn.bottom).toBeLessThanOrEqual(sidebarLayout.header.bottom);
    previousRight = btn.right;
  }

  // 2. Pinch-zoomed visualViewport excluding the received bubble blocks receipts until panned back.
  const captured = await captureReadReceiptRequests(page);
  const baseTS = Date.now() + 70000;
  const vvMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `VisualViewport zoom check ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS,
  });

  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`VisualViewport zoom check ${baseTS}`);
  const bubble = await page.evaluate((id) => {
    const el = document.querySelector(`.msg[data-msg-id="${id}"] > .msg-body`);
    if (!el) return null;
    const r = el.getBoundingClientRect();
    return { left: r.left, right: r.right };
  }, vvMsg.v2_message_id);
  expect(bubble).not.toBeNull();

  // Simulate pinch-zoom onto the right side of the pane beyond the received bubble's right edge.
  await page.evaluate((minLeft) => {
    window.__vvOrigLeft = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'offsetLeft');
    window.__vvOrigWidth = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'width');
    window.__vvOffsetLeftVal = Math.ceil(minLeft) + 20;
    window.__vvWidthVal = 180;
    Object.defineProperty(VisualViewport.prototype, 'offsetLeft', {
      configurable: true,
      get: () => window.__vvOffsetLeftVal,
    });
    Object.defineProperty(VisualViewport.prototype, 'width', {
      configurable: true,
      get: () => window.__vvWidthVal,
    });
    window.visualViewport.dispatchEvent(new Event('resize'));
  }, bubble.right);

  await setLocalReadReceipts(page, true);
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(vvMsg.v2_message_id);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  // Panning back over the received bubble, still zoomed in, sends the receipt. Only
  // the offset changes, so a check that ignored it would still see the sidebar.
  await page.evaluate((left) => {
    window.__vvOffsetLeftVal = Math.floor(left) + 4;
    window.visualViewport.dispatchEvent(new Event('scroll'));
  }, bubble.left);
  await expect.poll(() => askedMessageIDs(captured)).toContain(vvMsg.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(vvMsg.source_id);
});

async function googleMessage(request, body, timestamp_ms, extra = {}) {
  return postSyntheticMessage(request, {
    conversation_id: 'conv6', sender_name: 'David Kim', sender_number: '+14085550108',
    body, timestamp_ms, ...extra,
  });
}

async function setGooglePhone(request, startMS, ids, pause = false) {
  const messages = ids.map((ID, i) => ({ ID, TimestampUS: (startMS + i) * 1000 }));
  messages.push({ ID: `older-${startMS}`, TimestampUS: (startMS - 1) * 1000 });
  const response = await request.post('/_e2e/google-phone', {
    data: { conversation_id: 'conv6', messages, pause },
  });
  expect(response.ok()).toBe(true);
}

async function googleReceiptIDs(request) {
  const calls = await (await request.get('/_e2e/read-receipts')).json();
  return calls.filter(c => c.platform === 'google').flatMap(c => c.message_ids);
}

test.describe('Google read receipts', () => {
  // Use conv6 (David Kim) so multi-message bursts do not push conv1's fixture
  // messages past the 100-row latest page expected by later e2e/ui.spec.js tests.
  test.beforeEach(async ({ page }) => {
    await openConversation(page, 'David Kim');
  });

for (const body of ['[Photo]', 'Image from phone', 'Video FROM PHONE', null]) {
  test(`Google waits for the phone to mark ${body || 'a missing message'} read before sending a later receipt`, async ({ page, request }) => {
    const ts = Date.now() + 2000;
    const pending = body ? await googleMessage(request, body, ts + 1) : { source_id: `phone-only-${ts}` };
    const visible = await googleMessage(request, `Following text ${ts}`, ts + 2);
    await setGooglePhone(request, ts, [`base-${ts}`, pending.source_id, visible.source_id]);
    for (const msg of body ? [pending, visible] : [visible]) {
      await expect(page.locator(`.msg[data-msg-id="${msg.v2_message_id}"] > .msg-body`)).toBeInViewport();
    }

    const receipt = page.waitForResponse(res => res.url().endsWith('/api/read-receipts')
      && askedMessageIDs([res.request().postDataJSON()]).includes(visible.v2_message_id));
    await setLocalReadReceipts(page, true);
    const response = await receipt;
    expect(askedSourceIDs([response.request().postDataJSON()])).not.toContain(pending.source_id);
    expect((await response.json()).sent).toBe(0);
    expect(await googleReceiptIDs(request)).toEqual([]);

    await setGooglePhone(request, ts + 1, [pending.source_id, visible.source_id]);
    await page.locator('#messages-area').dispatchEvent('scroll');
    await expect.poll(() => googleReceiptIDs(request)).toEqual([visible.source_id]);
  });
}

test('switching chats aborts the Google browser request while the phone still completes the receipt', async ({ page, request }) => {
  const ts = Date.now() + 2000;
  const visible = await googleMessage(request, `Google in flight ${ts}`, ts + 1);
  await setGooglePhone(request, ts, [`base-${ts}`, visible.source_id], true);
  await expect(page.locator('#messages-area')).toContainText(`Google in flight ${ts}`);
  await setLocalReadReceipts(page, true);
  await expect.poll(async () => (await (await request.get('/_e2e/google-phone')).json()).waiting).toBe(true);
  const aborted = page.waitForEvent('requestfailed', req => req.url().endsWith('/api/read-receipts')
    && askedMessageIDs([req.postDataJSON()]).includes(visible.v2_message_id));
  await openConversation(page, 'Lisa Rodriguez');
  await aborted;
  expect((await request.post('/_e2e/google-phone/resume')).ok()).toBe(true);
  await expect.poll(() => googleReceiptIDs(request)).toEqual([visible.source_id]);
});

test('Google marks a burst read up to the lowest message on show, earlier ones above it included', async ({ page, request }) => {
  await page.setViewportSize({ width: 1280, height: 600 });
  const ts = Date.now() + 2000;
  const burst = [];
  for (let i = 1; i <= 12; i++) {
    burst.push(await googleMessage(request, `Burst ${i} ${ts} ${'word '.repeat(60)}`, ts + i));
  }
  const body = msg => page.locator(`.msg[data-msg-id="${msg.v2_message_id}"] > .msg-body`);
  await expect(body(burst[11])).toBeInViewport();
  await expect(body(burst[0])).toBeAttached();
  await expect(body(burst[0])).not.toBeInViewport();
  await setGooglePhone(request, ts, [`base-${ts}`, ...burst.map(m => m.source_id)]);

  await setLocalReadReceipts(page, true);
  await expect.poll(() => googleReceiptIDs(request)).toEqual([burst[11].source_id]);
});

for (const variant of [
  { name: 'unavailable captioned picture', extra: { media_mime: 'image/jpeg', media_unavailable: true } },
  { name: 'pending v2 captioned picture', extra: { media_mime: 'image/jpeg', media_pending_remote: true } },
]) {
  test(`Google does not claim a ${variant.name} and stops later receipts`, async ({ page, request }) => {
    const ts = Date.now() + 2000;
    const captioned = await googleMessage(request, `Look at this sunset ${ts}`, ts + 1, variant.extra);
    const visible = await googleMessage(request, `After captioned photo ${ts}`, ts + 2);
    await setGooglePhone(request, ts, [`base-${ts}`, captioned.source_id, visible.source_id]);
    await expect(page.locator(`.msg[data-msg-id="${captioned.v2_message_id}"] > .msg-body`)).toBeInViewport();
    await expect(page.locator(`.msg[data-msg-id="${visible.v2_message_id}"] > .msg-body`)).toBeInViewport();

    const receipt = page.waitForResponse(res => res.url().endsWith('/api/read-receipts')
      && askedMessageIDs([res.request().postDataJSON()]).includes(visible.v2_message_id));
    await setLocalReadReceipts(page, true);
    const response = await receipt;
    expect(askedSourceIDs([response.request().postDataJSON()])).not.toContain(captioned.source_id);
    expect((await response.json()).sent).toBe(0);
    expect(await googleReceiptIDs(request)).toEqual([]);

    await setGooglePhone(request, ts + 1, [captioned.source_id, visible.source_id]);
    await page.locator('#messages-area').dispatchEvent('scroll');
    await expect.poll(() => googleReceiptIDs(request)).toEqual([visible.source_id]);
  });
}

test('Google claims a downloaded captioned picture and advances the receipt', async ({ page, request }) => {
  const ts = Date.now() + 2000;
  const captioned = await googleMessage(request, `Downloaded sunset ${ts}`, ts + 1, {
    media_mime: 'image/png',
    media_base64: ONE_PIXEL_PNG_BASE64,
  });
  await setGooglePhone(request, ts, [`base-${ts}`, captioned.source_id]);
  await expect(page.locator(`.msg[data-msg-id="${captioned.v2_message_id}"] > .msg-body`)).toBeInViewport();

  await setLocalReadReceipts(page, true);
  await expect.poll(() => googleReceiptIDs(request)).toEqual([captioned.source_id]);
});

test('Google burst rule does not claim newer messages sitting below the viewport', async ({ page, request }) => {
  await page.setViewportSize({ width: 1280, height: 600 });
  const ts = Date.now() + 2000;
  const burst = [];
  for (let i = 1; i <= 12; i++) {
    burst.push(await googleMessage(request, `EdgeBurst ${i} ${ts} ${'word '.repeat(60)}`, ts + i));
  }
  const body = msg => page.locator(`.msg[data-msg-id="${msg.v2_message_id}"] > .msg-body`);
  await expect(body(burst[11])).toBeInViewport();
  await page.locator(`.msg[data-msg-id="${burst[3].v2_message_id}"]`).evaluate(el => {
    el.scrollIntoView({ block: 'center' });
  });
  await expect(body(burst[3])).toBeInViewport();
  await expect(body(burst[11])).not.toBeInViewport();
  await setGooglePhone(request, ts, [`base-${ts}`, ...burst.map(m => m.source_id)]);

  await setLocalReadReceipts(page, true);
  await expect.poll(async () => (await googleReceiptIDs(request)).length).toBeGreaterThan(0);
  const sentIDs = await googleReceiptIDs(request);
  expect(sentIDs).not.toContain(burst[11].source_id);
  expect(sentIDs).not.toContain(burst[10].source_id);
});
});

test.describe('per-chat read-receipt overrides in contact popover', () => {
  async function loadWithoutLiveUpdates(page) {
    await page.addInitScript(() => {
      const ignoreWhilePaused = event => {
        if (window.__pauseLiveUpdates) event.stopImmediatePropagation();
      };
      window.addEventListener('online', ignoreWhilePaused);
      window.EventSource = class extends EventSource {
        constructor(...args) {
          super(...args);
          for (const type of ['open', 'error', 'status', 'settings', 'messages', 'conversations', 'drafts']) {
            this.addEventListener(type, ignoreWhilePaused);
          }
        }
      };
    });
    // Startup, stream open and the stream's first status event each fetch status.
    const startup = [];
    const trackStatus = req => {
      if (req.url().endsWith('/api/status')) startup.push(req);
    };
    page.on('request', trackStatus);
    await page.goto('/');
    await expect.poll(() => startup.length).toBeGreaterThanOrEqual(3);
    await page.evaluate(() => { window.__pauseLiveUpdates = true; });
    for (const req of startup) {
      const response = await req.response();
      expect(response.ok()).toBe(true);
      await response.finished();
    }
    page.off('request', trackStatus);
  }

  async function holdSettingsSave(page, button, expected) {
    let save;
    await page.route('**/api/settings', route => {
      if (route.request().method() !== 'POST') return route.continue();
      save = route;
    });
    await button.click();
    await expect.poll(() => save?.request().postDataJSON().read_receipts).toEqual(expected);
    return save;
  }

  test('hides control for SMS, navigates with arrows without saving, saves on Enter/Space/click, and overrides global default', async ({ page, request }) => {
    const captured = await captureReadReceiptRequests(page);
    const now = Date.now() + 100000;

    const waMsg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Per-chat WA ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    const sigMsg = await postSyntheticMessage(request, {
      conversation_id: 'signal:+14155550115',
      body: `Per-chat Signal ${now}`,
      sender_name: 'Taylor Price',
      sender_number: '+14155550115',
      timestamp_ms: now + 1,
    });

    // SMS chat (Sarah Chen) must not show the per-chat override control.
    await page.locator('#chat-header-name').click();
    const popover = page.locator('#contact-popover');
    await expect(popover).toBeVisible();
    await expect(popover.locator('.contact-popover-rr')).toHaveCount(0);
    await page.keyboard.press('Escape');

    // Global default is off; open Lisa Rodriguez and open #contact-popover.
    await openConversation(page, 'Lisa Rodriguez');
    await expect(page.locator('#messages-area')).toContainText(`Per-chat WA ${now}`);
    await page.locator('#chat-header-name').click();
    await expect(popover).toBeVisible();

    const defaultBtn = popover.locator('.rr-segmented-btn[data-rr-mode="default"]');
    const onBtn = popover.locator('.rr-segmented-btn[data-rr-mode="on"]');
    const offBtn = popover.locator('.rr-segmented-btn[data-rr-mode="off"]');
    await expect(defaultBtn).toHaveAttribute('aria-checked', 'true');

    // Arrow keys only move focus without saving or sending receipts.
    await defaultBtn.focus();
    await page.keyboard.press('ArrowRight');
    await expect(onBtn).toBeFocused();
    await expect(defaultBtn).toHaveAttribute('aria-checked', 'true');
    await expect(onBtn).toHaveAttribute('aria-checked', 'false');
    await page.keyboard.press('ArrowRight');
    await expect(offBtn).toBeFocused();
    await expect(defaultBtn).toHaveAttribute('aria-checked', 'true');
    await page.keyboard.press('ArrowLeft');
    await expect(onBtn).toBeFocused();
    await page.waitForTimeout(200);
    expect(captured).toHaveLength(0);

    // Pressing Enter saves Always on and sends the visible WhatsApp receipt.
    await page.keyboard.press('Enter');
    await expect(onBtn).toHaveAttribute('aria-checked', 'true');
    await expect
      .poll(async () => {
        const list = await (await request.get('/_e2e/read-receipts')).json();
        return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
      })
      .toContain(waMsg.source_id);

    // Turning global off while a chat is Always on notes the exception in feedback.
    await page.keyboard.press('Escape');
    await setLocalReadReceipts(page, true);
    await page.locator('#read-receipts-btn').click();
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await expect(page.locator('#thread-feedback')).toContainText('Read receipts paused, except in chats set to Always on.');

    // Reload page: Always on persists for Lisa Rodriguez, while Taylor Price remains paused.
    const statusLoaded = page.waitForResponse(res => res.url().endsWith('/api/status') && res.ok());
    await page.reload();
    await statusLoaded;
    await openConversation(page, 'Lisa Rodriguez');
    await page.locator('#chat-header-name').click();
    await expect(popover.locator('.rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'true');
    await page.keyboard.press('Escape');

    captured.length = 0;
    await openConversation(page, 'Taylor Price');
    await expect(page.locator('#messages-area')).toContainText(`Per-chat Signal ${now}`);
    await page.waitForTimeout(250);
    expect(askedMessageIDs(captured)).not.toContain(sigMsg.v2_message_id);

    // Turn global default ON, verify sigMsg sends, then set Taylor Price to Always off FIRST.
    await setLocalReadReceipts(page, true);
    await expect
      .poll(async () => {
        const list = await (await request.get('/_e2e/read-receipts')).json();
        return list.filter(c => c.platform === 'signal').flatMap(c => c.message_ids);
      })
      .toContain(sigMsg.source_id);

    await page.locator('#chat-header-name').click();
    await expect(popover).toBeVisible();
    await offBtn.focus();
    await page.keyboard.press('Space');
    await expect(offBtn).toHaveAttribute('aria-checked', 'true');
    await page.keyboard.press('Escape');

    // Now post and display a new Signal message on screen; no receipt may go out.
    captured.length = 0;
    const sigMsg2 = await postSyntheticMessage(request, {
      conversation_id: 'signal:+14155550115',
      body: `Per-chat Signal blocked ${now}`,
      sender_name: 'Taylor Price',
      sender_number: '+14155550115',
      timestamp_ms: now + 2,
    });
    await expect(page.locator('#messages-area')).toContainText(`Per-chat Signal blocked ${now}`);
    await expect(page.locator(`.msg[data-msg-id="${sigMsg2.v2_message_id}"] > .msg-body`)).toBeInViewport();
    await page.waitForTimeout(250);
    expect(askedMessageIDs(captured)).not.toContain(sigMsg2.v2_message_id);
    const sigReceipts = (await (await request.get('/_e2e/read-receipts')).json())
      .filter(c => c.platform === 'signal')
      .flatMap(c => c.message_ids);
    expect(sigReceipts).not.toContain(sigMsg2.source_id);
  });

  test('reports failure accurately, keeps selected option, resumes check on failed reset, and aborts in-flight receipt on Always off', async ({ page, request }) => {
    await setLocalReadReceipts(page, true);
    const now = Date.now() + 110000;

    const cancelMsg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `In-flight cancel ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });

    let receipt;
    let failure;
    page.on('requestfailed', req => {
      if (req === receipt?.request()) failure = req.failure()?.errorText;
    });
    await page.route('**/api/read-receipts', route => {
      const req = route.request();
      if (req.method() === 'POST' && askedMessageIDs([req.postDataJSON()]).includes(cancelMsg.v2_message_id)) {
        receipt = route;
        return;
      }
      return route.continue();
    });
    await openConversation(page, 'Lisa Rodriguez');
    await page.setViewportSize({ width: 390, height: 844 });
    await expect(page.locator('#messages-area')).toContainText(`In-flight cancel ${now}`);
    await expect.poll(() => !!receipt).toBe(true);
    await page.locator('#chat-header-name').click();
    const off = page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="off"]');
    expect(failure).toBeUndefined();

    // Neither the save reply nor its settings event may cancel the receipt for us.
    const save = await holdSettingsSave(page, off, { conversation_id: cancelMsg.conversation_id, mode: 'off' });
    await expect.poll(() => failure || '').toContain('ERR_ABORTED');
    await expect(off).toHaveAttribute('aria-disabled', 'true');
    await receipt.continue().catch(() => {});
    await save.continue();
    await expect(off).toHaveAttribute('aria-checked', 'true');
    await expect(off).toHaveAttribute('aria-disabled', 'false');
    await page.unroute('**/api/settings');
    await page.unroute('**/api/read-receipts');

    // Simulate a 500 from /api/settings when attempting Always on; verify mobile-visible error and that Always off stays selected.
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        await route.fulfill({ status: 500, contentType: 'text/plain', body: 'db write failed' });
        return;
      }
      await route.continue();
    });
    await page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]').click();
    const feedback = page.locator('#thread-feedback');
    await expect(feedback).toHaveClass(/active/);
    await expect(feedback).toHaveAttribute('data-tone', 'error');
    await expect(feedback).toContainText('db write failed');
    await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="off"]')).toHaveAttribute('aria-checked', 'true');
    await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'false');
    await page.unroute('**/api/settings');

    // Connection drop after the server saved reports that the server already reflects the setting.
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        await route.fetch();
        await route.abort();
        return;
      }
      await route.continue();
    });
    await page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]').click();
    await expect(feedback).toHaveAttribute('data-tone', 'error');
    await expect(feedback).toContainText('server already reflects');
    await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'true');
    await page.unroute('**/api/settings');

    // With global off and chat Always on, a failed reset to Default must block new messages while pending and resume checking once the reset fails.
    await page.keyboard.press('Escape');
    await setLocalReadReceipts(page, false);
    await request.delete('/_e2e/read-receipts');
    const captured = await captureReadReceiptRequests(page);
    await page.locator('#chat-header-name').click();
    let releaseReset;
    let resetStarted;
    const resetHeld = new Promise(resolve => { releaseReset = resolve; });
    const resetStartedPromise = new Promise(resolve => { resetStarted = resolve; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        resetStarted();
        await resetHeld;
        await route.fulfill({ status: 500, contentType: 'text/plain', body: 'reset failed' });
        return;
      }
      await route.continue();
    });
    await page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="default"]').click();
    await resetStartedPromise;
    const pendingMsg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Resume after failed reset ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now + 1,
    });
    await expect(page.locator('#messages-area')).toContainText(`Resume after failed reset ${now}`);
    await page.waitForTimeout(200);
    expect(askedMessageIDs(captured)).not.toContain(pendingMsg.v2_message_id);

    releaseReset();
    await expect(feedback).toContainText('reset failed');
    await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'true');
    await page.unroute('**/api/settings');
    await page.keyboard.press('Escape');
    await expect.poll(() => askedMessageIDs(captured)).toContain(pendingMsg.v2_message_id);
    await expect
      .poll(async () => {
        const list = await (await request.get('/_e2e/read-receipts')).json();
        return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
      })
      .toContain(pendingMsg.source_id);
  });

  test('a failed global pause checks the default chat opened while saving from an Always on chat', async ({ page, request }) => {
    await setLocalReadReceipts(page, true);
    await page.clock.install();
    await page.addInitScript(() => {
      // Keep layout and focus changes from starting their own checks.
      window.ResizeObserver = undefined;
      const stop = event => event.stopImmediatePropagation();
      window.addEventListener('focus', stop);
      document.addEventListener('visibilitychange', stop);
      window.visualViewport?.addEventListener('resize', stop);
      window.visualViewport?.addEventListener('scroll', stop);
    });
    await loadWithoutLiveUpdates(page);
    // Reserve space so the error cannot resize or scroll the thread.
    await page.addStyleTag({ content: '#thread-feedback { display: block; height: 48px; }' });
    const globalButton = page.locator('#read-receipts-btn');
    await expect(globalButton).toHaveAttribute('aria-pressed', 'true');
    await openConversation(page, 'Lisa Rodriguez');
    await page.locator('#chat-header-name').click();
    const on = page.locator('#contact-popover [data-rr-mode="on"]');
    await on.click();
    await expect(on).toHaveAttribute('aria-checked', 'true');
    await page.keyboard.press('Escape');

    const captured = await captureReadReceiptRequests(page);
    const save = await holdSettingsSave(page, globalButton, { global_default: false });
    const now = Date.now() + 130000;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'signal:+14155550115',
      body: `After failed global pause ${now}`,
      sender_name: 'Taylor Price',
      sender_number: '+14155550115',
      timestamp_ms: now,
    });
    await openConversation(page, 'Taylor Price');
    const body = page.locator(`.msg[data-msg-id="${msg.v2_message_id}"] > .msg-body`);
    await expect(body).toBeInViewport();
    await page.locator('#chat-header-name').click();
    await expect(page.locator('#contact-popover [data-rr-mode="default"]')).toHaveAttribute('aria-checked', 'true');
    await page.keyboard.press('Escape');

    // Drain the bottom scroll frames and the checks queued by opening the chat.
    await page.clock.pauseAt(new Date(Date.now() + 1000));
    await page.clock.runFor(200);
    await expect(body).toBeInViewport();
    const thread = page.locator('#messages-area');
    const scrollTop = await thread.evaluate(el => el.scrollTop);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);

    await save.fulfill({ status: 500, contentType: 'text/plain', body: 'pause failed' });
    await expect(page.locator('#thread-feedback')).toHaveText('pause failed');
    await expect(globalButton).toHaveAttribute('aria-pressed', 'true');
    // Run the retry timer without giving a new bottom scroll two frames.
    await page.clock.fastForward(80);
    await expect.poll(() => askedMessageIDs(captured)).toContain(msg.v2_message_id);
    expect(await thread.evaluate(el => el.scrollTop)).toBe(scrollTop);
  });

  test('hides control until settings load and suppresses new checks while global pause is pending', async ({ page, request }) => {
    const now = Date.now() + 120000;
    await openConversation(page, 'Lisa Rodriguez');
    await page.locator('#chat-header-name').click();
    const popover = page.locator('#contact-popover');
    const waConvoId = await popover.locator('.contact-popover-rr').getAttribute('data-rr-convo-id');
    expect(waConvoId).toBeTruthy();
    const setOffRes = await request.post('/api/settings', {
      data: { read_receipts: { conversation_id: waConvoId, mode: 'off' } },
    });
    expect(setOffRes.ok()).toBe(true);

    let statusRequests = 0;
    let openingPopover = false;
    let popoverStatus;
    await page.route('**/api/status', async (route) => {
      statusRequests++;
      if (openingPopover) {
        popoverStatus = route;
        return;
      }
      const res = await route.fetch();
      const json = await res.json();
      delete json.read_receipts;
      await route.fulfill({ response: res, json });
    });

    await loadWithoutLiveUpdates(page);
    await openConversation(page, 'Lisa Rodriguez');
    const startupRequests = statusRequests;
    openingPopover = true;
    await page.locator('#chat-header-name').click();
    await expect(popover).toBeVisible();
    await expect.poll(() => statusRequests).toBe(startupRequests + 1);
    await expect(popover.locator('.contact-popover-rr')).toHaveCount(0);

    await popoverStatus.continue();
    await expect(popover.locator('.contact-popover-rr')).toBeVisible();
    await expect(popover.locator('.rr-segmented-btn[data-rr-mode="off"]')).toHaveAttribute('aria-checked', 'true');
    expect(statusRequests).toBe(startupRequests + 1);
    await page.unroute('**/api/status');
    await page.evaluate(() => { window.__pauseLiveUpdates = false; });
    await page.keyboard.press('Escape');

    // Reset to Default, turn global ON, then hold global OFF in flight and ensure a new message does not send a receipt.
    const resetDefaultRes = await request.post('/api/settings', {
      data: { read_receipts: { conversation_id: waConvoId, mode: 'default' } },
    });
    expect(resetDefaultRes.ok()).toBe(true);
    await setLocalReadReceipts(page, true);
    await request.delete('/_e2e/read-receipts');

    const captured = await captureReadReceiptRequests(page);
    const pause = await holdSettingsSave(page, page.locator('#read-receipts-btn'), { global_default: false });
    const msgDuringGlobalPause = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Pending global pause ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`Pending global pause ${now}`);
    await page.waitForTimeout(200);
    expect(askedMessageIDs(captured)).not.toContain(msgDuringGlobalPause.v2_message_id);

    await pause.continue();
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await page.unroute('**/api/settings');
  });

  test('applies overrides across split Signal (ACI <-> E.164) and WhatsApp (LID <-> PN) threads and updates both from either chat', async ({ page, request }) => {
    const now = Date.now() + 130000;
    let seq = 0;
    const sigACI = '11111111-2222-3333-4444-555555555555';
    const sigACIConvo = `signal:${sigACI}`;
    const sigE164 = '+15559876544';
    const sigE164Convo = `signal:${sigE164}`;
    const waPN = '15559876543';
    const waLID = '999888777666';
    const waPNConvo = `whatsapp:${waPN}@s.whatsapp.net`;
    const waLIDConvo = `whatsapp:${waLID}@lid`;

    const setOverrideInUI = async (chatName, mode) => {
      const expectedFeedback = {
        on: 'Read receipts set to Always on for this chat.',
        off: 'Read receipts set to Always off for this chat.',
        default: 'Read receipts reset to default for this chat.',
      };
      await openConversation(page, chatName);
      await page.locator('#chat-header-name').click();
      await page.locator(`#contact-popover .rr-segmented-btn[data-rr-mode="${mode}"]`).click();
      await expect(page.locator(`#contact-popover .rr-segmented-btn[data-rr-mode="${mode}"]`)).toHaveAttribute('aria-checked', 'true');
      await expect(page.locator('#thread-feedback')).toContainText(expectedFeedback[mode]);
      await page.keyboard.press('Escape');
    };

    const expectPopoverMode = async (chatName, mode) => {
      await openConversation(page, chatName);
      await page.locator('#chat-header-name').click();
      await expect(page.locator(`#contact-popover .rr-segmented-btn[data-rr-mode="${mode}"]`)).toHaveAttribute('aria-checked', 'true');
      await page.keyboard.press('Escape');
    };

    const expectReceiptOutcome = async ({ platform, chatName, convoID, senderName, senderNumber, captured, expectSent }) => {
      seq += 1;
      await request.delete('/_e2e/read-receipts');
      captured.length = 0;
      await openConversation(page, chatName);
      const body = `${platform} receipt check ${now}-${seq}`;
      const msg = await postSyntheticMessage(request, {
        conversation_id: convoID,
        body,
        sender_name: senderName,
        sender_number: senderNumber,
        timestamp_ms: now + 10 + seq,
      });
      await expect(page.locator('#messages-area')).toContainText(body);
      if (expectSent) {
        await expect.poll(() => askedMessageIDs(captured)).toContain(msg.v2_message_id);
        await expect
          .poll(async () => {
            const list = await (await request.get('/_e2e/read-receipts')).json();
            return list.filter(c => c.platform === platform).flatMap(c => c.message_ids);
          })
          .toContain(msg.source_id);
      } else {
        await page.waitForTimeout(250);
        expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
        const list = await (await request.get('/_e2e/read-receipts')).json();
        expect(list.filter(c => c.platform === platform).flatMap(c => c.message_ids)).not.toContain(msg.source_id);
      }
    };

    try {
      // Link Signal ACI <-> E.164 and WhatsApp LID <-> PN in backend stores.
      const linkSig = await request.post('/_e2e/read-receipt-aliases', {
        data: { platform: 'signal', aci: sigACI, e164: sigE164 },
      });
      expect(linkSig.ok()).toBe(true);
      const linkWA = await request.post('/_e2e/read-receipt-aliases', {
        data: { platform: 'whatsapp', lid: waLID, pn: waPN },
      });
      expect(linkWA.ok()).toBe(true);

      // Seed split Signal E.164 & ACI threads + split WhatsApp PN & LID threads.
      await postSyntheticMessage(request, {
        conversation_id: sigE164Convo,
        body: `Signal PN seed ${now}`,
        sender_name: 'Split Sig PN',
        sender_number: sigE164,
        timestamp_ms: now,
      });
      await postSyntheticMessage(request, {
        conversation_id: sigACIConvo,
        body: `Signal ACI seed ${now}`,
        sender_name: 'Split Sig ACI',
        sender_number: sigACI,
        timestamp_ms: now + 1,
      });
      await postSyntheticMessage(request, {
        conversation_id: waPNConvo,
        body: `WA PN seed ${now}`,
        sender_name: 'Split WA PN',
        sender_number: `+${waPN}`,
        timestamp_ms: now + 2,
      });
      await postSyntheticMessage(request, {
        conversation_id: waLIDConvo,
        body: `WA LID seed ${now}`,
        sender_name: 'Split WA LID',
        sender_number: waLID,
        timestamp_ms: now + 3,
      });

      const captured = await captureReadReceiptRequests(page);

      for (const pair of [
        {
          platform: 'signal',
          firstChat: 'Split Sig PN',
          secondChat: 'Split Sig ACI',
          secondConvoID: sigACIConvo,
          secondSenderName: 'Split Sig ACI',
          secondSenderNumber: sigACI,
        },
        {
          platform: 'whatsapp',
          firstChat: 'Split WA PN',
          secondChat: 'Split WA LID',
          secondConvoID: waLIDConvo,
          secondSenderName: 'Split WA LID',
          secondSenderNumber: waLID,
        },
      ]) {
        // 1. Global OFF, first chat = Always off -> second chat switches off -> on:
        // feedback shows Always on, both chats show Always on, and receipt goes out.
        await setLocalReadReceipts(page, false);
        await setOverrideInUI(pair.firstChat, 'off');
        await expectPopoverMode(pair.secondChat, 'off');
        await setOverrideInUI(pair.secondChat, 'on');
        await expectPopoverMode(pair.firstChat, 'on');
        await expectReceiptOutcome({
          platform: pair.platform,
          chatName: pair.secondChat,
          convoID: pair.secondConvoID,
          senderName: pair.secondSenderName,
          senderNumber: pair.secondSenderNumber,
          captured,
          expectSent: true,
        });

        // 2. Global OFF -> second chat switches on -> default:
        // feedback shows reset to default, both chats show Default, and no receipt goes out.
        await setOverrideInUI(pair.secondChat, 'default');
        await expectPopoverMode(pair.firstChat, 'default');
        await expectReceiptOutcome({
          platform: pair.platform,
          chatName: pair.secondChat,
          convoID: pair.secondConvoID,
          senderName: pair.secondSenderName,
          senderNumber: pair.secondSenderNumber,
          captured,
          expectSent: false,
        });

        // 3. Global ON, first chat = Always on -> second chat switches on -> off:
        // feedback shows Always off, both chats show Always off, and no receipt goes out.
        await setLocalReadReceipts(page, true);
        await setOverrideInUI(pair.firstChat, 'on');
        await expectPopoverMode(pair.secondChat, 'on');
        await setOverrideInUI(pair.secondChat, 'off');
        await expectPopoverMode(pair.firstChat, 'off');
        await expectReceiptOutcome({
          platform: pair.platform,
          chatName: pair.secondChat,
          convoID: pair.secondConvoID,
          senderName: pair.secondSenderName,
          senderNumber: pair.secondSenderNumber,
          captured,
          expectSent: false,
        });
      }
    } finally {
      const statusRes = await request.get('/api/status');
      expect(statusRes.ok()).toBe(true);
      const status = await statusRes.json();
      const overrides = (status && status.read_receipts && status.read_receipts.overrides) || {};
      for (const convoId of Object.keys(overrides)) {
        const resetRes = await request.post('/api/settings', {
          data: { read_receipts: { conversation_id: convoId, mode: 'default' } },
        });
        expect(resetRes.ok()).toBe(true);
      }
      const delSig = await request.delete('/_e2e/read-receipt-aliases', {
        data: { platform: 'signal', aci: sigACI, e164: sigE164 },
      });
      expect(delSig.ok()).toBe(true);
      const delWA = await request.delete('/_e2e/read-receipt-aliases', {
        data: { platform: 'whatsapp', lid: waLID, pn: waPN },
      });
      expect(delWA.ok()).toBe(true);
    }
  });

  test('pauses all chats while Always off is saving, resumes held-back chats on completion, and keeps linked mode on 503', async ({ page, request }) => {
    const now = Date.now() + 140000;
    const waPN = '15559876543';
    const waLID = '999888777666';
    const waPNConvo = `whatsapp:${waPN}@s.whatsapp.net`;
    const waLIDConvo = `whatsapp:${waLID}@lid`;

    try {
      const linkWA = await request.post('/_e2e/read-receipt-aliases', {
        data: { platform: 'whatsapp', lid: waLID, pn: waPN },
      });
      expect(linkWA.ok()).toBe(true);

      await postSyntheticMessage(request, {
        conversation_id: waPNConvo,
        body: `Delayed off WA PN seed ${now}`,
        sender_name: 'Split WA PN',
        sender_number: `+${waPN}`,
        timestamp_ms: now,
      });
      await postSyntheticMessage(request, {
        conversation_id: waLIDConvo,
        body: `Delayed off WA LID seed ${now}`,
        sender_name: 'Split WA LID',
        sender_number: waLID,
        timestamp_ms: now + 1,
      });

      // Global OFF; Split WA PN = Always on (inherited by Split WA LID) and unrelated Lisa Rodriguez = Always on.
      await setLocalReadReceipts(page, false);
      for (const chatName of ['Split WA PN', 'Lisa Rodriguez']) {
        await openConversation(page, chatName);
        await page.locator('#chat-header-name').click();
        await page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]').click();
        await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'true');
        await page.keyboard.press('Escape');
      }
      await openConversation(page, 'Split WA LID');
      await page.locator('#chat-header-name').click();
      await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'true');
      await page.keyboard.press('Escape');

      // Seed unread messages in Split WA LID and Lisa Rodriguez while staying on Split WA PN.
      await openConversation(page, 'Split WA PN');
      const lidMsg = await postSyntheticMessage(request, {
        conversation_id: waLIDConvo,
        body: `Delayed off linked check ${now}`,
        sender_name: 'Split WA LID',
        sender_number: waLID,
        timestamp_ms: now + 2,
      });
      const lisaMsg = await postSyntheticMessage(request, {
        conversation_id: 'conv5',
        body: `Delayed off unrelated check ${now}`,
        sender_name: 'Lisa Rodriguez',
        sender_number: '+12025550109',
        timestamp_ms: now + 3,
      });

      const captured = await captureReadReceiptRequests(page);
      await request.delete('/_e2e/read-receipts');

      let releaseOffSave;
      let offSaveStarted;
      const offSaveHeld = new Promise(resolve => { releaseOffSave = resolve; });
      const offSaveStartedPromise = new Promise(resolve => { offSaveStarted = resolve; });
      await page.route('**/api/settings', async (route) => {
        if (route.request().method() === 'POST') {
          offSaveStarted();
          await offSaveHeld;
        }
        await route.continue();
      });

      // Start saving Always off in Split WA PN, then switch to linked Split WA LID before save completes.
      await page.locator('#chat-header-name').click();
      await page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="off"]').click();
      await offSaveStartedPromise;

      await openConversation(page, 'Split WA LID');
      await expect(page.locator('#messages-area')).toContainText(`Delayed off linked check ${now}`);
      await page.waitForTimeout(250);
      expect(askedMessageIDs(captured)).not.toContain(lidMsg.v2_message_id);

      // Unrelated Always-on chat is also paused while the off save is in flight, then resumes in finally.
      await openConversation(page, 'Lisa Rodriguez');
      await expect(page.locator('#messages-area')).toContainText(`Delayed off unrelated check ${now}`);
      await page.waitForTimeout(250);
      expect(askedMessageIDs(captured)).not.toContain(lisaMsg.v2_message_id);

      releaseOffSave();
      await expect.poll(() => askedMessageIDs(captured)).toContain(lisaMsg.v2_message_id);
      await page.unroute('**/api/settings');
      await expect
        .poll(async () => {
          const list = await (await request.get('/_e2e/read-receipts')).json();
          return list.filter(c => c.platform === 'whatsapp').flatMap(c => c.message_ids);
        })
        .toContain(lisaMsg.source_id);

      await openConversation(page, 'Split WA LID');
      await page.waitForTimeout(200);
      expect(askedMessageIDs(captured)).not.toContain(lidMsg.v2_message_id);
      const waSentAfter = (await (await request.get('/_e2e/read-receipts')).json())
        .filter(c => c.platform === 'whatsapp')
        .flatMap(c => c.message_ids);
      expect(waSentAfter).not.toContain(lidMsg.source_id);

      // Reset Split WA PN to Always on, then verify a 503 lookup failure skips GET /api/settings reload
      // so linked Split WA LID still shows Always on.
      await openConversation(page, 'Split WA PN');
      await page.locator('#chat-header-name').click();
      await page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]').click();
      await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'true');
      await page.keyboard.press('Escape');

      await openConversation(page, 'Split WA LID');
      await page.locator('#chat-header-name').click();
      await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'true');

      let getSettingsCalls = 0;
      await page.route('**/api/settings', async (route) => {
        if (route.request().method() === 'GET') {
          getSettingsCalls += 1;
        }
        if (route.request().method() === 'POST') {
          await route.fulfill({
            status: 503,
            contentType: 'text/plain',
            body: 'save read receipt settings: check linked chats: database is locked',
          });
          return;
        }
        await route.continue();
      });

      await page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="default"]').click();
      await expect(page.locator('#thread-feedback')).toContainText('database is locked');
      expect(getSettingsCalls).toBe(0);
      await expect(page.locator('#contact-popover .rr-segmented-btn[data-rr-mode="on"]')).toHaveAttribute('aria-checked', 'true');
      await page.unroute('**/api/settings');
    } finally {
      const statusRes = await request.get('/api/status');
      expect(statusRes.ok()).toBe(true);
      const status = await statusRes.json();
      const overrides = (status && status.read_receipts && status.read_receipts.overrides) || {};
      for (const convoId of Object.keys(overrides)) {
        const resetRes = await request.post('/api/settings', {
          data: { read_receipts: { conversation_id: convoId, mode: 'default' } },
        });
        expect(resetRes.ok()).toBe(true);
      }
      const delWA = await request.delete('/_e2e/read-receipt-aliases', {
        data: { platform: 'whatsapp', lid: waLID, pn: waPN },
      });
      expect(delWA.ok()).toBe(true);
    }
  });
});

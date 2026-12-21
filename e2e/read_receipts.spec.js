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

test.afterEach(async ({ request }) => {
  await request.post('/api/settings', {
    data: { read_receipts: { global_default: false } },
  }).catch(() => {});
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

  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`Scroll stability line 15 (${baseTS})`);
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

test('server-persisted global switch syncs across tabs/reloads and ignores stale localStorage', async ({ context, page, request }) => {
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

  await postSyntheticMessage(request, {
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
    body: `Fail-closed status msg ${baseTS}`,
    sender_name: 'Taylor Price',
    sender_number: '+14155550115',
    timestamp_ms: baseTS + 1,
  });
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#messages-area')).toContainText(`Fail-closed status msg ${baseTS}`);
  await page.waitForTimeout(250);
  expect(capturedA).toHaveLength(0);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  await page.unroute('**/api/status');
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

test('pausing aborts an in-flight read-receipt request and stays paused in-tab if POST /api/settings fails', async ({ page, request }) => {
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

  // 2. If POST /api/settings fails when pausing, the tab must still stay paused and say so.
  await request.delete('/_e2e/read-receipts');
  await openConversation(page, 'Sarah Chen');
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.waitForTimeout(150);

  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'database write failed' }),
      });
      return;
    }
    await route.continue();
  });

  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(page.locator('#thread-feedback')).toContainText(/unable to save.*paused in this tab/i);
  await request.delete('/_e2e/read-receipts');
  const captured = await captureReadReceiptRequests(page);

  // Even though the server still holds global_default=true, opening/scrolling/receiving a live message sends 0 receipts.
  const afterFailedPauseMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `After failed pause ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS + 1,
  });
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`After failed pause ${baseTS}`);
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop = Math.max(0, el.scrollTop - 10); });
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(inflightMsg.v2_message_id);
  expect(askedMessageIDs(captured)).not.toContain(afterFailedPauseMsg.v2_message_id);
  expect(captured).toHaveLength(0);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  // Reconnecting SSE with unchanged server state (global_default=true at same revision)
  // must preserve the failed in-tab pause and still send 0 receipts.
  await page.unroute('**/api/settings');
  const reconnectStatus = page.waitForResponse(res => res.url().endsWith('/api/status') && res.ok());
  await page.evaluate(() => {
    window.__openMessageTestHooks.reconnectEventStream();
  });
  const reconnectRes = await reconnectStatus;
  const reconnectBody = await reconnectRes.json();
  expect(reconnectBody.read_receipts.global_default).toBe(true);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  const afterReconnectMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `After reconnect still paused ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS + 2,
  });
  await expect(page.locator('#messages-area')).toContainText(`After reconnect still paused ${baseTS}`);
  await page.waitForTimeout(250);
  // Simulate the server's SSE fail-closed broadcast arriving (temporary_pause: true, global_default: false)
  // and then a server restart reloading persisted global_default: true at revision 1 on a new instance:
  // the failed local opt-out must stay paused and send 0 receipts.
  const currentSettings = await (await request.get('/api/settings')).json();
  await page.evaluate((snap) => {
    window.__openMessageTestHooks.applyAppStatus({
      read_receipts: {
        global_default: false,
        revision: Number(snap.revision || 1) + 1,
        instance_id: snap.instance_id,
        temporary_pause: true,
      },
    });
    window.__openMessageTestHooks.applyAppStatus({
      read_receipts: {
        global_default: true,
        revision: 1,
        instance_id: `${snap.instance_id || 'inst'}-restarted`,
      },
    });
  }, currentSettings.read_receipts);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  const afterRestartMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `After fail-closed restart ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS + 3,
  });
  await expect(page.locator('#messages-area')).toContainText(`After fail-closed restart ${baseTS}`);
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(afterRestartMsg.v2_message_id);
  expect(captured).toHaveLength(0);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);
});

test('queues pause click during in-flight enable, rejects stale delayed responses, and keeps button disabled until hydration', async ({ context, page, request }) => {
  test.setTimeout(60000);
  // 1. Pre-hydration: when persisted state is already enabled, button stays disabled until /api/status hydrates.
  await setLocalReadReceipts(page, true);
  let releaseInitialStatus;
  const initialStatusGate = new Promise(resolve => { releaseInitialStatus = resolve; });
  let holdStatus = true;
  await page.route('**/api/status', async (route) => {
    if (holdStatus) {
      await initialStatusGate;
    }
    await route.continue();
  });
  await page.reload({ waitUntil: 'domcontentloaded' });
  await expect(page.locator('#read-receipts-btn')).toBeDisabled();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  holdStatus = false;
  releaseInitialStatus();
  await expect(page.locator('#read-receipts-btn')).toBeEnabled();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.unroute('**/api/status');
  expect((await (await request.get('/api/settings')).json()).read_receipts.global_default).toBe(true);

  // Reset to paused for the in-flight queue test (stay on Sarah Chen while toggling,
  // then open Lisa Rodriguez after the queued Pause lands to verify 0 receipts are sent).
  await setLocalReadReceipts(page, false);
  const captured = await captureReadReceiptRequests(page);
  const baseTS = Date.now() + 70000;
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Queued pause check ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS,
  });

  // 2. Hold POST /api/settings response for Enable after server processes it (so SSE enables UI first),
  // then click Pause while the Enable POST is still in flight.
  let releaseEnableResp;
  const enableRespGate = new Promise(resolve => { releaseEnableResp = resolve; });
  let heldEnable = false;
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST' && !heldEnable) {
      heldEnable = true;
      const response = await route.fetch();
      const body = await response.body();
      await enableRespGate;
      await route.fulfill({ response, body });
      return;
    }
    await route.continue();
  });

  await page.evaluate(() => {
    window.__pauseQueuedClickFired = false;
    const btn = document.getElementById('read-receipts-btn');
    const obs = new MutationObserver(() => {
      if (btn.getAttribute('aria-pressed') === 'true') {
        obs.disconnect();
        window.__pauseQueuedClickFired = true;
        btn.click();
      }
    });
    obs.observe(btn, { attributes: true, attributeFilter: ['aria-pressed'] });
  });
  await page.locator('#read-receipts-btn').click();
  // MutationObserver clicks Pause as soon as SSE flips aria-pressed="true" while Enable POST is still in flight.
  await page.waitForFunction(() => window.__pauseQueuedClickFired === true);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  // Pause must dispatch and commit on the server immediately after SSE confirms Enable, without waiting on Enable's HTTP response.
  await expect.poll(async () => (await (await request.get('/api/settings')).json()).read_receipts.global_default).toBe(false);
  releaseEnableResp();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`Queued pause check ${baseTS}`);
  await page.waitForTimeout(200);
  expect(captured).toHaveLength(0);
  await page.unroute('**/api/settings');

  // 3. Delayed responses must not overwrite newer cross-tab decisions or newer SSE events:
  //    (a) delayed Off response (rev N) arriving after another tab enabled (rev N+1)
  //    (b) delayed failed Off arriving after another tab enabled
  //    (c) delayed reconnect /api/status arriving after a newer SSE event
  const pageB = await context.newPage();
  await pageB.goto('/');
  await expect(pageB.locator('#read-receipts-btn')).toBeEnabled();

  await setLocalReadReceipts(page, true);
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');

  // (a) Hold Tab A's Off POST response while Tab B re-enables on a newer revision.
  let releaseOffResp;
  const offRespGate = new Promise(resolve => { releaseOffResp = resolve; });
  let heldOff = false;
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST' && !heldOff) {
      heldOff = true;
      const response = await route.fetch();
      const body = await response.body();
      await offRespGate;
      await route.fulfill({ response, body });
      return;
    }
    await route.continue();
  });

  await page.locator('#read-receipts-btn').click();
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await pageB.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  releaseOffResp();
  await page.waitForTimeout(100);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.unroute('**/api/settings');

  // (b) Hold a failing Off POST in Tab A while Tab B toggles Off->On to a newer revision.
  let rejectOffResp;
  const failOffGate = new Promise(resolve => { rejectOffResp = resolve; });
  let heldFailOff = false;
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST' && !heldFailOff) {
      heldFailOff = true;
      await failOffGate;
      await route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: 'timeout' }) });
      return;
    }
    await route.continue();
  });

  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await pageB.locator('#read-receipts-btn').click();
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await pageB.locator('#read-receipts-btn').click();
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.waitForTimeout(100);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  rejectOffResp();
  await page.waitForTimeout(100);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.unroute('**/api/settings');

  // (c) Hold ALL reconnect /api/status responses captured while disabled, verify their revisions, then Tab B enables via SSE.
  await setLocalReadReceipts(page, false);
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  const disabledRev = (await (await request.get('/api/settings')).json()).read_receipts.revision;
  let releaseReconnectStatus;
  const reconnectStatusGate = new Promise(resolve => { releaseReconnectStatus = resolve; });
  const heldStatusCaptures = [];
  const heldStatusFulfilled = [];
  let holdReconnectStatuses = true;
  await page.route('**/api/status', async (route) => {
    if (holdReconnectStatuses) {
      const response = await route.fetch();
      const body = await response.body();
      const parsed = JSON.parse(body.toString('utf8'));
      heldStatusCaptures.push(parsed.read_receipts);
      const done = (async () => {
        await reconnectStatusGate;
        await route.fulfill({ response, body });
      })();
      heldStatusFulfilled.push(done);
      return;
    }
    await route.continue();
  });

  await page.evaluate(() => {
    window.__openMessageTestHooks.reconnectEventStream();
  });
  await expect.poll(() => heldStatusCaptures.length).toBeGreaterThanOrEqual(2);
  for (const snap of heldStatusCaptures) {
    expect(snap.global_default).toBe(false);
    expect(snap.revision).toBe(disabledRev);
  }
  await pageB.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  holdReconnectStatuses = false;
  releaseReconnectStatus();
  await Promise.all(heldStatusFulfilled);
  await page.waitForTimeout(100);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.unroute('**/api/status');

  // (d) Second Pause click after cross-tab Enable while first Pause HTTP response is delayed must pause immediately.
  let releaseFirstPause;
  const firstPauseGate = new Promise(resolve => { releaseFirstPause = resolve; });
  let heldFirstPause = false;
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST' && !heldFirstPause) {
      heldFirstPause = true;
      const response = await route.fetch();
      const body = await response.body();
      await firstPauseGate;
      await route.fulfill({ response, body });
      return;
    }
    await route.continue();
  });
  await page.locator('#read-receipts-btn').click();
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await pageB.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect.poll(async () => (await (await request.get('/api/settings')).json()).read_receipts.global_default).toBe(false);
  releaseFirstPause();
  await page.waitForTimeout(100);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await page.unroute('**/api/settings');

  // (e) Queued Enable in Tab A must be superseded when another tab pauses at R+1 (or R+3), without sending Enable POST.
  await setLocalReadReceipts(page, true);
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  let releaseDelayedPause;
  const delayedPauseGate = new Promise(resolve => { releaseDelayedPause = resolve; });
  let heldDelayedPause = false;
  const postedPayloads = [];
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      postedPayloads.push(route.request().postDataJSON());
      if (!heldDelayedPause) {
        heldDelayedPause = true;
        await delayedPauseGate;
        await route.continue();
        return;
      }
    }
    await route.continue();
  });
  await page.locator('#read-receipts-btn').click(); // Pause in-flight (held before reaching server)
  await expect.poll(() => heldDelayedPause).toBe(true);
  await page.locator('#read-receipts-btn').click(); // Queue Enable
  // Real cross-tab Pause on the server (R+1) while Tab A's Pause is still pending.
  await request.post('/api/settings', { data: { read_receipts: { global_default: false } } });
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  releaseDelayedPause();
  await page.waitForTimeout(150);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect((await (await request.get('/api/settings')).json()).read_receipts.global_default).toBe(false);
  expect(postedPayloads.some(p => p?.read_receipts?.global_default === true)).toBe(false);
  await page.unroute('**/api/settings');

  // (e2) Delayed Enable POST held while Off must be rejected (409) after Tab B enables and pauses.
  await setLocalReadReceipts(page, false);
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  const e2BaseSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  let releaseDelayedEnable;
  const delayedEnableGate = new Promise(resolve => { releaseDelayedEnable = resolve; });
  let heldDelayedEnable = false;
  let delayedEnableStatus = 0;
  let delayedEnableBody = null;
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST' && !heldDelayedEnable) {
      heldDelayedEnable = true;
      await delayedEnableGate;
      const response = await route.fetch();
      delayedEnableStatus = response.status();
      delayedEnableBody = await response.json();
      await route.fulfill({ response, body: JSON.stringify(delayedEnableBody) });
      return;
    }
    await route.continue();
  });
  await page.locator('#read-receipts-btn').click(); // Enable in-flight (held)
  await expect.poll(() => heldDelayedEnable).toBe(true);
  await pageB.locator('#read-receipts-btn').click(); // Tab B enables
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await pageB.locator('#read-receipts-btn').click(); // Tab B pauses
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect.poll(async () => {
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    return snap.global_default === false && Number(snap.revision || 0) >= Number(e2BaseSnap.revision || 0) + 2;
  }).toBe(true);
  releaseDelayedEnable();
  await expect.poll(() => delayedEnableStatus).toBe(409);
  expect(delayedEnableBody?.read_receipts?.global_default).toBe(false);
  expect(Number(delayedEnableBody?.read_receipts?.revision || 0)).toBeGreaterThanOrEqual(Number(e2BaseSnap.revision || 0) + 2);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect((await (await request.get('/api/settings')).json()).read_receipts.global_default).toBe(false);
  await page.unroute('**/api/settings');

  // (e3) Fresh Pause after cross-tab Enable SSE supersedes in-flight Enable POST sends Pause POST immediately.
  await setLocalReadReceipts(page, false);
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  let releaseHeldEnableE3;
  const heldEnableGateE3 = new Promise(resolve => { releaseHeldEnableE3 = resolve; });
  let heldEnableE3 = false;
  let e3PausePosted = false;
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      if (body?.read_receipts?.global_default === true && !heldEnableE3) {
        heldEnableE3 = true;
        await heldEnableGateE3;
        await route.continue();
        return;
      }
      if (body?.read_receipts?.global_default === false) {
        e3PausePosted = true;
      }
    }
    await route.continue();
  });
  await page.locator('#read-receipts-btn').click(); // Tab A Enable in-flight (held)
  await expect.poll(() => heldEnableE3).toBe(true);
  await pageB.locator('#read-receipts-btn').click(); // Tab B enables -> SSE updates Tab A to On
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.locator('#read-receipts-btn').click(); // Fresh Pause in Tab A while A's Enable is still held
  await expect.poll(() => e3PausePosted).toBe(true);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect.poll(async () => (await (await request.get('/api/settings')).json()).read_receipts.global_default).toBe(false);
  releaseHeldEnableE3();
  await page.waitForTimeout(100);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await page.unroute('**/api/settings');

  // (e4) Rejected Pause (409 with global_default: true at newer revision) preserves local pause and shows warning.
  await setLocalReadReceipts(page, true);
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const currentSnap = (await (await request.get('/api/settings')).json()).read_receipts;
      await route.fulfill({
        status: 409,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'conflict',
          read_receipts: {
            global_default: true,
            revision: Number(currentSnap.revision || 1) + 2,
            instance_id: currentSnap.instance_id,
          },
        }),
      });
      return;
    }
    await route.continue();
  });
  await page.locator('#read-receipts-btn').click(); // Pause rejected with 409 (server at rev+2 On)
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(page.locator('.thread-feedback')).toContainText('paused in this tab');
  await page.unroute('**/api/settings');
  await page.reload();
  await expect(page.locator('#read-receipts-btn')).toBeEnabled();

  // (f) Delayed initial /api/status from old instance must not retire the live instance (including after opening Platforms),
  // and overlapping initial + reconnect /api/status resolving out of order must not discard newer state.
  const startSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const pageC = await context.newPage();
  let releaseFirstStatus;
  const firstStatusGate = new Promise(resolve => { releaseFirstStatus = resolve; });
  let statusCallCount = 0;
  await pageC.route('**/api/status', async (route) => {
    statusCallCount += 1;
    if (statusCallCount === 1) {
      await firstStatusGate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          connected: true,
          read_receipts: { global_default: false, revision: 1, instance_id: 'old-instance-A' },
        }),
      });
      return;
    }
    const response = await route.fetch();
    const json = await response.json();
    json.read_receipts = {
      ...(json.read_receipts || {}),
      instance_id: 'live-instance-B',
    };
    await route.fulfill({ response, body: JSON.stringify(json) });
  });
  await pageC.goto('/');
  await expect.poll(() => statusCallCount).toBeGreaterThanOrEqual(2);
  await expect(pageC.locator('#read-receipts-btn')).toBeEnabled();
  releaseFirstStatus();
  await pageC.waitForTimeout(100);
  // Opening Platforms triggers refreshBackfillStatus -> applyAppStatus({ ...appStatus, backfill });
  // it must not re-apply the skipped old-instance-A snapshot and retire live-instance-B.
  await pageC.evaluate(() => window.openWhatsAppOverlay());
  await pageC.waitForTimeout(100);
  await pageC.evaluate((snap) => {
    window.__openMessageTestHooks.applyAppStatus({
      read_receipts: {
        global_default: true,
        revision: Number(snap.revision || 1) + 10,
        instance_id: 'live-instance-B',
      },
    });
  }, startSnap);
  await expect(pageC.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await pageC.unroute('**/api/status');
  await pageC.close();

  // (f2) Overlapping /api/status where oldest resolves first must not discard newer /api/status response.
  const pageD = await context.newPage();
  let dCallCount = 0;
  let releaseFirstDStatus;
  const firstDStatusGate = new Promise(resolve => { releaseFirstDStatus = resolve; });
  let releaseLaterDStatus;
  const laterDStatusGate = new Promise(resolve => { releaseLaterDStatus = resolve; });
  await pageD.route('**/api/status', async (route) => {
    dCallCount += 1;
    const callNum = dCallCount;
    if (callNum === 1) {
      await firstDStatusGate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          connected: true,
          read_receipts: { global_default: false, revision: 1, instance_id: 'inst-overlap' },
        }),
      });
      return;
    }
    await laterDStatusGate;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: true,
        read_receipts: { global_default: true, revision: 2, instance_id: 'inst-overlap' },
      }),
    });
  });
  await pageD.goto('/');
  await expect.poll(() => dCallCount).toBeGreaterThanOrEqual(3);
  releaseFirstDStatus();
  await expect(pageD.locator('#read-receipts-btn')).toBeEnabled();
  await expect(pageD.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  releaseLaterDStatus();
  await expect(pageD.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await pageD.unroute('**/api/status');
  await pageD.close();

  // (f3) Transient initial /api/status failures while SSE is healthy still hydrate via retry and enable the toggle.
  const pageE = await context.newPage();
  await pageE.route('**/api/status', async (route) => {
    await route.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ error: 'unavailable' }) });
  });
  await pageE.goto('/');
  await expect(pageE.locator('#read-receipts-btn')).toBeDisabled();
  await expect(pageE.locator('#read-receipts-btn')).toBeEnabled({ timeout: 5000 });
  await pageE.unroute('**/api/status');
  await pageE.close();

  // (g) Explicit Enable after a failed SQLite Pause + server restart with persisted On clears local pause latch on 409.
  await setLocalReadReceipts(page, true);
  const gSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const gFailRev = Number(gSnap.revision || 1) + 1;
  await page.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      const mutId = body?.read_receipts?.mutation_id || '';
      if (body?.read_receipts?.global_default === false) {
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: {
              global_default: false,
              revision: gFailRev,
              instance_id: gSnap.instance_id,
              temporary_pause: true,
              last_mutation_id: mutId,
            },
          }),
        });
        return;
      }
      await route.fulfill({
        status: 409,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'conflict',
          read_receipts: {
            global_default: true,
            revision: 1,
            instance_id: 'restarted-instance-Z',
            last_mutation_id: mutId,
          },
        }),
      });
      return;
    }
    await route.continue();
  });
  const gBeforePauseSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await page.locator('#read-receipts-btn').click(); // Failed Pause -> latches readReceiptsFailedPauseInTab
  await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    failedPauseInTab: true,
    pausedInTab: true,
    pendingPauseSeq: 0,
    revision: gFailRev,
  });
  expect(await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(gBeforePauseSeq);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  const gBeforeEnableSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await page.locator('#read-receipts-btn').click(); // Explicit Enable -> 409 with rev 1, global_default: true
  await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'restarted-instance-Z',
    revision: 1,
    failedPauseInTab: false,
    pausedInTab: false,
  });
  expect(await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(gBeforeEnableSeq);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await page.unroute('**/api/settings');

  // (g2) Failed SQLite Pause (500 with temporary_pause: true) updates local revision/global_default so next Enable uses updated preconditions.
  await setLocalReadReceipts(pageB, true);
  const g2Snap = (await (await request.get('/api/settings')).json()).read_receipts;
  const g2NextRev = Number(g2Snap.revision || 1) + 1;
  let g2EnablePayload = null;
  await pageB.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      const mutId = body?.read_receipts?.mutation_id || '';
      if (body?.read_receipts?.global_default === false) {
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: {
              global_default: false,
              revision: g2NextRev,
              instance_id: g2Snap.instance_id,
              temporary_pause: true,
              last_mutation_id: mutId,
            },
          }),
        });
        return;
      }
      g2EnablePayload = body?.read_receipts;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          status: 'ok',
          read_receipts: { global_default: true, revision: g2NextRev + 1, instance_id: g2Snap.instance_id, last_mutation_id: mutId },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageB.locator('#read-receipts-btn').click(); // Failed Pause -> 500 with temporary_pause: true at g2NextRev
  await expect(pageB.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await pageB.locator('#read-receipts-btn').click(); // Next Enable -> must send expected_revision: g2NextRev, expected_global_default: false
  await expect.poll(() => g2EnablePayload).not.toBeNull();
  expect(g2EnablePayload.expected_revision).toBe(g2NextRev);
  expect(g2EnablePayload.expected_global_default).toBe(false);
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await pageB.unroute('**/api/settings');

  // (g3) Queued Enable clicked while 500 Pause is still in-flight still dispatches with updated preconditions from the 500 snapshot.
  const pageG3 = await context.newPage();
  await pageG3.goto('/');
  await setLocalReadReceipts(pageG3, true);
  const g3Snap = (await (await request.get('/api/settings')).json()).read_receipts;
  let g3EnablePayload = null;
  let g3FailRev = 0;
  let releaseG3Pause;
  const g3PauseGate = new Promise((r) => { releaseG3Pause = r; });
  let g3PauseStarted;
  const g3PauseStartedPromise = new Promise((r) => { g3PauseStarted = r; });
  await pageG3.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      const mutId = body?.read_receipts?.mutation_id || '';
      if (body?.read_receipts?.global_default === false) {
        const expectedRev = Number(body?.read_receipts?.expected_revision || 0);
        expect(expectedRev).toBe(Number(g3Snap.revision || 1));
        g3FailRev = expectedRev + 1;
        g3PauseStarted();
        await g3PauseGate;
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: {
              global_default: false,
              revision: g3FailRev,
              instance_id: g3Snap.instance_id,
              temporary_pause: true,
              last_mutation_id: mutId,
            },
          }),
        });
        return;
      }
      g3EnablePayload = body?.read_receipts;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          status: 'ok',
          read_receipts: { global_default: true, revision: g3FailRev + 1, instance_id: g3Snap.instance_id, last_mutation_id: mutId },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageG3.locator('#read-receipts-btn').click();
  await g3PauseStartedPromise;
  await pageG3.locator('#read-receipts-btn').click(); // Queue Enable before 500 Pause finishes
  releaseG3Pause();
  await expect.poll(() => g3EnablePayload).not.toBeNull();
  expect(g3EnablePayload.expected_revision).toBe(g3FailRev);
  expect(g3EnablePayload.expected_global_default).toBe(false);
  await expect(pageG3.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await pageG3.unroute('**/api/settings');
  await pageG3.close();
  await pageB.close();
});

test('preserves pending pause, handles same-instance SSE reconnects, ignores stale 500s, and shows mobile sidebar feedback', async ({ context, request }) => {
  // (h) Rejected Pause (409) when rev+2 On SSE arrives before 409 preserves local pause throughout the interval (no receipt sent) and shows warning.
  const pageH = await context.newPage();
  const capturedH = await captureReadReceiptRequests(pageH);
  const hNow = Date.now() + 75000;
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Pending pause guard ${hNow}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: hNow,
  });
  await pageH.goto('/');
  await setLocalReadReceipts(pageH, false);
  await openConversation(pageH, 'Lisa Rodriguez');
  await expect(pageH.locator('#messages-area')).toContainText(`Pending pause guard ${hNow}`);
  await setLocalReadReceipts(pageH, true);
  // Wait for initial On receipt before testing Pause.
  await expect.poll(() => capturedH.length).toBeGreaterThan(0);
  const hSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  let releaseH409;
  const h409Gate = new Promise((r) => { releaseH409 = r; });
  let hPauseStarted;
  const hPauseStartedPromise = new Promise((r) => { hPauseStarted = r; });
  await pageH.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      if (body?.read_receipts?.global_default === false) {
        hPauseStarted();
        await h409Gate;
        await route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'conflict',
            read_receipts: { global_default: true, revision: Number(hSnap.revision || 1) + 2, instance_id: hSnap.instance_id },
          }),
        });
        return;
      }
    }
    await route.continue();
  });
  const countBeforePause = capturedH.length;
  await pageH.locator('#read-receipts-btn').click();
  await hPauseStartedPromise;
  const hMsg2Now = hNow + 10;
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Pending pause guard visible ${hMsg2Now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: hMsg2Now,
  });
  await expect(pageH.locator('#messages-area')).toContainText(`Pending pause guard visible ${hMsg2Now}`);
  // Simulate Tab B pausing and re-enabling (real SSE rev+2 On arrives before A's 409).
  await request.post('/api/settings', { data: { read_receipts: { global_default: false } } });
  await request.post('/api/settings', { data: { read_receipts: { global_default: true } } });
  // Pending local pause must remain active throughout the interval and past the 80ms visibility timer.
  await pageH.waitForTimeout(160);
  await expect(pageH.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(capturedH.length).toBe(countBeforePause);
  releaseH409();
  await expect(pageH.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageH.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  expect(capturedH.length).toBe(countBeforePause);
  await pageH.unroute('**/api/settings');
  await pageH.close();

  // (h2) Split SSE ordering: rev+1 Off arrives via SSE before 409 rev+2 On, then rev+2 On arrives via SSE -> preserves local pause and sends no receipt.
  const pageH2 = await context.newPage();
  const capturedH2 = await captureReadReceiptRequests(pageH2);
  const h2Now = Date.now() + 75500;
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Split SSE 409 ${h2Now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: h2Now,
  });
  await pageH2.goto('/');
  await setLocalReadReceipts(pageH2, false);
  await openConversation(pageH2, 'Lisa Rodriguez');
  await expect(pageH2.locator('#messages-area')).toContainText(`Split SSE 409 ${h2Now}`);
  await setLocalReadReceipts(pageH2, true);
  await expect.poll(() => capturedH2.length).toBeGreaterThan(0);
  const h2Snap = (await (await request.get('/api/settings')).json()).read_receipts;
  const h2BaseRev = Number(h2Snap.revision || 1);
  let releaseH2409;
  const h2409Gate = new Promise((r) => { releaseH2409 = r; });
  let h2PauseStarted;
  const h2PauseStartedPromise = new Promise((r) => { h2PauseStarted = r; });
  await pageH2.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      if (body?.read_receipts?.global_default === false) {
        h2PauseStarted();
        await h2409Gate;
        await route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'conflict',
            read_receipts: { global_default: true, revision: h2BaseRev + 2, instance_id: h2Snap.instance_id },
          }),
        });
        return;
      }
    }
    await route.continue();
  });
  const countBeforeH2 = capturedH2.length;
  const h2BeforeSeq = await pageH2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await pageH2.locator('#read-receipts-btn').click();
  await h2PauseStartedPromise;
  const h2Msg2Now = h2Now + 10;
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Split SSE 409 visible ${h2Msg2Now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: h2Msg2Now,
  });
  await expect(pageH2.locator('#messages-area')).toContainText(`Split SSE 409 visible ${h2Msg2Now}`);
  await pageH2.evaluate(({ inst, rev }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: false },
    });
  }, { inst: h2Snap.instance_id, rev: h2BaseRev + 1 });
  releaseH2409();
  await expect.poll(async () => pageH2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(h2BeforeSeq);
  await pageH2.evaluate(({ inst, rev }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: rev, instance_id: inst, temporary_pause: false },
    });
  }, { inst: h2Snap.instance_id, rev: h2BaseRev + 2 });
  await pageH2.waitForTimeout(160);
  await expect(pageH2.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageH2.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  expect(capturedH2.length).toBe(countBeforeH2);
  await pageH2.unroute('**/api/settings');
  await pageH2.close();

  // (i) 409 on Pause with temporary_pause: true keeps local opt-out and warns persistence failed (synchronized with 409 processing).
  const pageI = await context.newPage();
  await pageI.goto('/');
  await setLocalReadReceipts(pageI, true);
  await expect(pageI.locator('#thread-feedback')).not.toHaveClass(/active/);
  const iSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  let i409Fulfilled;
  const i409FulfilledPromise = new Promise((r) => { i409Fulfilled = r; });
  await pageI.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({
        status: 409,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'conflict',
          read_receipts: {
            global_default: false,
            revision: Number(iSnap.revision || 1) + 1,
            instance_id: iSnap.instance_id,
            temporary_pause: true,
          },
        }),
      });
      i409Fulfilled();
      return;
    }
    await route.continue();
  });
  await pageI.locator('#read-receipts-btn').click();
  await i409FulfilledPromise;
  await expect(pageI.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageI.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  await pageI.unroute('**/api/settings');
  await pageI.close();

  // (j) Same-instance SSE reconnect while 409 Pause is in flight still preserves local pause and shows warning.
  const pageJ = await context.newPage();
  await pageJ.goto('/');
  await setLocalReadReceipts(pageJ, true);
  const jSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  let releaseJ409;
  const j409Gate = new Promise((r) => { releaseJ409 = r; });
  let jPauseStarted;
  const jPauseStartedPromise = new Promise((r) => { jPauseStarted = r; });
  await pageJ.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      jPauseStarted();
      await j409Gate;
      await route.fulfill({
        status: 409,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'conflict',
          read_receipts: { global_default: true, revision: Number(jSnap.revision || 1) + 2, instance_id: jSnap.instance_id },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageJ.locator('#read-receipts-btn').click();
  await jPauseStartedPromise;
  await request.post('/api/settings', { data: { read_receipts: { global_default: false } } });
  await request.post('/api/settings', { data: { read_receipts: { global_default: true } } });
  // Force same-instance SSE reconnect before 409 arrives.
  const jReconnectStatus = pageJ.waitForResponse((res) => res.url().includes('/api/status') && res.status() === 200);
  await pageJ.evaluate(() => {
    window.__openMessageTestHooks.reconnectEventStream();
  });
  await jReconnectStatus;
  releaseJ409();
  await expect(pageJ.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageJ.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  await pageJ.unroute('**/api/settings');
  await pageJ.close();
});

test('ignores stale 500s, handles queued Enable across same-instance SSE reconnect, and shows mobile sidebar feedback', async ({ context, request }) => {
  // (k) Delayed SQLite 500 at rev N does not override a newer Enable at rev N+1.
  const pageK = await context.newPage();
  await pageK.bringToFront();
  const capturedK = await captureReadReceiptRequests(pageK);
  const kNow = Date.now() + 80000;
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Delayed 500 guard ${kNow}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: kNow,
  });
  await pageK.goto('/');
  await setLocalReadReceipts(pageK, false);
  await openConversation(pageK, 'Lisa Rodriguez');
  await expect(pageK.locator('#messages-area')).toContainText(`Delayed 500 guard ${kNow}`);
  await setLocalReadReceipts(pageK, true);
  await expect.poll(() => capturedK.length).toBeGreaterThan(0);
  const kSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const kFailRev = Number(kSnap.revision || 1) + 1;
  let releaseK500;
  const k500Gate = new Promise((r) => { releaseK500 = r; });
  let kPauseStarted;
  const kPauseStartedPromise = new Promise((r) => { kPauseStarted = r; });
  await pageK.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      const mutId = body?.read_receipts?.mutation_id || '';
      kPauseStarted();
      await k500Gate;
      await route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'persist failed',
          read_receipts: {
            global_default: false,
            revision: kFailRev,
            instance_id: kSnap.instance_id,
            temporary_pause: true,
            last_mutation_id: mutId,
          },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageK.locator('#read-receipts-btn').click();
  await kPauseStartedPromise;
  // Advance server to kFailRev (Off) then kFailRev + 1 (On) and confirm browser applied kFailRev + 1 before the delayed 500 arrives.
  await request.post('/api/settings', { data: { read_receipts: { global_default: false } } });
  await request.post('/api/settings', { data: { read_receipts: { global_default: true } } });
  await expect.poll(async () => pageK.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    globalDefault: true,
    revision: kFailRev + 1,
  });
  await expect(pageK.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  releaseK500();
  await expect.poll(async () => pageK.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    pendingPauseSeq: 0,
    pausedInTab: false,
    failedPauseInTab: false,
    globalDefault: true,
    revision: kFailRev + 1,
  });
  await expect(pageK.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  const kMsg2Now = kNow + 10;
  const kMsg2 = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Delayed 500 still sends ${kMsg2Now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: kMsg2Now,
  });
  await expect(pageK.locator('#messages-area')).toContainText(`Delayed 500 still sends ${kMsg2Now}`);
  await pageK.locator('#messages-area').evaluate((el) => { el.scrollTop = el.scrollHeight; });
  await expect.poll(() => askedMessageIDs(capturedK)).toContain(kMsg2.v2_message_id);
  await pageK.unroute('**/api/settings');
  await pageK.close();

  // (l) Queued Enable after Pause commits across same-instance SSE reconnect uses updated preconditions.
  const pageL = await context.newPage();
  await pageL.goto('/');
  await setLocalReadReceipts(pageL, true);
  const lSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const lPauseRev = Number(lSnap.revision || 1) + 1;
  let lEnablePayload = null;
  let releaseLPause;
  const lPauseGate = new Promise((r) => { releaseLPause = r; });
  let lPauseStarted;
  const lPauseStartedPromise = new Promise((r) => { lPauseStarted = r; });
  await pageL.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      const mutId = body?.read_receipts?.mutation_id || '';
      if (body?.read_receipts?.global_default === false) {
        lPauseStarted();
        await lPauseGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            status: 'ok',
            read_receipts: { global_default: false, revision: lPauseRev, instance_id: lSnap.instance_id, last_mutation_id: mutId },
          }),
        });
        return;
      }
      lEnablePayload = body?.read_receipts;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          status: 'ok',
          read_receipts: { global_default: true, revision: lPauseRev + 1, instance_id: lSnap.instance_id, last_mutation_id: mutId },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageL.locator('#read-receipts-btn').click();
  await lPauseStartedPromise;
  await pageL.locator('#read-receipts-btn').click(); // Queue Enable
  const lReconnectStatus = pageL.waitForResponse((res) => res.url().includes('/api/status') && res.status() === 200);
  await pageL.evaluate(() => {
    window.__openMessageTestHooks.reconnectEventStream();
  });
  await lReconnectStatus;
  releaseLPause();
  await expect.poll(() => lEnablePayload).not.toBeNull();
  expect(lEnablePayload.expected_revision).toBe(lPauseRev);
  expect(lEnablePayload.expected_global_default).toBe(false);
  await expect(pageL.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await pageL.unroute('**/api/settings');
  await pageL.close();

  // (m) Narrow mobile viewport (<=768px) displays failed-pause warning in visible sidebar feedback.
  const mobilePage = await context.newPage();
  await mobilePage.setViewportSize({ width: 390, height: 844 });
  await mobilePage.goto('/');
  await setLocalReadReceipts(mobilePage, true);
  await mobilePage.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      await route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: 'persist failed' }) });
      return;
    }
    await route.continue();
  });
  await mobilePage.locator('#read-receipts-btn').click();
  await expect(mobilePage.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(mobilePage.locator('#sidebar-feedback')).toBeVisible();
  await expect(mobilePage.locator('#sidebar-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  await mobilePage.unroute('**/api/settings');
  await mobilePage.close();
});

test('preserves pending pause across server restarts, reconciles stale 200s, handles transport errors, and recovers explicit Enable across reconnect', async ({ context, request }) => {
  test.setTimeout(90000);
  // (n1) Server restart (instance B, rev 3, On) during pending Pause with delayed 2nd status (status-first ordering): must not leak receipt.
  const pageN1 = await context.newPage();
  await pageN1.bringToFront();
  const capturedN1 = await captureReadReceiptRequests(pageN1);
  await pageN1.goto('/');
  await setLocalReadReceipts(pageN1, true);
  await openConversation(pageN1, 'Lisa Rodriguez');
  let releaseN1409;
  const n1409Gate = new Promise((r) => { releaseN1409 = r; });
  let n1PauseStarted;
  const n1PauseStartedPromise = new Promise((r) => { n1PauseStarted = r; });
  await pageN1.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      n1PauseStarted();
      await n1409Gate;
      await route.fulfill({
        status: 409,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'conflict',
          read_receipts: { global_default: true, revision: 3, instance_id: 'restart-inst-B-n1' },
        }),
      });
      return;
    }
    await route.continue();
  });
  let n1ArmStatus = false;
  let n1StatusCount = 0;
  let n1FirstStatusDone;
  const n1FirstStatusDonePromise = new Promise((r) => { n1FirstStatusDone = r; });
  let releaseN1SecondStatus;
  const n1SecondStatusGate = new Promise((r) => { releaseN1SecondStatus = r; });
  await pageN1.route('**/api/status', async (route) => {
    if (!n1ArmStatus) {
      await route.continue();
      return;
    }
    const callNum = ++n1StatusCount;
    if (callNum >= 2) {
      await n1SecondStatusGate;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: true,
        read_receipts: { global_default: true, revision: 3, instance_id: 'restart-inst-B-n1' },
      }),
    });
    if (callNum === 1) {
      n1FirstStatusDone();
    }
  });
  await pageN1.locator('#read-receipts-btn').click();
  await n1PauseStartedPromise;
  const n1Now = Date.now() + 81000;
  const n1Msg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Restart pending pause N1 ${n1Now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: n1Now,
  });
  await expect(pageN1.locator('#messages-area')).toContainText(`Restart pending pause N1 ${n1Now}`);
  n1ArmStatus = true;
  await pageN1.evaluate(() => {
    window.__openMessageTestHooks.reconnectEventStream();
  });
  await n1FirstStatusDonePromise;
  await pageN1.waitForTimeout(160);
  await expect(pageN1.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(askedMessageIDs(capturedN1)).not.toContain(n1Msg.v2_message_id);
  releaseN1409();
  await expect(pageN1.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  await expect(pageN1.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(askedMessageIDs(capturedN1)).not.toContain(n1Msg.v2_message_id);
  releaseN1SecondStatus();
  await pageN1.waitForTimeout(160);
  await expect(pageN1.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageN1.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  expect(askedMessageIDs(capturedN1)).not.toContain(n1Msg.v2_message_id);
  await pageN1.unroute('**/api/status');
  await pageN1.unroute('**/api/settings');
  await pageN1.close();

  // (n1b) Pre-click overlapping status requests returning B rev 1 On -> B rev 3 On while Pause 409 is outstanding: must not leak receipt.
  const pageN1b = await context.newPage();
  await pageN1b.bringToFront();
  const capturedN1b = await captureReadReceiptRequests(pageN1b);
  await pageN1b.goto('/');
  await setLocalReadReceipts(pageN1b, true);
  await openConversation(pageN1b, 'Lisa Rodriguez');
  let releaseN1b409;
  const n1b409Gate = new Promise((r) => { releaseN1b409 = r; });
  let n1bPauseStarted;
  const n1bPauseStartedPromise = new Promise((r) => { n1bPauseStarted = r; });
  await pageN1b.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      n1bPauseStarted();
      await n1b409Gate;
      await route.fulfill({
        status: 409,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'conflict',
          read_receipts: { global_default: true, revision: 3, instance_id: 'restart-inst-B-n1b' },
        }),
      });
      return;
    }
    await route.continue();
  });
  let n1bArmStatus = false;
  let n1bStatusCount = 0;
  let releaseN1bStatus1;
  const n1bStatus1Gate = new Promise((r) => { releaseN1bStatus1 = r; });
  let releaseN1bStatus2;
  const n1bStatus2Gate = new Promise((r) => { releaseN1bStatus2 = r; });
  let n1bBothStatusStarted;
  const n1bBothStatusStartedPromise = new Promise((r) => { n1bBothStatusStarted = r; });
  await pageN1b.route('**/api/status', async (route) => {
    if (!n1bArmStatus) {
      await route.continue();
      return;
    }
    const callNum = ++n1bStatusCount;
    if (callNum === 1) {
      await n1bStatus1Gate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          connected: true,
          read_receipts: { global_default: true, revision: 1, instance_id: 'restart-inst-B-n1b' },
        }),
      });
      return;
    }
    if (callNum === 2) {
      n1bBothStatusStarted();
      await n1bStatus2Gate;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: true,
        read_receipts: { global_default: true, revision: 3, instance_id: 'restart-inst-B-n1b' },
      }),
    });
  });
  n1bArmStatus = true;
  await pageN1b.evaluate(() => {
    window.__openMessageTestHooks.reconnectEventStream();
    window.__openMessageTestHooks.reconnectEventStream();
  });
  await n1bBothStatusStartedPromise;
  await pageN1b.locator('#read-receipts-btn').click();
  await n1bPauseStartedPromise;
  const n1bNow = Date.now() + 81500;
  const n1bMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Pre-click overlapping status N1b ${n1bNow}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: n1bNow,
  });
  await expect(pageN1b.locator('#messages-area')).toContainText(`Pre-click overlapping status N1b ${n1bNow}`);
  releaseN1bStatus1();
  await expect.poll(async () => pageN1b.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'restart-inst-B-n1b',
    revision: 1,
    pausedInTab: true,
  });
  releaseN1bStatus2();
  await expect.poll(async () => pageN1b.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'restart-inst-B-n1b',
    revision: 3,
    pausedInTab: true,
  });
  await expect(pageN1b.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(askedMessageIDs(capturedN1b)).not.toContain(n1bMsg.v2_message_id);
  releaseN1b409();
  await expect(pageN1b.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  await expect(pageN1b.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(askedMessageIDs(capturedN1b)).not.toContain(n1bMsg.v2_message_id);
  await pageN1b.unroute('**/api/status');
  await pageN1b.unroute('**/api/settings');
  await pageN1b.close();

  // (n2) Server restart during pending Pause (conflict-first ordering before delayed reconnect statuses): must not leak receipt.
  const pageN2 = await context.newPage();
  await pageN2.bringToFront();
  const capturedN2 = await captureReadReceiptRequests(pageN2);
  await pageN2.goto('/');
  await setLocalReadReceipts(pageN2, true);
  await openConversation(pageN2, 'Lisa Rodriguez');
  let releaseN2409;
  const n2409Gate = new Promise((r) => { releaseN2409 = r; });
  let n2PauseStarted;
  const n2PauseStartedPromise = new Promise((r) => { n2PauseStarted = r; });
  await pageN2.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      n2PauseStarted();
      await n2409Gate;
      await route.fulfill({
        status: 409,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'conflict',
          read_receipts: { global_default: true, revision: 3, instance_id: 'restart-inst-B-n2' },
        }),
      });
      return;
    }
    await route.continue();
  });
  let n2ArmStatus = false;
  let n2StatusCount = 0;
  let n2FirstStatusStarted;
  const n2FirstStatusStartedPromise = new Promise((r) => { n2FirstStatusStarted = r; });
  let releaseN2FirstStatus;
  const n2FirstStatusGate = new Promise((r) => { releaseN2FirstStatus = r; });
  let releaseN2SecondStatus;
  const n2SecondStatusGate = new Promise((r) => { releaseN2SecondStatus = r; });
  await pageN2.route('**/api/status', async (route) => {
    if (!n2ArmStatus) {
      await route.continue();
      return;
    }
    const callNum = ++n2StatusCount;
    if (callNum === 1) {
      n2FirstStatusStarted();
      await n2FirstStatusGate;
    } else {
      await n2SecondStatusGate;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: true,
        read_receipts: { global_default: true, revision: 3, instance_id: 'restart-inst-B-n2' },
      }),
    });
  });
  await pageN2.locator('#read-receipts-btn').click();
  await n2PauseStartedPromise;
  const n2Now = Date.now() + 82000;
  const n2Msg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Restart pending pause N2 ${n2Now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: n2Now,
  });
  await expect(pageN2.locator('#messages-area')).toContainText(`Restart pending pause N2 ${n2Now}`);
  n2ArmStatus = true;
  await pageN2.evaluate(() => {
    window.__openMessageTestHooks.reconnectEventStream();
  });
  await n2FirstStatusStartedPromise;
  releaseN2409();
  await expect(pageN2.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
  await expect(pageN2.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(askedMessageIDs(capturedN2)).not.toContain(n2Msg.v2_message_id);
  releaseN2FirstStatus();
  await pageN2.waitForTimeout(160);
  releaseN2SecondStatus();
  await pageN2.waitForTimeout(160);
  await expect(pageN2.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(askedMessageIDs(capturedN2)).not.toContain(n2Msg.v2_message_id);
  await pageN2.unroute('**/api/status');
  await pageN2.unroute('**/api/settings');
  await pageN2.close();

  // (o) Delayed successful Pause (rev N+1 Off) arriving after SSE delivered rev N+2 On converges to On.
  const pageO = await context.newPage();
  await pageO.bringToFront();
  const capturedO = await captureReadReceiptRequests(pageO);
  await pageO.goto('/');
  await setLocalReadReceipts(pageO, true);
  await openConversation(pageO, 'Lisa Rodriguez');
  const oSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const oPauseRev = Number(oSnap.revision || 1) + 1;
  let releaseOPause;
  const oPauseGate = new Promise((r) => { releaseOPause = r; });
  let oPauseStarted;
  const oPauseStartedPromise = new Promise((r) => { oPauseStarted = r; });
  await pageO.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      const mutId = body?.read_receipts?.mutation_id || '';
      oPauseStarted();
      await oPauseGate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          status: 'ok',
          read_receipts: { global_default: false, revision: oPauseRev, instance_id: oSnap.instance_id, last_mutation_id: mutId },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageO.locator('#read-receipts-btn').click();
  await oPauseStartedPromise;
  await request.post('/api/settings', { data: { read_receipts: { global_default: false } } });
  await request.post('/api/settings', { data: { read_receipts: { global_default: true } } });
  await expect.poll(async () => pageO.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    globalDefault: true,
    revision: oPauseRev + 1,
  });
  releaseOPause();
  await expect.poll(async () => pageO.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    pendingPauseSeq: 0,
    pausedInTab: false,
    failedPauseInTab: false,
    globalDefault: true,
    revision: oPauseRev + 1,
  });
  await expect(pageO.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  const oNow = Date.now() + 83000;
  const oMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Stale 200 pause still sends ${oNow}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: oNow,
  });
  await expect(pageO.locator('#messages-area')).toContainText(`Stale 200 pause still sends ${oNow}`);
  await expect.poll(() => askedMessageIDs(capturedO)).toContain(oMsg.v2_message_id);
  await pageO.unroute('**/api/settings');
  await pageO.close();

  // (p) Explicit Enable after failed SQLite Pause recovers across SSE reconnect to restarted server (rev 1 On) in both status-first and conflict-first orderings.
  for (const variant of [
    { name: 'status-first', inst: 'restarted-enable-p1', statusFirst: true },
    { name: 'conflict-first', inst: 'restarted-enable-p2', statusFirst: false },
  ]) {
    const pageP = await context.newPage();
    await pageP.goto('/');
    await setLocalReadReceipts(pageP, true);
    const pSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const pFailRev = Number(pSnap.revision || 1) + 1;
    let releaseP409;
    const p409Gate = new Promise((r) => { releaseP409 = r; });
    let pEnableStarted;
    const pEnableStartedPromise = new Promise((r) => { pEnableStarted = r; });
    const pPosts = [];
    await pageP.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        pPosts.push(body?.read_receipts?.global_default);
        if (body?.read_receipts?.global_default === false) {
          const mutId = body?.read_receipts?.mutation_id || '';
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: { global_default: false, revision: pFailRev, instance_id: pSnap.instance_id, temporary_pause: true, last_mutation_id: mutId },
            }),
          });
          return;
        }
        pEnableStarted();
        await p409Gate;
        await route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'conflict',
            read_receipts: { global_default: true, revision: 1, instance_id: variant.inst },
          }),
        });
        return;
      }
      await route.continue();
    });
    let pArmStatus = false;
    let pStatusStarted;
    const pStatusStartedPromise = new Promise((r) => { pStatusStarted = r; });
    let releasePStatus;
    const pStatusGate = new Promise((r) => { releasePStatus = r; });
    await pageP.route('**/api/status', async (route) => {
      if (!pArmStatus) {
        await route.continue();
        return;
      }
      pStatusStarted();
      if (!variant.statusFirst) {
        await pStatusGate;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          connected: true,
          read_receipts: { global_default: true, revision: 1, instance_id: variant.inst },
        }),
      });
    });
    await pageP.locator('#read-receipts-btn').click(); // Failed Pause
    await expect.poll(async () => pageP.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      failedPauseInTab: true,
      pendingPauseSeq: 0,
      revision: pFailRev,
    });
    await expect(pageP.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    const pBeforeEnableSeq = await pageP.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await pageP.locator('#read-receipts-btn').click(); // Explicit Enable
    await pEnableStartedPromise;
    pArmStatus = true;
    await pageP.evaluate(() => {
      window.__openMessageTestHooks.reconnectEventStream();
    });
    await pStatusStartedPromise;
    if (variant.statusFirst) {
      await expect.poll(async () => pageP.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
        instanceId: variant.inst,
        revision: 1,
        pausedInTab: false,
        failedPauseInTab: false,
      });
      releaseP409();
      await expect.poll(async () => pageP.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(pBeforeEnableSeq);
    } else {
      releaseP409();
      await expect.poll(async () => pageP.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(pBeforeEnableSeq);
      await expect(pageP.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
      releasePStatus();
    }
    expect(pPosts).toEqual([false, true]);
    await expect(pageP.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await expect.poll(async () => pageP.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: variant.inst,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await pageP.unroute('**/api/status');
    await pageP.unroute('**/api/settings');
    await pageP.close();
  }

  // (q) Transport/network failure on Pause across SSE reconnect to a restarted server (rev 3 On) in both status-first and fail-first orderings must not leak receipts, and recovers on later Off -> On.
  for (const variant of [
    { name: 'status-first', inst: 'restart-q-status-first', statusFirst: true },
    { name: 'fail-first', inst: 'restart-q-fail-first', statusFirst: false },
  ]) {
    const pageQ = await context.newPage();
    const capturedQ = await captureReadReceiptRequests(pageQ);
    await pageQ.goto('/');
    await setLocalReadReceipts(pageQ, true);
    await openConversation(pageQ, 'Lisa Rodriguez');
    let releaseQFail;
    const qFailGate = new Promise((r) => { releaseQFail = r; });
    let qPauseStarted;
    const qPauseStartedPromise = new Promise((r) => { qPauseStarted = r; });
    await pageQ.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        qPauseStarted();
        await qFailGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });
    let qArmStatus = false;
    await pageQ.route('**/api/status', async (route) => {
      if (!qArmStatus) {
        await route.continue();
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          connected: true,
          read_receipts: { global_default: true, revision: 3, instance_id: variant.inst },
        }),
      });
    });
    const qNow = Date.now() + 84000 + (variant.statusFirst ? 0 : 500);
    await pageQ.locator('#read-receipts-btn').click();
    await qPauseStartedPromise;
    const qMsg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Snapshotless network fail ${variant.name} ${qNow}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: qNow,
    });
    await expect(pageQ.locator('#messages-area')).toContainText(`Snapshotless network fail ${variant.name} ${qNow}`);

    if (variant.statusFirst) {
      qArmStatus = true;
      const qReconnectStatus = pageQ.waitForResponse((res) => res.url().includes('/api/status') && res.status() === 200);
      await pageQ.evaluate(() => {
        window.__openMessageTestHooks.reconnectEventStream();
      });
      await qReconnectStatus;
      await expect.poll(async () => pageQ.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
        instanceId: variant.inst,
        revision: 3,
        pausedInTab: true,
      });
      releaseQFail();
    } else {
      releaseQFail();
      await expect.poll(async () => pageQ.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
        pendingPauseSeq: 0,
        pausedInTab: true,
        failedPauseInTab: true,
      });
      qArmStatus = true;
      const qReconnectStatus = pageQ.waitForResponse((res) => res.url().includes('/api/status') && res.status() === 200);
      await pageQ.evaluate(() => {
        window.__openMessageTestHooks.reconnectEventStream();
      });
      await qReconnectStatus;
    }

    await expect.poll(async () => pageQ.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: variant.inst,
      revision: 3,
      pendingPauseSeq: 0,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await pageQ.waitForTimeout(160);
    expect(askedMessageIDs(capturedQ)).not.toContain(qMsg.v2_message_id);
    await expect(pageQ.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await expect(pageQ.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');

    // Later server decision on the new instance (rev 4 Off -> rev 5 On) clears failed local pause.
    await pageQ.unroute('**/api/status');
    await pageQ.unroute('**/api/settings');
    await pageQ.evaluate((inst) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: 4, instance_id: inst },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 5, instance_id: inst },
      });
    }, variant.inst);
    await expect(pageQ.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await expect.poll(async () => pageQ.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await pageQ.close();
  }

  // (q2) Pre-click status responses (same-instance and replacement-instance) do not release a failed/aborted Pause or leak receipts.
  for (const q2Variant of [
    { name: 'same-inst-fail-first', replacement: false, failOrder: 'first' },
    { name: 'same-inst-status-first', replacement: false, failOrder: 'after' },
    { name: 'replacement-fail-first', replacement: true, failOrder: 'first', inst: 'restart-q2-fail-first' },
    { name: 'replacement-fail-between', replacement: true, failOrder: 'between', inst: 'restart-q2-between' },
  ]) {
    const pageQ2 = await context.newPage();
    await pageQ2.bringToFront();
    const capturedQ2 = await captureReadReceiptRequests(pageQ2);
    await pageQ2.goto('/');
    await setLocalReadReceipts(pageQ2, true);
    await openConversation(pageQ2, 'Lisa Rodriguez');
    const q2InitSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const q2Inst = q2Variant.replacement ? q2Variant.inst : q2InitSnap.instance_id;
    let releaseQ2Abort;
    const q2AbortGate = new Promise((r) => { releaseQ2Abort = r; });
    let q2PauseStarted;
    const q2PauseStartedPromise = new Promise((r) => { q2PauseStarted = r; });
    await pageQ2.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        q2PauseStarted();
        await q2AbortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });
    let q2ArmStatus = false;
    let q2StatusCount = 0;
    let releaseQ2Status1;
    const q2Status1Gate = new Promise((r) => { releaseQ2Status1 = r; });
    let releaseQ2Status2;
    const q2Status2Gate = new Promise((r) => { releaseQ2Status2 = r; });
    let q2StatusesStarted;
    const q2StatusesStartedPromise = new Promise((r) => { q2StatusesStarted = r; });
    await pageQ2.route('**/api/status', async (route) => {
      if (!q2ArmStatus) {
        await route.continue();
        return;
      }
      const callNum = ++q2StatusCount;
      if (q2Variant.replacement && callNum === 1) {
        await q2Status1Gate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: 1, instance_id: q2Inst },
          }),
        });
        return;
      }
      if (!q2Variant.replacement || callNum === 2) {
        q2StatusesStarted();
        await q2Status2Gate;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          connected: true,
          read_receipts: { global_default: true, revision: Number(q2InitSnap.revision || 1) + 2, instance_id: q2Inst },
        }),
      });
    });
    q2ArmStatus = true;
    await pageQ2.evaluate((twoCalls) => {
      window.__openMessageTestHooks.reconnectEventStream();
      if (twoCalls) {
        window.__openMessageTestHooks.reconnectEventStream();
      }
    }, q2Variant.replacement);
    await q2StatusesStartedPromise;
    const q2BeforeSeq = await pageQ2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await pageQ2.locator('#read-receipts-btn').click();
    await q2PauseStartedPromise;
    const q2Now = Date.now() + 84500;
    const q2Msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Pre-click abort ${q2Variant.name} ${q2Now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: q2Now,
    });
    await expect(pageQ2.locator('#messages-area')).toContainText(`Pre-click abort ${q2Variant.name} ${q2Now}`);
    if (q2Variant.failOrder === 'first') {
      releaseQ2Abort();
      await expect.poll(async () => pageQ2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(q2BeforeSeq);
      if (q2Variant.replacement) {
        releaseQ2Status1();
        await expect.poll(async () => pageQ2.evaluate(() => window.__openMessageTestHooks.readReceiptState().instanceId)).toBe(q2Inst);
      }
      releaseQ2Status2();
    } else if (q2Variant.failOrder === 'between') {
      releaseQ2Status1();
      await expect.poll(async () => pageQ2.evaluate(() => window.__openMessageTestHooks.readReceiptState().instanceId)).toBe(q2Inst);
      releaseQ2Abort();
      await expect.poll(async () => pageQ2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(q2BeforeSeq);
      releaseQ2Status2();
    } else {
      releaseQ2Status2();
      await expect.poll(async () => pageQ2.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(Number(q2InitSnap.revision || 1) + 2);
      releaseQ2Abort();
      await expect.poll(async () => pageQ2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(q2BeforeSeq);
    }
    await expect.poll(async () => pageQ2.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: q2Inst,
      revision: Number(q2InitSnap.revision || 1) + 2,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(pageQ2.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await expect(pageQ2.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
    expect(askedMessageIDs(capturedQ2)).not.toContain(q2Msg.v2_message_id);
    await pageQ2.unroute('**/api/status');
    await pageQ2.unroute('**/api/settings');
    await pageQ2.close();
  }

  // (q2b) Pre-click Off -> On snapshots (same-instance and replacement-instance) and repeated pre-click On revisions do not release a failed/aborted Pause or leak receipts.
  for (const q2bVariant of [
    { name: 'abort-off-on', mode: 'off-on', replacement: false, failOrder: 'first' },
    { name: 'off-abort-on', mode: 'off-on', replacement: false, failOrder: 'between' },
    { name: 'abort-replacement-off-on', mode: 'off-on', replacement: true, failOrder: 'first', inst: 'restart-q2b-off-on' },
    { name: 'repeat-preclick-on-rev', mode: 'repeat-on', replacement: false, failOrder: 'after' },
  ]) {
    const pageQ2b = await context.newPage();
    await pageQ2b.bringToFront();
    const capturedQ2b = await captureReadReceiptRequests(pageQ2b);
    await pageQ2b.goto('/');
    await setLocalReadReceipts(pageQ2b, true);
    await openConversation(pageQ2b, 'Lisa Rodriguez');
    const q2bInitSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const q2bInst = q2bVariant.replacement ? q2bVariant.inst : q2bInitSnap.instance_id;
    const q2bBaseRev = Number(q2bInitSnap.revision || 1);
    let releaseQ2bAbort;
    const q2bAbortGate = new Promise((r) => { releaseQ2bAbort = r; });
    let q2bPauseStarted;
    const q2bPauseStartedPromise = new Promise((r) => { q2bPauseStarted = r; });
    await pageQ2b.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        q2bPauseStarted();
        await q2bAbortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });
    let q2bArmStatus = false;
    let q2bStatusCount = 0;
    let releaseQ2bStatus1;
    const q2bStatus1Gate = new Promise((r) => { releaseQ2bStatus1 = r; });
    let releaseQ2bStatus2;
    const q2bStatus2Gate = new Promise((r) => { releaseQ2bStatus2 = r; });
    let q2bStatusesStarted;
    const q2bStatusesStartedPromise = new Promise((r) => { q2bStatusesStarted = r; });
    await pageQ2b.route('**/api/status', async (route) => {
      if (!q2bArmStatus) {
        await route.continue();
        return;
      }
      const callNum = ++q2bStatusCount;
      if (q2bVariant.mode === 'repeat-on') {
        q2bStatusesStarted();
        await q2bStatus1Gate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: q2bBaseRev + 2, instance_id: q2bInst },
          }),
        });
        return;
      }
      if (callNum === 1) {
        await q2bStatus1Gate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: false, revision: q2bVariant.replacement ? 1 : q2bBaseRev + 1, instance_id: q2bInst, temporary_pause: false },
          }),
        });
        return;
      }
      q2bStatusesStarted();
      await q2bStatus2Gate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          connected: true,
          read_receipts: { global_default: true, revision: q2bVariant.replacement ? 2 : q2bBaseRev + 2, instance_id: q2bInst },
        }),
      });
    });
    q2bArmStatus = true;
    await pageQ2b.evaluate((twoCalls) => {
      window.__openMessageTestHooks.reconnectEventStream();
      if (twoCalls) {
        window.__openMessageTestHooks.reconnectEventStream();
      }
    }, q2bVariant.mode === 'off-on');
    await q2bStatusesStartedPromise;
    const q2bBeforeSeq = await pageQ2b.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await pageQ2b.locator('#read-receipts-btn').click();
    await q2bPauseStartedPromise;
    const q2bNow = Date.now() + 84700;
    const q2bMsg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Pre-click ${q2bVariant.name} ${q2bNow}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: q2bNow,
    });
    await expect(pageQ2b.locator('#messages-area')).toContainText(`Pre-click ${q2bVariant.name} ${q2bNow}`);
    if (q2bVariant.mode === 'repeat-on') {
      releaseQ2bStatus1();
      await expect.poll(async () => pageQ2b.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(q2bBaseRev + 2);
      await pageQ2b.evaluate(({ inst, rev }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: rev, instance_id: inst },
        });
      }, { inst: q2bInst, rev: q2bBaseRev + 2 });
      releaseQ2bAbort();
      await expect.poll(async () => pageQ2b.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(q2bBeforeSeq);
    } else if (q2bVariant.failOrder === 'first') {
      releaseQ2bAbort();
      await expect.poll(async () => pageQ2b.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(q2bBeforeSeq);
      releaseQ2bStatus1();
      await expect.poll(async () => pageQ2b.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(q2bVariant.replacement ? 1 : q2bBaseRev + 1);
      releaseQ2bStatus2();
    } else {
      releaseQ2bStatus1();
      await expect.poll(async () => pageQ2b.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(q2bBaseRev + 1);
      releaseQ2bAbort();
      await expect.poll(async () => pageQ2b.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(q2bBeforeSeq);
      releaseQ2bStatus2();
    }
    await expect.poll(async () => pageQ2b.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: q2bInst,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(pageQ2b.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await expect(pageQ2b.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
    expect(askedMessageIDs(capturedQ2b)).not.toContain(q2bMsg.v2_message_id);
    await pageQ2b.unroute('**/api/status');
    await pageQ2b.unroute('**/api/settings');
    await pageQ2b.close();
  }
});

test('handles delayed 500 across rev-1 restart, satisfied queued Enable, and persistent Retry Pause', async ({ context, request }) => {
  test.setTimeout(60000);
  // (r) Delayed SQLite 500 from a retired instance:
  // (r1) Does not override a newer Enable on the replacement instance (both 500 and aborted fetch, with or without observing rev-1).
  for (const r1Variant of [
    { name: 'delayed-500', abortFetch: false, missedBaseline: false, failFirst: false, inst: 'replacement-inst-r' },
    { name: 'delayed-abort', abortFetch: true, missedBaseline: false, failFirst: false, inst: 'replacement-inst-r-abort' },
    { name: 'delayed-500-missed-baseline', abortFetch: false, missedBaseline: true, failFirst: false, inst: 'replacement-inst-r-missed' },
    { name: 'delayed-abort-missed-baseline', abortFetch: true, missedBaseline: true, failFirst: false, inst: 'replacement-inst-r-abort-missed' },
    { name: 'fail-first-500-missed-baseline', abortFetch: false, missedBaseline: true, failFirst: true, inst: 'replacement-inst-r-fail-first-500' },
    { name: 'fail-first-abort-missed-baseline', abortFetch: true, missedBaseline: true, failFirst: true, inst: 'replacement-inst-r-fail-first-abort' },
  ]) {
    const pageR = await context.newPage();
    await pageR.goto('/');
    await setLocalReadReceipts(pageR, true);
    const rSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const rFailRev = Number(rSnap.revision || 1) + 1;
    let releaseR500;
    const r500Gate = new Promise((r) => { releaseR500 = r; });
    let rPauseStarted;
    const rPauseStartedPromise = new Promise((r) => { rPauseStarted = r; });
    let rMutId = '';
    await pageR.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        rMutId = body?.read_receipts?.mutation_id || '';
        rPauseStarted();
        await r500Gate;
        if (r1Variant.abortFetch) {
          await route.abort('failed');
          return;
        }
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: { global_default: false, revision: rFailRev, instance_id: rSnap.instance_id, temporary_pause: true, last_mutation_id: rMutId },
          }),
        });
        return;
      }
      await route.continue();
    });
    const rBeforeSeq = await pageR.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await pageR.locator('#read-receipts-btn').click();
    await rPauseStartedPromise;
    if (r1Variant.failFirst) {
      await pageR.evaluate(({ instA, failRev, mutId }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: failRev, instance_id: instA, temporary_pause: true, last_mutation_id: mutId },
        });
      }, { instA: rSnap.instance_id, failRev: rFailRev, mutId: rMutId });
      releaseR500();
      await expect.poll(async () => pageR.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(rBeforeSeq);
      await expect(pageR.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
      await pageR.evaluate(({ instB }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 3, instance_id: instB },
        });
      }, { instB: r1Variant.inst });
    } else {
      await pageR.evaluate(({ instA, failRev, mutId, instB, missedBaseline }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: failRev, instance_id: instA, temporary_pause: true, last_mutation_id: mutId },
        });
        if (!missedBaseline) {
          window.__openMessageTestHooks.applyAppStatus({
            connected: true,
            read_receipts: { global_default: true, revision: 1, instance_id: instB },
          });
          window.__openMessageTestHooks.applyAppStatus({
            connected: true,
            read_receipts: { global_default: false, revision: 2, instance_id: instB },
          });
        }
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 3, instance_id: instB },
        });
      }, { instA: rSnap.instance_id, failRev: rFailRev, mutId: rMutId, instB: r1Variant.inst, missedBaseline: r1Variant.missedBaseline });
      await expect(pageR.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
      releaseR500();
      await expect.poll(async () => pageR.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(rBeforeSeq);
    }
    await expect(pageR.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await expect(pageR.locator('#thread-feedback')).not.toContainText('Unable to save read-receipt pause');
    await expect.poll(async () => pageR.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: r1Variant.inst,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await pageR.unroute('**/api/settings');
    await pageR.close();
  }

  // (r1b) Missing originating SSE on Instance A across restart: preserves opt-out while unresolved, then recovers on settle (including omitted rev-1 on B for HTTP 200; HTTP 500 with missed baseline stays paused).
  for (const r1bVariant of [
    { name: 'delayed-500', status: 500, startOn: true, expectEnabled: true, inst: 'replacement-inst-r1b-500' },
    { name: 'delayed-500-missed-baseline', status: 500, startOn: false, expectEnabled: false, inst: 'replacement-inst-r1b-500-missed' },
    { name: 'delayed-200', status: 200, startOn: false, expectEnabled: true, inst: 'replacement-inst-r1b-200' },
  ]) {
    const pageR1b = await context.newPage();
    await pageR1b.goto('/');
    await setLocalReadReceipts(pageR1b, true);
    const r1bSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const r1bRev = Number(r1bSnap.revision || 1) + 1;
    let releaseR1b;
    const r1bGate = new Promise((r) => { releaseR1b = r; });
    let r1bStarted;
    const r1bStartedPromise = new Promise((r) => { r1bStarted = r; });
    let r1bMutId = '';
    await pageR1b.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        r1bMutId = body?.read_receipts?.mutation_id || '';
        r1bStarted();
        await r1bGate;
        await route.fulfill({
          status: r1bVariant.status,
          contentType: 'application/json',
          body: JSON.stringify(r1bVariant.status === 500
            ? {
                error: 'persist failed',
                read_receipts: { global_default: false, revision: r1bRev, instance_id: r1bSnap.instance_id, temporary_pause: true, last_mutation_id: r1bMutId },
              }
            : {
                read_receipts: { global_default: false, revision: r1bRev, instance_id: r1bSnap.instance_id, temporary_pause: false, last_mutation_id: r1bMutId },
              }),
        });
        return;
      }
      await route.continue();
    });
    const r1bBeforeSeq = await pageR1b.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await pageR1b.locator('#read-receipts-btn').click();
    await r1bStartedPromise;
    // Deliver replacement-instance snapshots WITHOUT Instance A's originating Pause SSE (and omit B's rev-1 for delayed-200).
    await pageR1b.evaluate(({ inst, startOn }) => {
      if (startOn) {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 1, instance_id: inst },
        });
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: 2, instance_id: inst },
        });
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 3, instance_id: inst },
        });
      } else {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 2, instance_id: inst },
        });
      }
    }, { inst: r1bVariant.inst, startOn: r1bVariant.startOn });
    await expect(pageR1b.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    releaseR1b();
    await expect.poll(async () => pageR1b.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(r1bBeforeSeq);
    await expect(pageR1b.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', r1bVariant.expectEnabled ? 'true' : 'false');
    if (r1bVariant.expectEnabled) {
      await expect(pageR1b.locator('#read-receipts-retry-bar')).toBeHidden();
    } else {
      await expect(pageR1b.locator('#read-receipts-retry-bar')).toBeVisible();
    }
    await expect.poll(async () => pageR1b.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: r1bVariant.inst,
      pausedInTab: !r1bVariant.expectEnabled,
      failedPauseInTab: !r1bVariant.expectEnabled,
      pendingPauseSeq: 0,
    });
    await pageR1b.unroute('**/api/settings');
    await pageR1b.close();
  }

  // (r2) Delayed SQLite 500 across rev-1 restart with NO intervening mutations must preserve local pause and not dispatch receipts, then recover on Off -> On.
  const pageR2 = await context.newPage();
  const capturedR2 = await captureReadReceiptRequests(pageR2);
  await pageR2.goto('/');
  await setLocalReadReceipts(pageR2, true);
  await openConversation(pageR2, 'Lisa Rodriguez');
  const r2Snap = (await (await request.get('/api/settings')).json()).read_receipts;
  const r2FailRev = Number(r2Snap.revision || 1) + 1;
  let releaseR2_500;
  const r2_500Gate = new Promise((r) => { releaseR2_500 = r; });
  let r2PauseStarted;
  const r2PauseStartedPromise = new Promise((r) => { r2PauseStarted = r; });
  let r2MutId = '';
  await pageR2.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      r2MutId = body?.read_receipts?.mutation_id || '';
      r2PauseStarted();
      await r2_500Gate;
      await route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'persist failed',
          read_receipts: { global_default: false, revision: r2FailRev, instance_id: r2Snap.instance_id, temporary_pause: true, last_mutation_id: r2MutId },
        }),
      });
      return;
    }
    await route.continue();
  });
  const r2BeforeSeq = await pageR2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await pageR2.locator('#read-receipts-btn').click();
  await r2PauseStartedPromise;
  const r2Now = Date.now() + 85500;
  const r2Msg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Delayed 500 rev1 restart ${r2Now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: r2Now,
  });
  await expect(pageR2.locator('#messages-area')).toContainText(`Delayed 500 rev1 restart ${r2Now}`);
  await pageR2.evaluate(({ instA, failRev, mutId }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: failRev, instance_id: instA, temporary_pause: true, last_mutation_id: mutId },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 1, instance_id: 'replacement-inst-r2' },
    });
  }, { instA: r2Snap.instance_id, failRev: r2FailRev, mutId: r2MutId });
  await expect.poll(async () => pageR2.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'replacement-inst-r2',
    revision: 1,
    pausedInTab: true,
    failedPauseInTab: true,
  });
  releaseR2_500();
  await expect.poll(async () => pageR2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(r2BeforeSeq);
  await pageR2.waitForTimeout(160);
  expect(askedMessageIDs(capturedR2)).not.toContain(r2Msg.v2_message_id);
  await expect(pageR2.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageR2.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'temporary');
  await expect.poll(async () => pageR2.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'replacement-inst-r2',
    revision: 1,
    pausedInTab: true,
    failedPauseInTab: true,
  });
  // Later Off -> On on replacement instance recovers.
  await pageR2.evaluate(() => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: 2, instance_id: 'replacement-inst-r2' },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 3, instance_id: 'replacement-inst-r2' },
    });
  });
  await expect(pageR2.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect.poll(async () => pageR2.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    pausedInTab: false,
    failedPauseInTab: false,
  });
  await pageR2.unroute('**/api/settings');
  await pageR2.close();

  // (s) Rejected Pause (409 rev 4 On) cannot override a subsequent queued Enable that was already satisfied by rev 4 On.
  const pageS = await context.newPage();
  await pageS.goto('/');
  await setLocalReadReceipts(pageS, true);
  const sSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const sRev = Number(sSnap.revision || 1);
  let releaseS409;
  const s409Gate = new Promise((r) => { releaseS409 = r; });
  let sPauseStarted;
  const sPauseStartedPromise = new Promise((r) => { sPauseStarted = r; });
  await pageS.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      sPauseStarted();
      await s409Gate;
      await route.fulfill({
        status: 409,
        contentType: 'application/json',
        body: JSON.stringify({
          error: 'conflict',
          read_receipts: { global_default: true, revision: sRev + 2, instance_id: sSnap.instance_id },
        }),
      });
      return;
    }
    await route.continue();
  });
  const sBeforeSeq = await pageS.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await pageS.locator('#read-receipts-btn').click(); // Pause
  await sPauseStartedPromise;
  await pageS.locator('#read-receipts-btn').click(); // Queued Enable
  await pageS.evaluate(({ inst, baseRev }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: baseRev + 1, instance_id: inst },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: baseRev + 2, instance_id: inst },
    });
  }, { inst: sSnap.instance_id, baseRev: sRev });
  await expect(pageS.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  releaseS409();
  await expect.poll(async () => pageS.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(sBeforeSeq);
  await expect(pageS.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect.poll(async () => pageS.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    pausedInTab: false,
    failedPauseInTab: false,
  });
  await pageS.unroute('**/api/settings');
  await pageS.close();

  // (t) Failed Pause keeps an accessible temporary-pause indicator after feedback timeout and offers keyboard-accessible Retry Pause.
  const pageT = await context.newPage();
  await pageT.goto('/');
  await setLocalReadReceipts(pageT, true);
  const tSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const tFailRev = Number(tSnap.revision || 1) + 1;
  let tFailOnce = true;
  const tPostedTargets = [];
  await pageT.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      tPostedTargets.push(body?.read_receipts?.global_default);
      if (tFailOnce) {
        tFailOnce = false;
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: {
              global_default: false,
              revision: tFailRev,
              instance_id: tSnap.instance_id,
              temporary_pause: true,
              last_mutation_id: body?.read_receipts?.mutation_id || '',
            },
          }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          status: 'ok',
          read_receipts: {
            global_default: false,
            revision: tFailRev + 1,
            instance_id: tSnap.instance_id,
            last_mutation_id: body?.read_receipts?.mutation_id || '',
          },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageT.locator('#read-receipts-btn').click();
  await expect(pageT.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'temporary');
  await expect(pageT.locator('#read-receipts-btn')).toHaveAttribute('aria-label', /save failed.*Retry Pause/i);
  await expect(pageT.locator('#read-receipts-retry-btn')).toBeVisible();
  // Wait past the 6s transient feedback timeout; persistent indicator and Retry Pause remain.
  await expect(pageT.locator('#thread-feedback')).not.toHaveClass(/active/, { timeout: 8000 });
  await expect(pageT.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'temporary');
  await expect(pageT.locator('#read-receipts-retry-btn')).toBeVisible();
  await pageT.locator('#read-receipts-retry-btn').focus();
  await pageT.keyboard.press('Enter');
  await expect(pageT.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'global');
  await expect(pageT.locator('#read-receipts-retry-bar')).toBeHidden();
  expect(tPostedTargets).toEqual([false, false]);
  await pageT.unroute('**/api/settings');
  await pageT.close();
});

test('handles duplicate clicks, queued Enable across restart, and SSE-confirmed Pause with dropped HTTP response', async ({ context, request }) => {
  test.setTimeout(60000);
  // (u) Duplicate clicks (Enable and Retry Pause) with delayed HTTP and suppressed originating SSE must not invalidate the in-flight response.
  const pageU = await context.newPage();
  await pageU.goto('/');
  await setLocalReadReceipts(pageU, false);
  const uSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const uBaseRev = Number(uSnap.revision || 1);
  let releaseUEnable;
  const uEnableGate = new Promise((r) => { releaseUEnable = r; });
  let uEnablePosts = 0;
  await pageU.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      uEnablePosts += 1;
      const body = route.request().postDataJSON();
      await uEnableGate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          status: 'ok',
          read_receipts: {
            global_default: true,
            revision: uBaseRev + 1,
            instance_id: uSnap.instance_id,
            last_mutation_id: body?.read_receipts?.mutation_id || '',
          },
        }),
      });
      return;
    }
    await route.continue();
  });
  const uBeforeEnableSeq = await pageU.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await pageU.locator('#read-receipts-btn').click();
  await pageU.locator('#read-receipts-btn').click(); // Duplicate Enable click
  releaseUEnable();
  await expect.poll(async () => pageU.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(uBeforeEnableSeq);
  expect(uEnablePosts).toBe(1);
  await expect(pageU.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await pageU.unroute('**/api/settings');

  // Double-click Retry Pause with delayed durable 200 and suppressed SSE: pendingPauseSeq clears and later Off -> On updates UI.
  let uRetryPosts = 0;
  let releaseURetry;
  const uRetryGate = new Promise((r) => { releaseURetry = r; });
  let uFailOnce = true;
  await pageU.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      const mutId = body?.read_receipts?.mutation_id || '';
      if (uFailOnce) {
        uFailOnce = false;
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: {
              global_default: false,
              revision: uBaseRev + 2,
              instance_id: uSnap.instance_id,
              temporary_pause: true,
              last_mutation_id: mutId,
            },
          }),
        });
        return;
      }
      uRetryPosts += 1;
      await uRetryGate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          status: 'ok',
          read_receipts: {
            global_default: false,
            revision: uBaseRev + 3,
            instance_id: uSnap.instance_id,
            last_mutation_id: mutId,
          },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageU.locator('#read-receipts-btn').click(); // Failed Pause
  await expect(pageU.locator('#read-receipts-retry-btn')).toBeVisible();
  const uBeforeRetrySeq = await pageU.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await pageU.locator('#read-receipts-retry-btn').click();
  await pageU.locator('#read-receipts-retry-btn').click(); // Duplicate Retry Pause click
  releaseURetry();
  await expect.poll(async () => pageU.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(uBeforeRetrySeq);
  expect(uRetryPosts).toBe(1);
  await expect.poll(async () => pageU.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    pendingPauseSeq: 0,
    failedPauseInTab: false,
    pausedInTab: false,
  });
  await expect(pageU.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'global');
  await pageU.evaluate(({ inst, rev }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: rev, instance_id: inst },
    });
  }, { inst: uSnap.instance_id, rev: uBaseRev + 4 });
  await expect(pageU.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await pageU.unroute('**/api/settings');
  await pageU.close();

  // (v) Queued Enable across a rev-1 restart clears optimistic pause without issuing another Enable POST (status-first), settles cleanly on fail-first, and refuses to replay over persisted Off.
  for (const variant of [
    { name: 'status-first-on', inst: 'restart-v-status-first', statusFirst: true, serverOn: true },
    { name: 'fail-first-on', inst: 'restart-v-fail-first', statusFirst: false, serverOn: true },
    { name: 'status-first-off', inst: 'restart-v-status-first-off', statusFirst: true, serverOn: false },
    { name: 'fail-first-off', inst: 'restart-v-fail-first-off', statusFirst: false, serverOn: false },
  ]) {
    const pageV = await context.newPage();
    await pageV.goto('/');
    await setLocalReadReceipts(pageV, true);
    const vSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const vFailRev = Number(vSnap.revision || 1) + 1;
    let releaseV500;
    const v500Gate = new Promise((r) => { releaseV500 = r; });
    let vPauseStarted;
    const vPauseStartedPromise = new Promise((r) => { vPauseStarted = r; });
    const vPosts = [];
    await pageV.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        vPosts.push(body?.read_receipts?.global_default);
        if (body?.read_receipts?.global_default === false) {
          vPauseStarted();
          await v500Gate;
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: {
                global_default: false,
                revision: vFailRev,
                instance_id: vSnap.instance_id,
                temporary_pause: true,
                last_mutation_id: body?.read_receipts?.mutation_id || '',
              },
            }),
          });
          return;
        }
        await route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'conflict',
            read_receipts: { global_default: variant.serverOn, revision: 1, instance_id: variant.inst },
          }),
        });
        return;
      }
      await route.continue();
    });
    const vBeforeSeq = await pageV.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await pageV.locator('#read-receipts-btn').click(); // Pause
    await vPauseStartedPromise;
    await pageV.locator('#read-receipts-btn').click(); // Queued Enable
    if (variant.statusFirst) {
      await pageV.evaluate(({ inst, serverOn }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: serverOn, revision: 1, instance_id: inst },
        });
      }, { inst: variant.inst, serverOn: variant.serverOn });
      await expect(pageV.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', variant.serverOn ? 'true' : 'false');
      releaseV500();
      await expect.poll(async () => pageV.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThanOrEqual(vBeforeSeq + 1);
      expect(vPosts).toEqual([false]);
    } else {
      releaseV500();
      await expect.poll(async () => pageV.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThanOrEqual(vBeforeSeq + 2);
      expect(vPosts).toEqual([false, true]);
      await pageV.evaluate(({ inst, serverOn }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: serverOn, revision: 1, instance_id: inst },
        });
      }, { inst: variant.inst, serverOn: variant.serverOn });
    }
    await expect(pageV.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', variant.serverOn ? 'true' : 'false');
    await expect.poll(async () => pageV.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: variant.inst,
      revision: 1,
      globalDefault: variant.serverOn,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await pageV.unroute('**/api/settings');
    await pageV.close();
  }

  // (w) Durable Pause confirmed via SSE (or another tab's durable Retry Pause) and a lost/aborted HTTP response settles Pause cleanly without save-failed warning in both delivery orders.
  for (const wVariant of [
    { name: 'direct', mode: 'before-abort', matchingDurable: true, extraSnapshots: [] },
    { name: 'intervening-same-instance-off', mode: 'before-abort', matchingDurable: true, extraSnapshots: [{ global_default: false, revisionOffset: 1, sameInst: true }] },
    { name: 'intervening-restart-off', mode: 'before-abort', matchingDurable: true, extraSnapshots: [{ global_default: false, revision: 1, inst: 'restart-w-off' }] },
    { name: 'other-tab-durable-before-abort', mode: 'before-abort', matchingDurable: false, extraSnapshots: [{ global_default: false, revisionOffset: 1, sameInst: true }] },
    { name: 'reversed-matching-durable-sse', mode: 'after-abort', matchingDurable: true, extraSnapshots: [] },
    { name: 'reversed-other-tab-durable-off', mode: 'after-abort', matchingDurable: false, extraSnapshots: [{ global_default: false, revisionOffset: 1, sameInst: true }] },
  ]) {
    const pageW = await context.newPage();
    await pageW.goto('/');
    await setLocalReadReceipts(pageW, true);
    const wSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const wNextRev = Number(wSnap.revision || 1) + 1;
    let releaseWAbort;
    const wAbortGate = new Promise((r) => { releaseWAbort = r; });
    let wPauseStarted;
    const wPauseStartedPromise = new Promise((r) => { wPauseStarted = r; });
    let wMutId = '';
    await pageW.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        wMutId = body?.read_receipts?.mutation_id || '';
        wPauseStarted();
        await wAbortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });
    const wBeforeSeq = await pageW.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await pageW.locator('#read-receipts-btn').click();
    await wPauseStartedPromise;
    const deliverWSnapshots = async () => {
      await pageW.evaluate(({ inst, rev, mutId, matchingDurable, extras }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: !matchingDurable, last_mutation_id: mutId },
        });
        for (const extra of extras) {
          window.__openMessageTestHooks.applyAppStatus({
            connected: true,
            read_receipts: {
              global_default: extra.global_default,
              revision: extra.sameInst ? rev + extra.revisionOffset : extra.revision,
              instance_id: extra.sameInst ? inst : extra.inst,
              temporary_pause: false,
            },
          });
        }
      }, { inst: wSnap.instance_id, rev: wNextRev, mutId: wMutId, matchingDurable: wVariant.matchingDurable, extras: wVariant.extraSnapshots });
    };
    if (wVariant.mode === 'before-abort') {
      await deliverWSnapshots();
      await expect(pageW.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'global');
      releaseWAbort();
      await expect.poll(async () => pageW.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(wBeforeSeq);
    } else {
      if (!wVariant.matchingDurable) {
        await pageW.evaluate(({ inst, rev, mutId }) => {
          window.__openMessageTestHooks.applyAppStatus({
            connected: true,
            read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: true, last_mutation_id: mutId },
          });
        }, { inst: wSnap.instance_id, rev: wNextRev, mutId: wMutId });
      }
      releaseWAbort();
      await expect.poll(async () => pageW.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(wBeforeSeq);
      await expect(pageW.locator('#thread-feedback')).toContainText('Unable to save read-receipt pause; read receipts paused in this tab.');
      await deliverWSnapshots();
    }
    await expect(pageW.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await expect(pageW.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'global');
    await expect(pageW.locator('#read-receipts-retry-bar')).toBeHidden();
    await expect(pageW.locator('#thread-feedback')).not.toContainText('Unable to save read-receipt pause');
    if (wVariant.mode === 'before-abort') {
      await expect(pageW.locator('#thread-feedback')).toContainText('Read receipts paused.');
    }
    await pageW.unroute('**/api/settings');
    await pageW.close();
  }

  // (w2) Historical durable Pause confirmation on Instance A does not clear a newer temporary opt-out after restart when its pending HTTP request aborts.
  const pageW2 = await context.newPage();
  const capturedW2 = await captureReadReceiptRequests(pageW2);
  await pageW2.goto('/');
  await setLocalReadReceipts(pageW2, true);
  await openConversation(pageW2, 'Lisa Rodriguez');
  const w2Snap = (await (await request.get('/api/settings')).json()).read_receipts;
  const w2BaseRev = Number(w2Snap.revision || 1);
  let releaseW2Abort;
  const w2AbortGate = new Promise((r) => { releaseW2Abort = r; });
  let w2PauseStarted;
  const w2PauseStartedPromise = new Promise((r) => { w2PauseStarted = r; });
  let w2MutId = '';
  await pageW2.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      w2MutId = body?.read_receipts?.mutation_id || '';
      w2PauseStarted();
      await w2AbortGate;
      await route.abort('failed');
      return;
    }
    await route.continue();
  });
  const w2BeforeSeq = await pageW2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await pageW2.locator('#read-receipts-btn').click();
  await w2PauseStartedPromise;
  await pageW2.evaluate(({ inst, baseRev, mutId }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: baseRev + 1, instance_id: inst, temporary_pause: false, last_mutation_id: mutId },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: baseRev + 2, instance_id: inst, temporary_pause: false },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: baseRev + 3, instance_id: inst, temporary_pause: true },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 1, instance_id: 'restart-w2-on' },
    });
  }, { inst: w2Snap.instance_id, baseRev: w2BaseRev, mutId: w2MutId });
  await expect(pageW2.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'temporary');
  releaseW2Abort();
  await expect.poll(async () => pageW2.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(w2BeforeSeq);
  const w2Now = Date.now() + 86800;
  const w2Msg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Historical durable abort ${w2Now}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: w2Now,
  });
  await expect(pageW2.locator('#messages-area')).toContainText(`Historical durable abort ${w2Now}`);
  await pageW2.waitForTimeout(160);
  expect(askedMessageIDs(capturedW2)).not.toContain(w2Msg.v2_message_id);
  await expect(pageW2.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageW2.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'temporary');
  await pageW2.unroute('**/api/settings');
  await pageW2.close();
});

test('two-tab historical Enable does not override subsequent temporary Pause across restart, and queued Retry Pause survives concurrent Enable', async ({ context, request }) => {
  // (x) Tab A enables at rev 2, Tab B fails Pause -> Tab A gets rev 3 temporary_pause: true, then server restarts On at rev 1 -> Tab A stays paused and does not submit visible WhatsApp receipt.
  const pageX = await context.newPage();
  const capturedX = await captureReadReceiptRequests(pageX);
  await pageX.goto('/');
  await setLocalReadReceipts(pageX, false);
  await openConversation(pageX, 'Lisa Rodriguez');
  const xSnap = (await (await request.get('/api/settings')).json()).read_receipts;
  const xBaseRev = Number(xSnap.revision || 1);
  await pageX.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          read_receipts: {
            global_default: true,
            revision: xBaseRev + 1,
            instance_id: xSnap.instance_id,
            temporary_pause: false,
            last_mutation_id: body?.read_receipts?.mutation_id || '',
          },
        }),
      });
      return;
    }
    await route.continue();
  });
  await pageX.locator('#read-receipts-btn').click();
  await expect(pageX.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  // Tab B attempts Pause, fails SQLite persistence -> Tab A receives temporary_pause: true at rev+2.
  await pageX.evaluate(({ inst, rev }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: true },
    });
  }, { inst: xSnap.instance_id, rev: xBaseRev + 2 });
  await expect(pageX.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'temporary');
  // Server restarts with persisted On at rev 1; nobody clicks Enable again.
  await pageX.evaluate(() => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 1, instance_id: 'restart-x-on' },
    });
  });
  const xNow = Date.now() + 87000;
  const xMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Tab A historical enable ${xNow}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: xNow,
  });
  await expect(pageX.locator('#messages-area')).toContainText(`Tab A historical enable ${xNow}`);
  await pageX.waitForTimeout(160);
  expect(askedMessageIDs(capturedX)).not.toContain(xMsg.v2_message_id);
  await expect(pageX.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(pageX.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'temporary');
  await pageX.unroute('**/api/settings');
  await pageX.close();

  // (y) Queued Retry Pause clicked while Enable is in flight survives another tab's Enable SSE in both SSE-first and 409-first orderings without leaking receipts.
  for (const variant of [
    { name: 'sse-first', sseFirst: true },
    { name: 'http-409-first', sseFirst: false },
  ]) {
    const pageY = await context.newPage();
    const capturedY = await captureReadReceiptRequests(pageY);
    await pageY.goto('/');
    await setLocalReadReceipts(pageY, true);
    await openConversation(pageY, 'Lisa Rodriguez');
    const ySnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const yBaseRev = Number(ySnap.revision || 1);
    let releaseYEnable409;
    const yEnable409Gate = new Promise((r) => { releaseYEnable409 = r; });
    let yEnableStarted;
    const yEnableStartedPromise = new Promise((r) => { yEnableStarted = r; });
    const yPosts = [];
    let yFailOnce = true;
    await pageY.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        const target = body?.read_receipts?.global_default;
        yPosts.push(target);
        if (target === false && yFailOnce) {
          yFailOnce = false;
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: {
                global_default: false,
                revision: yBaseRev + 1,
                instance_id: ySnap.instance_id,
                temporary_pause: true,
                last_mutation_id: body?.read_receipts?.mutation_id || '',
              },
            }),
          });
          return;
        }
        if (target === true) {
          yEnableStarted();
          await yEnable409Gate;
          await route.fulfill({
            status: 409,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'conflict',
              read_receipts: {
                global_default: true,
                revision: yBaseRev + 2,
                instance_id: ySnap.instance_id,
              },
            }),
          });
          return;
        }
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            read_receipts: {
              global_default: false,
              revision: yBaseRev + 3,
              instance_id: ySnap.instance_id,
              temporary_pause: false,
              last_mutation_id: body?.read_receipts?.mutation_id || '',
            },
          }),
        });
        return;
      }
      await route.continue();
    });
    // 1. Initial failed Pause leaves Retry Pause visible.
    await pageY.locator('#read-receipts-btn').click();
    await expect(pageY.locator('#read-receipts-retry-btn')).toBeVisible();
    const yBeforeSeq = await pageY.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    // 2. Click Enable, then immediately click Retry Pause before Enable completes.
    await pageY.locator('#read-receipts-btn').click();
    await yEnableStartedPromise;
    await pageY.locator('#read-receipts-retry-btn').click();
    const yNow = Date.now() + (variant.sseFirst ? 88000 : 89000);
    const yMsg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Queued retry pause ${variant.name} ${yNow}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: yNow,
    });
    await expect(pageY.locator('#messages-area')).toContainText(`Queued retry pause ${variant.name} ${yNow}`);
    if (variant.sseFirst) {
      await pageY.evaluate(({ inst, rev }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: rev, instance_id: inst },
        });
      }, { inst: ySnap.instance_id, rev: yBaseRev + 2 });
      await expect.poll(async () => yPosts.length).toBeGreaterThanOrEqual(3);
      releaseYEnable409();
    } else {
      releaseYEnable409();
      await expect.poll(async () => yPosts.length).toBeGreaterThanOrEqual(3);
      await pageY.evaluate(({ inst, rev }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: rev, instance_id: inst },
        });
      }, { inst: ySnap.instance_id, rev: yBaseRev + 2 });
    }
    await expect.poll(async () => pageY.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThanOrEqual(yBeforeSeq + 2);
    await pageY.waitForTimeout(160);
    expect(yPosts).toEqual([false, true, false]);
    expect(askedMessageIDs(capturedY)).not.toContain(yMsg.v2_message_id);
    await expect(pageY.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await expect(pageY.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'global');
    await pageY.unroute('**/api/settings');
    await pageY.close();
  }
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
  const baseTS = Date.now() + 90000;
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

test('Retry Pause retires obsolete failure latch when superseded without originating SSE, and Enable clears stale Pause banner', async ({ context, request }) => {
  for (const variant of [
    { name: 'retry-200', status: 200, abortFetch: false },
    { name: 'retry-500', status: 500, abortFetch: false },
    { name: 'retry-abort', status: 0, abortFetch: true },
  ]) {
    const page = await context.newPage();
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);
    const failRev = baseRev + 1;
    const retryRev = baseRev + 2;
    const enableRev = baseRev + 3;
    let postCount = 0;
    let releaseRetry;
    const retryGate = new Promise((r) => { releaseRetry = r; });
    let retryStarted;
    const retryStartedPromise = new Promise((r) => { retryStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        postCount += 1;
        const body = route.request().postDataJSON();
        const mutId = body?.read_receipts?.mutation_id || '';
        if (postCount === 1) {
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: { global_default: false, revision: failRev, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
            }),
          });
          return;
        }
        retryStarted();
        await retryGate;
        if (variant.abortFetch) {
          await route.abort('failed');
          return;
        }
        await route.fulfill({
          status: variant.status,
          contentType: 'application/json',
          body: JSON.stringify(variant.status === 500
            ? {
                error: 'persist failed',
                read_receipts: { global_default: false, revision: retryRev, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
              }
            : {
                read_receipts: { global_default: false, revision: retryRev, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: mutId },
              }),
        });
        return;
      }
      await route.continue();
    });
    await page.locator('#read-receipts-btn').click();
    await expect(page.locator('#read-receipts-retry-bar')).toBeVisible();
    const beforeRetrySeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-retry-btn').click();
    await retryStartedPromise;
    await page.evaluate(({ inst, rev }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: rev, instance_id: inst, temporary_pause: false },
      });
    }, { inst: snap.instance_id, rev: enableRev });
    releaseRetry();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeRetrySeq);
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await expect(page.locator('#read-receipts-retry-bar')).toBeHidden();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await page.unroute('**/api/settings');
    await page.close();
  }

  // Pause confirmation banner clears when another tab enables receipts, while unrelated feedback is preserved.
  const tabA = await context.newPage();
  const tabB = await context.newPage();
  await tabA.goto('/');
  await tabB.goto('/');
  await setLocalReadReceipts(tabA, true);
  await expect(tabB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await tabA.locator('#read-receipts-btn').click();
  await expect(tabA.locator('#thread-feedback')).toContainText('Read receipts paused.');
  await tabB.locator('#read-receipts-btn').click();
  await expect(tabA.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect(tabA.locator('#thread-feedback')).not.toHaveClass(/active/);

  // Unrelated thread feedback is preserved across external read-receipt state changes.
  await tabA.evaluate(() => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: 999, instance_id: 'unrelated-inst-check' },
    });
  });
  await tabA.evaluate(() => {
    const el = document.getElementById('thread-feedback');
    el.textContent = 'Unrelated error';
    el.classList.add('active');
  });
  await tabA.evaluate(() => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 1000, instance_id: 'unrelated-inst-check' },
    });
  });
  await expect(tabA.locator('#thread-feedback')).toContainText('Unrelated error');
  await tabA.close();
  await tabB.close();
});

test('pre-click Off SSE replays, duplicate pre-click On, queued Retry Pause sequence, and stale Pause vs temporary opt-out never submit receipts', async ({ context, request }) => {
  test.setTimeout(60000);
  // (1) Repeating a pre-click Off snapshot through SSE does not release a failed/aborted Pause.
  for (const order of ['abort-first', 'off-sse-first']) {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const initSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(initSnap.revision || 1);
    const offRev = baseRev + 1;
    const onRev = baseRev + 2;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let armStatus = false;
    let statusCount = 0;
    let releaseOffStatus;
    const offStatusGate = new Promise((r) => { releaseOffStatus = r; });
    let releaseOnStatus;
    const onStatusGate = new Promise((r) => { releaseOnStatus = r; });
    let statusesStarted;
    const statusesStartedPromise = new Promise((r) => { statusesStarted = r; });
    await page.route('**/api/status', async (route) => {
      if (!armStatus) {
        await route.continue();
        return;
      }
      const callNum = ++statusCount;
      if (callNum === 1) {
        await offStatusGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: false, revision: offRev, instance_id: initSnap.instance_id, temporary_pause: false },
          }),
        });
        return;
      }
      if (callNum === 2) {
        statusesStarted();
        await onStatusGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: onRev, instance_id: initSnap.instance_id },
          }),
        });
        return;
      }
      await route.continue();
    });

    armStatus = true;
    await page.evaluate(() => {
      window.__openMessageTestHooks.reconnectEventStream();
      window.__openMessageTestHooks.reconnectEventStream();
    });
    await statusesStartedPromise;

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    const now = Date.now() + 91000;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Pre-click Off SSE ${order} ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`Pre-click Off SSE ${order} ${now}`);

    if (order === 'abort-first') {
      releaseAbort();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
      releaseOffStatus();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(offRev);
      await page.evaluate(({ inst, rev }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: false },
        });
      }, { inst: initSnap.instance_id, rev: offRev });
      releaseOnStatus();
    } else {
      releaseOffStatus();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(offRev);
      await page.evaluate(({ inst, rev }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: false },
        });
      }, { inst: initSnap.instance_id, rev: offRev });
      releaseAbort();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
      releaseOnStatus();
    }

    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: onRev,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await page.waitForTimeout(160);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (2) Duplicate On observations in reverse order (SSE or post-click status rev 3 On -> identical pre-click rev 3 On -> abort) preserve pre-click guard.
  for (const mode of ['sse-first', 'post-click-status-first']) {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const initSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(initSnap.revision || 1);
    const onRev = baseRev + 2;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let preStatusCount = 0;
    let preStatusDone = 0;
    let releasePreStatus;
    const preStatusGate = new Promise((r) => { releasePreStatus = r; });
    let preStatusStarted;
    const preStatusStartedPromise = new Promise((r) => { preStatusStarted = r; });
    await page.route('**/api/status', async (route) => {
      if (phase === 'idle') {
        await route.continue();
        return;
      }
      if (phase === 'pre-click') {
        preStatusCount += 1;
        preStatusStarted();
        await preStatusGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: onRev, instance_id: initSnap.instance_id },
          }),
        });
        preStatusDone += 1;
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          connected: true,
          read_receipts: { global_default: true, revision: onRev, instance_id: initSnap.instance_id },
        }),
      });
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await preStatusStartedPromise;
    expect(await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(baseRev);
    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    phase = 'post-click';
    const now = Date.now() + 92000;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Reverse dup On ${mode} ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`Reverse dup On ${mode} ${now}`);

    if (mode === 'sse-first') {
      await page.evaluate(({ inst, rev }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: rev, instance_id: inst },
        });
      }, { inst: initSnap.instance_id, rev: onRev });
    } else {
      await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    }
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(onRev);
    releasePreStatus();
    await expect.poll(() => preStatusDone).toBe(preStatusCount);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().preClickKnownRev)).toBe(onRev);
    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: onRev,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await page.waitForTimeout(160);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (3) Queued Retry Pause gets its own click-time intent sequence and resists an earlier rev-5 On status across abort.
  for (const order of ['abort-first', 'status-first']) {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const initSnap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(initSnap.revision || 1);
    const failRev = baseRev + 1;
    const enableRev = baseRev + 2;
    const statusRev = baseRev + 4;

    let postNum = 0;
    let releaseEnable;
    const enableGate = new Promise((r) => { releaseEnable = r; });
    let enableStarted;
    const enableStartedPromise = new Promise((r) => { enableStarted = r; });
    let releaseRetryAbort;
    const retryAbortGate = new Promise((r) => { releaseRetryAbort = r; });
    let retryStarted;
    const retryStartedPromise = new Promise((r) => { retryStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        postNum += 1;
        const body = route.request().postDataJSON();
        const mutId = body?.read_receipts?.mutation_id || '';
        if (postNum === 1) {
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: { global_default: false, revision: failRev, instance_id: initSnap.instance_id, temporary_pause: true, last_mutation_id: mutId },
            }),
          });
          return;
        }
        if (postNum === 2) {
          enableStarted();
          await enableGate;
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              read_receipts: { global_default: true, revision: enableRev, instance_id: initSnap.instance_id, temporary_pause: false, last_mutation_id: mutId },
            }),
          });
          return;
        }
        retryStarted();
        await retryAbortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    await page.locator('#read-receipts-btn').click();
    await expect(page.locator('#read-receipts-retry-bar')).toBeVisible();

    let armStatus = false;
    let statusCount = 0;
    let releaseStatus;
    const statusGate = new Promise((r) => { releaseStatus = r; });
    let statusStarted;
    const statusStartedPromise = new Promise((r) => { statusStarted = r; });
    await page.route('**/api/status', async (route) => {
      if (!armStatus) {
        await route.continue();
        return;
      }
      const callNum = ++statusCount;
      if (callNum === 1) {
        statusStarted();
        await statusGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: statusRev, instance_id: initSnap.instance_id },
          }),
        });
        return;
      }
      await route.continue();
    });

    await page.locator('#read-receipts-btn').click();
    await enableStartedPromise;
    armStatus = true;
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await statusStartedPromise;

    await page.locator('#read-receipts-retry-btn').click();
    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    releaseEnable();
    await retryStartedPromise;

    const now = Date.now() + 93000;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `Queued retry seq ${order} ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`Queued retry seq ${order} ${now}`);

    if (order === 'abort-first') {
      releaseRetryAbort();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq + 1);
      releaseStatus();
    } else {
      releaseStatus();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(statusRev);
      releaseRetryAbort();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq + 1);
    }

    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: statusRev,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await page.waitForTimeout(160);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (4) Stale Pause HTTP 200 does not clear a newer temporary opt-out across a rev-1 restart when its originating SSE was missed.
  const page4 = await context.newPage();
  await page4.bringToFront();
  const captured4 = await captureReadReceiptRequests(page4);
  await page4.goto('/');
  await setLocalReadReceipts(page4, true);
  await openConversation(page4, 'Lisa Rodriguez');
  const snap4 = (await (await request.get('/api/settings')).json()).read_receipts;
  const baseRev4 = Number(snap4.revision || 1);
  let releasePause4;
  const pauseGate4 = new Promise((r) => { releasePause4 = r; });
  let pauseStarted4;
  const pauseStartedPromise4 = new Promise((r) => { pauseStarted4 = r; });
  let mutId4 = '';
  await page4.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      mutId4 = body?.read_receipts?.mutation_id || '';
      pauseStarted4();
      await pauseGate4;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          read_receipts: { global_default: false, revision: baseRev4 + 1, instance_id: snap4.instance_id, temporary_pause: false, last_mutation_id: mutId4 },
        }),
      });
      return;
    }
    await route.continue();
  });
  const beforeSeq4 = await page4.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await page4.locator('#read-receipts-btn').click();
  await pauseStartedPromise4;
  await page4.evaluate(({ instA, revTemp }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: revTemp, instance_id: instA, temporary_pause: true },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 1, instance_id: 'restart-4-on' },
    });
  }, { instA: snap4.instance_id, revTemp: baseRev4 + 3 });
  const now4 = Date.now() + 94000;
  const msg4 = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Stale 200 vs newer temp pause ${now4}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: now4,
  });
  await expect(page4.locator('#messages-area')).toContainText(`Stale 200 vs newer temp pause ${now4}`);
  releasePause4();
  await expect.poll(async () => page4.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq4);
  await expect.poll(async () => page4.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'restart-4-on',
    pausedInTab: true,
    failedPauseInTab: true,
  });
  await expect(page4.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await expect(page4.locator('#read-receipts-btn')).toHaveAttribute('data-pause-state', 'temporary');
  await page4.waitForTimeout(160);
  expect(askedMessageIDs(captured4)).not.toContain(msg4.v2_message_id);
  await page4.unroute('**/api/settings');
  await page4.close();
});

test('reconciles 409 durable Off revision, preserves confirmed durable Pause recovery, replacement Enable abort, and confirmed Retry Pause recovery', async ({ context, request }) => {
  // (5) Cached durable Off (rev 2) reconciles a newer 409 durable Off snapshot (same-instance rev 4 or replacement-instance Off) so the next Enable sends expected_revision/instance_id.
  for (const variant5 of [
    { name: 'same-inst', replacement: false },
    { name: 'replacement-inst', replacement: true, inst: 'replacement-5-off' },
  ]) {
    const page5 = await context.newPage();
    await page5.goto('/');
    await setLocalReadReceipts(page5, true);
    const snap5 = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev5 = Number(snap5.revision || 1);
    const conflictInst5 = variant5.replacement ? variant5.inst : snap5.instance_id;
    const conflictRev5 = variant5.replacement ? 2 : baseRev5 + 3;
    let postCount5 = 0;
    let seenEnableExpectedRev = null;
    let seenEnableExpectedInst = null;
    let releaseConflict5;
    const conflictGate5 = new Promise((r) => { releaseConflict5 = r; });
    let pauseStarted5;
    const pauseStartedPromise5 = new Promise((r) => { pauseStarted5 = r; });
    await page5.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        postCount5 += 1;
        const body = route.request().postDataJSON();
        const mutId = body?.read_receipts?.mutation_id || '';
        if (postCount5 === 1) {
          pauseStarted5();
          await conflictGate5;
          await route.fulfill({
            status: 409,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'stale revision',
              read_receipts: { global_default: false, revision: conflictRev5, instance_id: conflictInst5, temporary_pause: false },
            }),
          });
          return;
        }
        seenEnableExpectedRev = body?.read_receipts?.expected_revision;
        seenEnableExpectedInst = body?.read_receipts?.expected_instance_id;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            read_receipts: { global_default: true, revision: conflictRev5 + 1, instance_id: conflictInst5, temporary_pause: false, last_mutation_id: mutId },
          }),
        });
        return;
      }
      await route.continue();
    });
    const beforeSeq5 = await page5.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page5.locator('#read-receipts-btn').click();
    await pauseStartedPromise5;
    await page5.evaluate(({ inst, rev }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: false },
      });
    }, { inst: snap5.instance_id, rev: baseRev5 + 1 });
    releaseConflict5();
    await expect.poll(async () => page5.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq5);
    await expect.poll(async () => page5.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: conflictInst5,
      revision: conflictRev5,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await page5.locator('#read-receipts-btn').click();
    await expect.poll(async () => ({ rev: seenEnableExpectedRev, inst: seenEnableExpectedInst })).toEqual({
      rev: conflictRev5,
      inst: conflictInst5,
    });
    await page5.unroute('**/api/settings');
    await page5.close();
  }

  // (6) Aborted SSE-confirmed durable Pause recovers when replacement instance enables at rev 2.
  const page6 = await context.newPage();
  await page6.goto('/');
  await setLocalReadReceipts(page6, true);
  const snap6 = (await (await request.get('/api/settings')).json()).read_receipts;
  const baseRev6 = Number(snap6.revision || 1);
  let releaseAbort6;
  const abortGate6 = new Promise((r) => { releaseAbort6 = r; });
  let pauseStarted6;
  const pauseStartedPromise6 = new Promise((r) => { pauseStarted6 = r; });
  let mutId6 = '';
  await page6.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      mutId6 = body?.read_receipts?.mutation_id || '';
      pauseStarted6();
      await abortGate6;
      await route.abort('failed');
      return;
    }
    await route.continue();
  });
  const beforeSeq6 = await page6.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await page6.locator('#read-receipts-btn').click();
  await pauseStartedPromise6;
  await page6.evaluate(({ instA, revOff, mutId }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: revOff, instance_id: instA, temporary_pause: false, last_mutation_id: mutId },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 2, instance_id: 'replacement-6-on' },
    });
  }, { instA: snap6.instance_id, revOff: baseRev6 + 1, mutId: mutId6 });
  releaseAbort6();
  await expect.poll(async () => page6.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq6);
  await expect.poll(async () => page6.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'replacement-6-on',
    pausedInTab: false,
    failedPauseInTab: false,
  });
  await expect(page6.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect(page6.locator('#thread-feedback')).not.toContainText('Unable to save read-receipt pause');
  await page6.unroute('**/api/settings');
  await page6.close();

  // (7) Unconfirmed Pause abort recovers on replacement instance baseline -> Off -> On.
  const page7 = await context.newPage();
  await page7.goto('/');
  await setLocalReadReceipts(page7, true);
  let releaseAbort7;
  const abortGate7 = new Promise((r) => { releaseAbort7 = r; });
  let pauseStarted7;
  const pauseStartedPromise7 = new Promise((r) => { pauseStarted7 = r; });
  await page7.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      pauseStarted7();
      await abortGate7;
      await route.abort('failed');
      return;
    }
    await route.continue();
  });
  const beforeSeq7 = await page7.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await page7.locator('#read-receipts-btn').click();
  await pauseStartedPromise7;
  await page7.evaluate(() => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 1, instance_id: 'replacement-7' },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: 2, instance_id: 'replacement-7', temporary_pause: false },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 3, instance_id: 'replacement-7' },
    });
  });
  releaseAbort7();
  await expect.poll(async () => page7.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq7);
  await expect.poll(async () => page7.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'replacement-7',
    pausedInTab: false,
    failedPauseInTab: false,
  });
  await expect(page7.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect(page7.locator('#thread-feedback')).not.toContainText('Unable to save read-receipt pause');
  await page7.unroute('**/api/settings');
  await page7.close();

  // (8) Confirmed temporary Retry Pause recovers when replacement instance enables at rev 3 before retry abort.
  const page8 = await context.newPage();
  await page8.goto('/');
  await setLocalReadReceipts(page8, true);
  const snap8 = (await (await request.get('/api/settings')).json()).read_receipts;
  const baseRev8 = Number(snap8.revision || 1);
  let postCount8 = 0;
  let releaseRetryAbort8;
  const retryAbortGate8 = new Promise((r) => { releaseRetryAbort8 = r; });
  let retryStarted8;
  const retryStartedPromise8 = new Promise((r) => { retryStarted8 = r; });
  let retryMutId8 = '';
  await page8.route('**/api/settings', async (route) => {
    if (route.request().method() === 'POST') {
      postCount8 += 1;
      const body = route.request().postDataJSON();
      const mutId = body?.read_receipts?.mutation_id || '';
      if (postCount8 === 1) {
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: { global_default: false, revision: baseRev8 + 1, instance_id: snap8.instance_id, temporary_pause: true, last_mutation_id: mutId },
          }),
        });
        return;
      }
      retryMutId8 = mutId;
      retryStarted8();
      await retryAbortGate8;
      await route.abort('failed');
      return;
    }
    await route.continue();
  });
  await page8.locator('#read-receipts-btn').click();
  await expect(page8.locator('#read-receipts-retry-bar')).toBeVisible();
  const beforeSeq8 = await page8.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
  await page8.locator('#read-receipts-retry-btn').click();
  await retryStartedPromise8;
  await page8.evaluate(({ instA, retryRev, mutId }) => {
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: false, revision: retryRev, instance_id: instA, temporary_pause: true, last_mutation_id: mutId },
    });
    window.__openMessageTestHooks.applyAppStatus({
      connected: true,
      read_receipts: { global_default: true, revision: 3, instance_id: 'replacement-8-on' },
    });
  }, { instA: snap8.instance_id, retryRev: baseRev8 + 2, mutId: retryMutId8 });
  releaseRetryAbort8();
  await expect.poll(async () => page8.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq8);
  await expect.poll(async () => page8.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
    instanceId: 'replacement-8-on',
    pausedInTab: false,
    failedPauseInTab: false,
  });
  await expect(page8.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect(page8.locator('#read-receipts-retry-bar')).toBeHidden();
  await page8.unroute('**/api/settings');
  await page8.close();
});

test('handles 409 Off queue supersession, reversible pre-click pause restoration, and intervening Off abort recovery (Round 27)', async ({ context, request }) => {
  test.setTimeout(60000);
  // (R27-1) 409 durable Off arriving before Off SSE supersedes queued Enable (same-instance and replacement-instance).
  for (const variant of [
    { name: 'same-inst', replacement: false },
    { name: 'replacement-inst', replacement: true, inst: 'r27-replacement-off' },
  ]) {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);
    const conflictInst = variant.replacement ? variant.inst : snap.instance_id;
    const conflictRev = variant.replacement ? 2 : baseRev + 1;

    let releaseConflict;
    const conflictGate = new Promise((r) => { releaseConflict = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    const postedPayloads = [];
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        postedPayloads.push(body);
        if (postedPayloads.length === 1) {
          pauseStarted();
          await conflictGate;
          await route.fulfill({
            status: 409,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'stale revision',
              read_receipts: { global_default: false, revision: conflictRev, instance_id: conflictInst, temporary_pause: false },
            }),
          });
          return;
        }
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click(); // Pause in-flight
    await pauseStartedPromise;
    await page.locator('#read-receipts-btn').click(); // Queue Enable
    const now = Date.now() + 95000;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R27 409 Off ${variant.name} ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R27 409 Off ${variant.name} ${now}`);

    releaseConflict();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: conflictInst,
      revision: conflictRev,
      globalDefault: false,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await page.waitForTimeout(160);
    expect(postedPayloads.some(p => p?.read_receipts?.global_default === true)).toBe(false);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R27-2) Late pre-click rev-3 On restores an unconfirmed Pause released by inferred rev-3 On SSE, and blocks dispatch while pre-click status is pending.
  for (const mode of ['sse-then-abort', 'abort-then-sse', 'delayed-after-timer']) {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);
    const onRev = baseRev + 2;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let releasePreStatus;
    const preStatusGate = new Promise((r) => { releasePreStatus = r; });
    let preStatusStarted;
    const preStatusStartedPromise = new Promise((r) => { preStatusStarted = r; });
    let preStatusDone = 0;
    let preStatusCount = 0;
    await page.route('**/api/status', async (route) => {
      if (phase === 'idle') {
        await route.continue();
        return;
      }
      if (phase === 'pre-click') {
        preStatusCount += 1;
        preStatusStarted();
        await preStatusGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: onRev, instance_id: snap.instance_id },
          }),
        });
        preStatusDone += 1;
        return;
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await preStatusStartedPromise;
    expect(await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(baseRev);
    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    phase = 'post-click';

    const now = Date.now() + 96000;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R27 late preclick ${mode} ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R27 late preclick ${mode} ${now}`);

    if (mode === 'sse-then-abort' || mode === 'delayed-after-timer') {
      await page.evaluate(({ inst, rev }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: rev, instance_id: inst },
        });
      }, { inst: snap.instance_id, rev: onRev });
      releaseAbort();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
      if (mode === 'delayed-after-timer') {
        await page.waitForTimeout(140);
        expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
      }
    } else {
      releaseAbort();
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
      await page.evaluate(({ inst, rev }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: rev, instance_id: inst },
        });
      }, { inst: snap.instance_id, rev: onRev });
    }

    releasePreStatus();
    await expect.poll(() => preStatusDone).toBe(preStatusCount);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: onRev,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R27-3) Intervening unrelated rev-2 Off SSE does not permanently clear an aborted Pause once pre-click rev-3 On arrives.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);
    const offRev = baseRev + 1;
    const onRev = baseRev + 2;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let releasePreStatus;
    const preStatusGate = new Promise((r) => { releasePreStatus = r; });
    let preStatusStarted;
    const preStatusStartedPromise = new Promise((r) => { preStatusStarted = r; });
    let preStatusDone = 0;
    let preStatusCount = 0;
    await page.route('**/api/status', async (route) => {
      if (phase === 'idle') {
        await route.continue();
        return;
      }
      if (phase === 'pre-click') {
        preStatusCount += 1;
        preStatusStarted();
        await preStatusGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: onRev, instance_id: snap.instance_id },
          }),
        });
        preStatusDone += 1;
        return;
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await preStatusStartedPromise;
    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    phase = 'post-click';

    const now = Date.now() + 97000;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R27 intervening Off ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R27 intervening Off ${now}`);

    await page.evaluate(({ inst, rev }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: false },
      });
    }, { inst: snap.instance_id, rev: offRev });
    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    releasePreStatus();
    await expect.poll(() => preStatusDone).toBe(preStatusCount);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: onRev,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }
});

test('enforces queue ownership on stale HTTP responses, retires pre-click failure on genuine Enable, and handles restart recovery (Round 27)', async ({ context, request }) => {
  test.setTimeout(60000);
  // (R27-4) Stale HTTP responses from an SSE-confirmed op do not settle newer operations or hijack another queue.
  {
    // 4a: Enable SSE-confirmed -> click Pause -> queue Enable -> original Enable HTTP 200 arrives -> must not submit receipt before queued Enable.
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, false);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let postCount = 0;
    let mut1 = '';
    let releaseEnable1;
    const enable1Gate = new Promise((r) => { releaseEnable1 = r; });
    let enable1Started;
    const enable1StartedPromise = new Promise((r) => { enable1Started = r; });
    let releasePause2;
    const pause2Gate = new Promise((r) => { releasePause2 = r; });
    let pause2Started;
    const pause2StartedPromise = new Promise((r) => { pause2Started = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        postCount += 1;
        const body = route.request().postDataJSON();
        const mutId = body?.read_receipts?.mutation_id || '';
        if (postCount === 1) {
          mut1 = mutId;
          enable1Started();
          await enable1Gate;
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              read_receipts: { global_default: true, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: mutId },
            }),
          });
          return;
        }
        if (postCount === 2) {
          pause2Started();
          await pause2Gate;
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              read_receipts: { global_default: false, revision: baseRev + 2, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: mutId },
            }),
          });
          return;
        }
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            read_receipts: { global_default: true, revision: baseRev + 3, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: mutId },
          }),
        });
        return;
      }
      await route.continue();
    });

    await page.locator('#read-receipts-btn').click(); // Enable #1
    await enable1StartedPromise;
    await page.evaluate(({ inst, rev, mutId }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: rev, instance_id: inst, temporary_pause: false, last_mutation_id: mutId },
      });
    }, { inst: snap.instance_id, rev: baseRev + 1, mutId: mut1 });

    await page.locator('#read-receipts-btn').click(); // Pause #2 (starts new epoch)
    await pause2StartedPromise;
    await page.locator('#read-receipts-btn').click(); // Queue Enable #3 on Pause #2

    const now = Date.now() + 98000;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R27 stale 200 queue ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R27 stale 200 queue ${now}`);

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    releaseEnable1();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().pausedInTab)).toBe(true);
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);

    releasePause2();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(baseRev + 3);
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await page.unroute('**/api/settings');
    await page.close();
  }
  {
    // 4b: Pause receives temp SSE confirmation -> click Enable -> queue Retry Pause -> original Pause 500 arrives early -> Retry Pause rev 4 superseded by rev 5 Enable leaves tab enabled.
    const page = await context.newPage();
    await page.bringToFront();
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let postCount = 0;
    let mut1 = '';
    let releasePause1;
    const pause1Gate = new Promise((r) => { releasePause1 = r; });
    let pause1Started;
    const pause1StartedPromise = new Promise((r) => { pause1Started = r; });
    let releaseEnable2;
    const enable2Gate = new Promise((r) => { releaseEnable2 = r; });
    let enable2Started;
    const enable2StartedPromise = new Promise((r) => { enable2Started = r; });
    let releaseRetry3;
    const retry3Gate = new Promise((r) => { releaseRetry3 = r; });
    let retry3Started;
    const retry3StartedPromise = new Promise((r) => { retry3Started = r; });

    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        postCount += 1;
        const body = route.request().postDataJSON();
        const mutId = body?.read_receipts?.mutation_id || '';
        if (postCount === 1) {
          mut1 = mutId;
          pause1Started();
          await pause1Gate;
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
            }),
          });
          return;
        }
        if (postCount === 2) {
          enable2Started();
          await enable2Gate;
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              read_receipts: { global_default: true, revision: baseRev + 2, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: mutId },
            }),
          });
          return;
        }
        retry3Started();
        await retry3Gate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            read_receipts: { global_default: false, revision: baseRev + 3, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: mutId },
          }),
        });
        return;
      }
      await route.continue();
    });

    await page.locator('#read-receipts-btn').click(); // Pause #1
    await pause1StartedPromise;
    await page.evaluate(({ inst, rev, mutId }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: rev, instance_id: inst, temporary_pause: true, last_mutation_id: mutId },
      });
    }, { inst: snap.instance_id, rev: baseRev + 1, mutId: mut1 });

    await expect(page.locator('#read-receipts-retry-bar')).toBeVisible();
    await page.locator('#read-receipts-btn').click(); // Enable #2
    await enable2StartedPromise;
    await page.locator('#read-receipts-retry-btn').click(); // Queue Retry Pause #3

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    releasePause1();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    releaseEnable2();
    await retry3StartedPromise;
    await page.evaluate(({ inst, rev }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: rev, instance_id: inst, temporary_pause: false },
      });
    }, { inst: snap.instance_id, rev: baseRev + 4 });
    releaseRetry3();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq + 2);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: baseRev + 4,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R27-5) Delayed pre-click rev-2 Off status does not resurrect failure after genuine rev-3 On Enable, and deferred visibility check still dispatches once pre-click settles.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);
    const offRev = baseRev + 1;
    const onRev = baseRev + 2;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let releasePreStatus;
    const preStatusGate = new Promise((r) => { releasePreStatus = r; });
    let preStatusStarted;
    const preStatusStartedPromise = new Promise((r) => { preStatusStarted = r; });
    let preStatusDone = 0;
    let preStatusCount = 0;
    await page.route('**/api/status', async (route) => {
      if (phase === 'idle') {
        await route.continue();
        return;
      }
      if (phase === 'pre-click') {
        preStatusCount += 1;
        preStatusStarted();
        await preStatusGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            ...baseStatus,
            connected: true,
            read_receipts: { global_default: false, revision: offRev, instance_id: snap.instance_id, temporary_pause: false },
          }),
        });
        preStatusDone += 1;
        return;
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await preStatusStartedPromise;
    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    phase = 'post-click';
    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    await page.evaluate(({ base, inst, revOff, revOn }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: false, revision: revOff, instance_id: inst, temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: revOn, instance_id: inst, temporary_pause: false },
      });
    }, { base: baseStatus, inst: snap.instance_id, revOff: offRev, revOn: onRev });

    const r27_5Now = Date.now() + 97500;
    const r27_5Msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R27-5 deferred receipt ${r27_5Now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: r27_5Now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R27-5 deferred receipt ${r27_5Now}`);
    // Let the 80ms visibility timer fire while pre-click status is still pending so dispatch is deferred.
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(r27_5Msg.v2_message_id);

    releasePreStatus();
    await expect.poll(() => preStatusDone).toBe(preStatusCount);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().preClickKnownRev)).toBe(offRev);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: onRev,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await expect.poll(() => askedMessageIDs(captured)).toContain(r27_5Msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R27-6) Instance A confirms durable/temp Pause at rev 2 then enables at rev 3; Instance B restarts at rev 1 On before Pause abort -> stays enabled.
  for (const tempConfirm of [false, true]) {
    const page = await context.newPage();
    await page.bringToFront();
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let mutId = '';
    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        mutId = body?.read_receipts?.mutation_id || '';
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    await page.evaluate(({ instA, rev2, rev3, mId, isTemp, instB }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: rev2, instance_id: instA, temporary_pause: isTemp, last_mutation_id: mId },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: rev3, instance_id: instA, temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: instB, temporary_pause: false },
      });
    }, { instA: snap.instance_id, rev2: baseRev + 1, rev3: baseRev + 2, mId: mutId, isTemp: tempConfirm, instB: `r27-restart-${tempConfirm}` });

    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: `r27-restart-${tempConfirm}`,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R27-7) Delayed Pause HTTP 200 (or abort) after A rev 4 temp Off -> B rev 1 On -> B rev 2 durable Off -> B rev 3 On recovers cleanly, whereas skipping durable Off stays paused.
  for (const variant of [
    { name: 'http200-durable-off', settleKind: 'http200', durableOff: true },
    { name: 'abort-durable-off', settleKind: 'abort', durableOff: true },
    { name: 'abort-no-durable-off', settleKind: 'abort', durableOff: false },
  ]) {
    const page = await context.newPage();
    await page.bringToFront();
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let mutId = '';
    let releasePause;
    const pauseGate = new Promise((r) => { releasePause = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON();
        mutId = body?.read_receipts?.mutation_id || '';
        pauseStarted();
        await pauseGate;
        if (variant.settleKind === 'abort') {
          await route.abort('failed');
        } else {
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              read_receipts: { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: mutId },
            }),
          });
        }
        return;
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    await page.evaluate(({ instA, revTemp, instB, durableOff }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: revTemp, instance_id: instA, temporary_pause: true },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: instB, temporary_pause: false },
      });
      if (durableOff) {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: 2, instance_id: instB, temporary_pause: false },
        });
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 3, instance_id: instB, temporary_pause: false },
        });
      } else {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 2, instance_id: instB, temporary_pause: false },
        });
      }
    }, { instA: snap.instance_id, revTemp: baseRev + 3, instB: `r27-recovery-${variant.name}`, durableOff: variant.durableOff });

    releasePause();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: `r27-recovery-${variant.name}`,
      revision: variant.durableOff ? 3 : 2,
      globalDefault: true,
      pausedInTab: !variant.durableOff,
      failedPauseInTab: !variant.durableOff,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', variant.durableOff ? 'true' : 'false');
    await page.unroute('**/api/settings');
    await page.close();
  }
});

test('retains reversible pause protection across multi-preclick, intermediate snapshots, and restarts (Round 28 P1)', async ({ context, request }) => {
  test.setTimeout(90000);

  // (R28-1) Two delayed pre-click responses (rev 2 Off then rev 3 On): first response must not release dispatch protection before the second settles.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let preReqIdx = 0;
    const releasePre = [];
    const preDone = [false, false];
    let twoStarted;
    const twoStartedPromise = new Promise((r) => { twoStarted = r; });
    await page.route('**/api/status', async (route) => {
      if (phase === 'pre-click') {
        const idx = preReqIdx++;
        if (idx < 2) {
          const p = new Promise((r) => { releasePre[idx] = r; });
          if (idx === 1) twoStarted();
          await p;
          const revOffset = idx === 0 ? 1 : 2;
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              connected: true,
              read_receipts: {
                global_default: idx === 1,
                revision: baseRev + revOffset,
                instance_id: snap.instance_id,
                temporary_pause: false,
              },
            }),
          });
          preDone[idx] = true;
          return;
        }
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await twoStartedPromise;

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    phase = 'post-click';
    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    await page.evaluate(({ inst, revOff, revOn }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: revOff, instance_id: inst, temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: revOn, instance_id: inst, temporary_pause: false },
      });
    }, { inst: snap.instance_id, revOff: baseRev + 1, revOn: baseRev + 2 });

    const now = Date.now() + 98100;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R28-1 two-preclick ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R28-1 two-preclick ${now}`);

    // Settle rev 2 Off first, wait past visibility check, then settle rev 3 On.
    releasePre[0]();
    await expect.poll(() => preDone[0]).toBe(true);
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);

    releasePre[1]();
    await expect.poll(() => preDone[1]).toBe(true);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R28-2) Subsequent snapshots (post-click status rev 3 On or SSE 2 Off -> 3 On -> 4 Off -> 5 On) do not erase reversible restoration evidence.
  for (const variant of ['post-click-status', 'oscillating-sse']) {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);
    const targetRev = variant === 'post-click-status' ? baseRev + 2 : baseRev + 4;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let releasePre;
    const preGate = new Promise((r) => { releasePre = r; });
    let preStarted;
    const preStartedPromise = new Promise((r) => { preStarted = r; });
    let preDone = false;
    await page.route('**/api/status', async (route) => {
      if (phase === 'pre-click') {
        phase = 'pre-captured';
        preStarted();
        await preGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: targetRev, instance_id: snap.instance_id, temporary_pause: false },
          }),
        });
        preDone = true;
        return;
      }
      if (phase === 'post-status') {
        phase = 'idle';
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: targetRev, instance_id: snap.instance_id, temporary_pause: false },
          }),
        });
        return;
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await preStartedPromise;
    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    if (variant === 'post-click-status') {
      await page.evaluate(({ inst, revOff }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: revOff, instance_id: inst, temporary_pause: false },
        });
      }, { inst: snap.instance_id, revOff: baseRev + 1 });
      phase = 'post-status';
      await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
      await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().revision)).toBe(targetRev);
    } else {
      await page.evaluate(({ inst, b }) => {
        for (const [offset, g] of [[1, false], [2, true], [3, false], [4, true]]) {
          window.__openMessageTestHooks.applyAppStatus({
            connected: true,
            read_receipts: { global_default: g, revision: b + offset, instance_id: inst, temporary_pause: false },
          });
        }
      }, { inst: snap.instance_id, b: baseRev });
    }

    const now = Date.now() + (variant === 'post-click-status' ? 98200 : 98250);
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R28-2 ${variant} ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R28-2 ${variant} ${now}`);
    await page.waitForTimeout(120);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);

    releasePre();
    await expect.poll(() => preDone).toBe(true);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R28-3) Restart A -> B1 On preserves unresolved old-instance evidence so delayed A rev 3 On restores Pause without reverting instanceId.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const revA3 = Number(snap.revision || 1) + 2;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let releasePre;
    const preGate = new Promise((r) => { releasePre = r; });
    let preStarted;
    const preStartedPromise = new Promise((r) => { preStarted = r; });
    let preDone = false;
    await page.route('**/api/status', async (route) => {
      if (phase === 'pre-click') {
        phase = 'idle';
        preStarted();
        await preGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            connected: true,
            read_receipts: { global_default: true, revision: revA3, instance_id: snap.instance_id, temporary_pause: false },
          }),
        });
        preDone = true;
        return;
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await preStartedPromise;
    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    await page.evaluate(({ instA, rA3 }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: rA3, instance_id: instA, temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r28-3-inst-b', temporary_pause: false },
      });
    }, { instA: snap.instance_id, rA3: revA3 });

    const now = Date.now() + 98300;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R28-3 restart-preclick ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R28-3 restart-preclick ${now}`);
    await page.waitForTimeout(120);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);

    releasePre();
    await expect.poll(() => preDone).toBe(true);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r28-3-inst-b',
      revision: 1,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R28-4) Replacement-instance recovery (A1 -> B1 -> B3 On) obeys pre-click protection when Abort happens before delayed pre-click B3 On.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let preReqIdx = 0;
    const releasePre = [];
    const preDone = [false, false];
    let twoStarted;
    const twoStartedPromise = new Promise((r) => { twoStarted = r; });
    await page.route('**/api/status', async (route) => {
      if (phase === 'pre-click') {
        const idx = preReqIdx++;
        if (idx < 2) {
          const p = new Promise((r) => { releasePre[idx] = r; });
          if (idx === 1) twoStarted();
          await p;
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              connected: true,
              read_receipts: { global_default: true, revision: idx === 0 ? 1 : 3, instance_id: 'r28-4-inst-b', temporary_pause: false },
            }),
          });
          preDone[idx] = true;
          return;
        }
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await twoStartedPromise;

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    phase = 'post-click';

    await page.evaluate(() => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r28-4-inst-b', temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 3, instance_id: 'r28-4-inst-b', temporary_pause: false },
      });
    });

    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    const now = Date.now() + 98400;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R28-4 repl-preclick ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R28-4 repl-preclick ${now}`);
    releasePre[0]();
    await expect.poll(() => preDone[0]).toBe(true);
    await page.waitForTimeout(120);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);

    releasePre[1]();
    await expect.poll(() => preDone[1]).toBe(true);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r28-4-inst-b',
      revision: 3,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R28-5) Independent temporary opt-out at A4 stays paused across B1 On -> Abort/500/A2-200 -> B2 On (in both orders).
  for (const variant of [
    { name: 'abort-then-b2', settle: 'abort', b2First: false },
    { name: '500-then-b2', settle: '500', b2First: false },
    { name: 'b2-then-200', settle: '200', b2First: true },
  ]) {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let mutId = '';
    let releasePause;
    const pauseGate = new Promise((r) => { releasePause = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        mutId = route.request().postDataJSON()?.read_receipts?.mutation_id || '';
        pauseStarted();
        await pauseGate;
        if (variant.settle === 'abort') {
          await route.abort('failed');
        } else if (variant.settle === '500') {
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
            }),
          });
        } else {
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              read_receipts: { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: mutId },
            }),
          });
        }
        return;
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    await page.evaluate(({ instA, revTemp, instB, b2First }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: revTemp, instance_id: instA, temporary_pause: true },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: instB, temporary_pause: false },
      });
      if (b2First) {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 2, instance_id: instB, temporary_pause: false },
        });
      }
    }, { instA: snap.instance_id, revTemp: baseRev + 3, instB: `r28-5-${variant.name}`, b2First: variant.b2First });

    releasePause();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    if (!variant.b2First) {
      await page.evaluate(({ instB }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 2, instance_id: instB, temporary_pause: false },
        });
      }, { instB: `r28-5-${variant.name}` });
    }

    const now = Date.now() + 98500;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R28-5 ${variant.name} ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R28-5 ${variant.name} ${now}`);
    await page.waitForTimeout(140);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: `r28-5-${variant.name}`,
      globalDefault: true,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/settings');
    await page.close();
  }
});

test('reconciles explicit Enable, confirmed temp Pause, multi-restart supersession, and lost-ack queued Enable 409 retry (Round 28 P2)', async ({ context, request }) => {
  test.setTimeout(90000);

  // (R28-7) Explicit Enable confirmed via SSE with exact mutation_id clears preserved temporary Pause even if Enable HTTP aborts + fallback GET sees the same mutation.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    await page.evaluate(({ instA, revTemp }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: revTemp, instance_id: instA, temporary_pause: true },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r28-7-inst-b', temporary_pause: false },
      });
    }, { instA: snap.instance_id, revTemp: baseRev + 1 });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

    let enableMutId = '';
    let releaseEnable;
    const enableGate = new Promise((r) => { releaseEnable = r; });
    let enableStarted;
    const enableStartedPromise = new Promise((r) => { enableStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        enableMutId = route.request().postDataJSON()?.read_receipts?.mutation_id || '';
        enableStarted();
        await enableGate;
        await route.abort('failed');
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          read_receipts: { global_default: true, revision: 2, instance_id: 'r28-7-inst-b', temporary_pause: false, last_mutation_id: enableMutId },
        }),
      });
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await enableStartedPromise;
    await page.evaluate(({ mutId }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 2, instance_id: 'r28-7-inst-b', temporary_pause: false, last_mutation_id: mutId },
      });
    }, { mutId: enableMutId });

    releaseEnable();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r28-7-inst-b',
      revision: 2,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    const now = Date.now() + 98700;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R28-7 explicit-enable ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect.poll(() => askedMessageIDs(captured)).toContain(msg.v2_message_id);
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R28-8) Confirmed originating temporary Pause recovers across B1 -> B3 -> 500/abort and B1 -> 500 -> B3.
  for (const variant of ['b1-b3-500', 'b1-b3-abort', 'b1-500-b3']) {
    const page = await context.newPage();
    await page.bringToFront();
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let mutId = '';
    let releasePause;
    const pauseGate = new Promise((r) => { releasePause = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        mutId = route.request().postDataJSON()?.read_receipts?.mutation_id || '';
        pauseStarted();
        await pauseGate;
        if (variant === 'b1-b3-abort') {
          await route.abort('failed');
        } else {
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
            }),
          });
        }
        return;
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    await page.evaluate(({ instA, rev2, mId, instB, sendB3BeforeSettle }) => {
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: false, revision: rev2, instance_id: instA, temporary_pause: true, last_mutation_id: mId },
      });
      window.__openMessageTestHooks.applyAppStatus({
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: instB, temporary_pause: false },
      });
      if (sendB3BeforeSettle) {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 3, instance_id: instB, temporary_pause: false },
        });
      }
    }, { instA: snap.instance_id, rev2: baseRev + 1, mId: mutId, instB: `r28-8-${variant}`, sendB3BeforeSettle: variant !== 'b1-500-b3' });

    releasePause();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    if (variant === 'b1-500-b3') {
      await page.evaluate(({ instB }) => {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 3, instance_id: instB, temporary_pause: false },
        });
      }, { instB: `r28-8-${variant}` });
    }
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: `r28-8-${variant}`,
      revision: 3,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R28-9) Supersession across restarts: (a) miss A2 temp SSE -> A3 Enable -> B1 On -> A2 500; (b) confirm A2 durable -> B1 Off + B2 Enable -> C1 On -> abort.
  for (const variant of ['a3-b1-500', 'b2-c1-abort']) {
    const page = await context.newPage();
    await page.bringToFront();
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let mutId = '';
    let releasePause;
    const pauseGate = new Promise((r) => { releasePause = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        mutId = route.request().postDataJSON()?.read_receipts?.mutation_id || '';
        pauseStarted();
        await pauseGate;
        if (variant === 'b2-c1-abort') {
          await route.abort('failed');
        } else {
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({
              error: 'persist failed',
              read_receipts: { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
            }),
          });
        }
        return;
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    await page.evaluate(({ instA, b, mId, variant }) => {
      if (variant === 'a3-b1-500') {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: b + 2, instance_id: instA, temporary_pause: false },
        });
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 1, instance_id: 'r28-9a-inst-b', temporary_pause: false },
        });
      } else {
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: b + 1, instance_id: instA, temporary_pause: false, last_mutation_id: mId },
        });
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: false, revision: 1, instance_id: 'r28-9b-inst-b', temporary_pause: false },
        });
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 2, instance_id: 'r28-9b-inst-b', temporary_pause: false },
        });
        window.__openMessageTestHooks.applyAppStatus({
          connected: true,
          read_receipts: { global_default: true, revision: 1, instance_id: 'r28-9b-inst-c', temporary_pause: false },
        });
      }
    }, { instA: snap.instance_id, b: baseRev, mId: mutId, variant });

    releasePause();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: variant === 'a3-b1-500' ? 'r28-9a-inst-b' : 'r28-9b-inst-c',
      revision: 1,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R28-10) Lost Pause ack reconciles predecessor or performs bounded 409 retry when matching predecessor mutation ID, while external Pause still supersedes Enable.
  for (const variant of [
    { name: '409-retry-match', preGetRev: 'old', fallbackMut: 'own', expectEnabled: true },
    { name: 'pre-get-match', preGetRev: 'committed', fallbackMut: 'own', expectEnabled: true },
    { name: 'external-supersede', preGetRev: 'old', fallbackMut: 'external', expectEnabled: false },
  ]) {
    const page = await context.newPage();
    await page.bringToFront();
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let pauseMutId = '';
    let postCount = 0;
    let releasePause;
    const pauseGate = new Promise((r) => { releasePause = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    const enableRevsSeen = [];
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        postCount += 1;
        const body = route.request().postDataJSON();
        if (postCount === 1) {
          pauseMutId = body?.read_receipts?.mutation_id || '';
          pauseStarted();
          await pauseGate;
          await route.abort('failed');
          return;
        }
        enableRevsSeen.push(body?.read_receipts?.expected_revision);
        if (body?.read_receipts?.expected_revision === baseRev) {
          await route.fulfill({
            status: 409,
            contentType: 'application/json',
            body: JSON.stringify({ error: 'conflict' }),
          });
          return;
        }
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            read_receipts: {
              global_default: true,
              revision: baseRev + 2,
              instance_id: snap.instance_id,
              temporary_pause: false,
              last_mutation_id: body?.read_receipts?.mutation_id || '',
            },
          }),
        });
        return;
      }
      const committedMut = variant.fallbackMut === 'own' ? pauseMutId : 'external-other-tab';
      const returnCommitted = variant.preGetRev === 'committed' || enableRevsSeen.length > 0;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          read_receipts: returnCommitted
            ? { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: committedMut }
            : { global_default: true, revision: baseRev, instance_id: snap.instance_id, temporary_pause: false },
        }),
      });
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click(); // Pause
    await pauseStartedPromise;
    await page.locator('#read-receipts-btn').click(); // Queued Enable
    releasePause();

    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq + 1);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: variant.expectEnabled ? baseRev + 2 : baseRev + 1,
      globalDefault: variant.expectEnabled,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', variant.expectEnabled ? 'true' : 'false');
    if (variant.name === '409-retry-match') {
      expect(enableRevsSeen).toEqual([baseRev, baseRev + 1]);
    } else if (variant.name === 'pre-get-match') {
      expect(enableRevsSeen).toEqual([baseRev + 1]);
    } else {
      expect(enableRevsSeen).toEqual([baseRev]);
    }
    await page.unroute('**/api/settings');
    await page.close();
  }
});

test('prevents unintended receipt submission across 409 restart, cross-instance pre-click, second temp pause, and rejected Enable (Round 29 P1)', async ({ context, request }) => {
  test.setTimeout(90000);

  // (R29-1) Restart A -> B1 On before Pause 409 (identifying A3 On) arrives preserves conflict failure and stays paused.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const revA3 = Number(snap.revision || 1) + 2;

    let release409;
    const gate409 = new Promise((r) => { release409 = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await gate409;
        await route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'conflict',
            read_receipts: { global_default: true, revision: revA3, instance_id: snap.instance_id, temporary_pause: false },
          }),
        });
        return;
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;

    await page.evaluate(({ base, instA, rA3 }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: rA3, instance_id: instA, temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r29-1-inst-b', temporary_pause: false },
      });
    }, { base: baseStatus, instA: snap.instance_id, rA3: revA3 });

    release409();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r29-1-inst-b',
      revision: 1,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

    const now = Date.now() + 99100;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R29-1 restart-409 ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R29-1 restart-409 ${now}`);
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R29-2) Delayed A3 On SSE followed by B1 On and B3 On does not defeat replacement-instance pre-click B1/B3 protection.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const revA3 = Number(snap.revision || 1) + 2;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let preIdx = 0;
    const releasePre = [];
    const preDone = [false, false];
    let twoStarted;
    const twoStartedPromise = new Promise((r) => { twoStarted = r; });
    await page.route('**/api/status', async (route) => {
      if (phase === 'pre-click') {
        const idx = preIdx++;
        if (idx < 2) {
          const gate = new Promise((r) => { releasePre[idx] = r; });
          if (idx === 1) twoStarted();
          await gate;
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            body: JSON.stringify({
              ...baseStatus,
              connected: true,
              read_receipts: { global_default: true, revision: idx === 0 ? 1 : 3, instance_id: 'r29-2-inst-b', temporary_pause: false },
            }),
          });
          preDone[idx] = true;
          return;
        }
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await twoStartedPromise;

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    phase = 'post-click';
    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    await page.evaluate(({ base, instA, rA3 }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: rA3, instance_id: instA, temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r29-2-inst-b', temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 3, instance_id: 'r29-2-inst-b', temporary_pause: false },
      });
    }, { base: baseStatus, instA: snap.instance_id, rA3: revA3 });

    const now = Date.now() + 99200;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R29-2 cross-inst-preclick ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R29-2 cross-inst-preclick ${now}`);

    releasePre[0]();
    await expect.poll(() => preDone[0]).toBe(true);
    releasePre[1]();
    await expect.poll(() => preDone[1]).toBe(true);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r29-2-inst-b',
      revision: 3,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R29-3) Second independent temporary opt-out replaces preserved origin mutation ID so C1 -> C2 On stays paused.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        const mutId = route.request().postDataJSON()?.read_receipts?.mutation_id || '';
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
          }),
        });
        return;
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    await page.evaluate(({ base }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r29-3-inst-b', temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: false, revision: 2, instance_id: 'r29-3-inst-b', temporary_pause: true },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r29-3-inst-c', temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 2, instance_id: 'r29-3-inst-c', temporary_pause: false },
      });
    }, { base: baseStatus });

    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r29-3-inst-c',
      revision: 2,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    const now = Date.now() + 99300;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R29-3 second-temp-optout ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R29-3 second-temp-optout ${now}`);
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R29-4) Rejected Enable (409 + fallback GET showing superseding A3 temporary Pause) retires outstanding Enable before B1 On restart.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const revA2 = Number(snap.revision || 1) + 1;
    const revA3 = revA2 + 1;

    await page.evaluate(({ base, instA, rA2 }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: false, revision: rA2, instance_id: instA, temporary_pause: true },
      });
    }, { base: baseStatus, instA: snap.instance_id, rA2: revA2 });

    const supersedingSnap = {
      global_default: false,
      revision: revA3,
      instance_id: snap.instance_id,
      temporary_pause: true,
      last_mutation_id: 'other-tab-pause',
    };
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        await route.fulfill({
          status: 409,
          contentType: 'application/json',
          body: JSON.stringify({ error: 'conflict', read_receipts: supersedingSnap }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ read_receipts: supersedingSnap }),
      });
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    await page.evaluate(({ base }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r29-4-inst-b', temporary_pause: false },
      });
    }, { base: baseStatus });

    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r29-4-inst-b',
      revision: 1,
      pausedInTab: true,
      failedPauseInTab: true,
    });
    const now = Date.now() + 99400;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R29-4 rejected-enable ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect(page.locator('#messages-area')).toContainText(`R29-4 rejected-enable ${now}`);
    await page.waitForTimeout(140);
    expect(askedMessageIDs(captured)).not.toContain(msg.v2_message_id);
    await page.unroute('**/api/settings');
    await page.close();
  }
});

test('reconciles late old-instance pre-click after B2 Enable, duplicate temp-pause status, late explicit Enable SSE, and predecessor SSE retry (Round 29 P2)', async ({ context, request }) => {
  test.setTimeout(90000);

  // (R29-5) Delayed A3 pre-click status arriving after genuine B2 On Enable does not re-pause the tab.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const revA3 = Number(snap.revision || 1) + 2;

    let releaseAbort;
    const abortGate = new Promise((r) => { releaseAbort = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        pauseStarted();
        await abortGate;
        await route.abort('failed');
        return;
      }
      await route.continue();
    });

    let phase = 'idle';
    let releasePre;
    const preGate = new Promise((r) => { releasePre = r; });
    let preStarted;
    const preStartedPromise = new Promise((r) => { preStarted = r; });
    let preDone = false;
    await page.route('**/api/status', async (route) => {
      if (phase === 'pre-click') {
        phase = 'idle';
        preStarted();
        await preGate;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            ...baseStatus,
            connected: true,
            read_receipts: { global_default: true, revision: revA3, instance_id: snap.instance_id, temporary_pause: false },
          }),
        });
        preDone = true;
        return;
      }
      await route.continue();
    });

    phase = 'pre-click';
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await preStartedPromise;
    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    releaseAbort();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    await page.evaluate(({ base, instA, rA3 }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: rA3, instance_id: instA, temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r29-5-inst-b', temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 2, instance_id: 'r29-5-inst-b', temporary_pause: false },
      });
    }, { base: baseStatus, instA: snap.instance_id, rA3: revA3 });

    releasePre();
    await expect.poll(() => preDone).toBe(true);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r29-5-inst-b',
      revision: 2,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    const now = Date.now() + 99500;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R29-5 late-old-preclick ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect.poll(() => askedMessageIDs(captured)).toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R29-6) Duplicate A2 temporary Pause status after HTTP settlement preserves mutation identity across B1 On -> B3 On.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const revA2 = Number(snap.revision || 1) + 1;

    let mutId = '';
    let release500;
    const gate500 = new Promise((r) => { release500 = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        mutId = route.request().postDataJSON()?.read_receipts?.mutation_id || '';
        pauseStarted();
        await gate500;
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({
            error: 'persist failed',
            read_receipts: { global_default: false, revision: revA2, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
          }),
        });
        return;
      }
      await route.continue();
    });

    let dupStatus = false;
    let statusFulfilled = false;
    await page.route('**/api/status', async (route) => {
      if (dupStatus) {
        dupStatus = false;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            ...baseStatus,
            connected: true,
            read_receipts: { global_default: false, revision: revA2, instance_id: snap.instance_id, temporary_pause: true, last_mutation_id: mutId },
          }),
        });
        statusFulfilled = true;
        return;
      }
      await route.continue();
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    await page.evaluate(({ base, instA, rA2, mId }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: false, revision: rA2, instance_id: instA, temporary_pause: true, last_mutation_id: mId },
      });
    }, { base: baseStatus, instA: snap.instance_id, rA2: revA2, mId: mutId });

    release500();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    dupStatus = true;
    await page.evaluate(() => window.__openMessageTestHooks.reconnectEventStream());
    await expect.poll(() => statusFulfilled).toBe(true);

    await page.evaluate(({ base }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r29-6-inst-b', temporary_pause: false },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 3, instance_id: 'r29-6-inst-b', temporary_pause: false },
      });
    }, { base: baseStatus });

    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r29-6-inst-b',
      revision: 3,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    const now = Date.now() + 99600;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R29-6 dup-temp-status ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect.poll(() => askedMessageIDs(captured)).toContain(msg.v2_message_id);
    await page.unroute('**/api/status');
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R29-7) Explicit Enable SSE confirmation arriving after Enable abort + fallback GET B1 clears preserved temporary Pause.
  {
    const page = await context.newPage();
    await page.bringToFront();
    const captured = await captureReadReceiptRequests(page);
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    await openConversation(page, 'Lisa Rodriguez');
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const revA2 = Number(snap.revision || 1) + 1;

    await page.evaluate(({ base, instA, rA2 }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: false, revision: rA2, instance_id: instA, temporary_pause: true },
      });
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 1, instance_id: 'r29-7-inst-b', temporary_pause: false },
      });
    }, { base: baseStatus, instA: snap.instance_id, rA2: revA2 });

    let enableMutId = '';
    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        enableMutId = route.request().postDataJSON()?.read_receipts?.mutation_id || '';
        await route.abort('failed');
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          read_receipts: { global_default: true, revision: 1, instance_id: 'r29-7-inst-b', temporary_pause: false },
        }),
      });
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq);

    await page.evaluate(({ base, mId }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: true, revision: 2, instance_id: 'r29-7-inst-b', temporary_pause: false, last_mutation_id: mId },
      });
    }, { base: baseStatus, mId: enableMutId });

    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      instanceId: 'r29-7-inst-b',
      revision: 2,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    const now = Date.now() + 99700;
    const msg = await postSyntheticMessage(request, {
      conversation_id: 'conv5',
      body: `R29-7 late-enable-sse ${now}`,
      sender_name: 'Lisa Rodriguez',
      sender_number: '+12025550109',
      timestamp_ms: now,
    });
    await expect.poll(() => askedMessageIDs(captured)).toContain(msg.v2_message_id);
    await page.unroute('**/api/settings');
    await page.close();
  }

  // (R29-8) Predecessor A2 Pause SSE arriving while Enable fallback GET is in flight does not invalidate bounded 409 retry.
  {
    const page = await context.newPage();
    await page.bringToFront();
    await page.goto('/');
    await setLocalReadReceipts(page, true);
    const baseStatus = await (await request.get('/api/status')).json();
    const snap = (await (await request.get('/api/settings')).json()).read_receipts;
    const baseRev = Number(snap.revision || 1);

    let pauseMutId = '';
    let postCount = 0;
    let getCount = 0;
    let releasePause;
    const pauseGate = new Promise((r) => { releasePause = r; });
    let pauseStarted;
    const pauseStartedPromise = new Promise((r) => { pauseStarted = r; });
    let releaseFallbackGet;
    const fallbackGetGate = new Promise((r) => { releaseFallbackGet = r; });
    let fallbackGetStarted;
    const fallbackGetStartedPromise = new Promise((r) => { fallbackGetStarted = r; });
    const enableRevsSeen = [];

    await page.route('**/api/settings', async (route) => {
      if (route.request().method() === 'POST') {
        postCount += 1;
        const body = route.request().postDataJSON();
        if (postCount === 1) {
          pauseMutId = body?.read_receipts?.mutation_id || '';
          pauseStarted();
          await pauseGate;
          await route.abort('failed');
          return;
        }
        enableRevsSeen.push(body?.read_receipts?.expected_revision);
        if (body?.read_receipts?.expected_revision === baseRev) {
          await route.fulfill({
            status: 409,
            contentType: 'application/json',
            body: JSON.stringify({ error: 'conflict' }),
          });
          return;
        }
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            read_receipts: {
              global_default: true,
              revision: baseRev + 2,
              instance_id: snap.instance_id,
              temporary_pause: false,
              last_mutation_id: body?.read_receipts?.mutation_id || '',
            },
          }),
        });
        return;
      }
      getCount += 1;
      if (getCount === 1) {
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            read_receipts: { global_default: true, revision: baseRev, instance_id: snap.instance_id, temporary_pause: false },
          }),
        });
        return;
      }
      fallbackGetStarted();
      await fallbackGetGate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          read_receipts: { global_default: false, revision: baseRev + 1, instance_id: snap.instance_id, temporary_pause: false, last_mutation_id: pauseMutId },
        }),
      });
    });

    const beforeSeq = await page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq);
    await page.locator('#read-receipts-btn').click();
    await pauseStartedPromise;
    await page.locator('#read-receipts-btn').click();
    releasePause();
    await fallbackGetStartedPromise;

    await page.evaluate(({ base, instA, rA2, mId }) => {
      window.__openMessageTestHooks.applyAppStatus({
        ...base,
        connected: true,
        read_receipts: { global_default: false, revision: rA2, instance_id: instA, temporary_pause: false, last_mutation_id: mId },
      });
    }, { base: baseStatus, instA: snap.instance_id, rA2: baseRev + 1, mId: pauseMutId });

    releaseFallbackGet();
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState().mutationCompletedSeq)).toBeGreaterThan(beforeSeq + 1);
    await expect.poll(async () => page.evaluate(() => window.__openMessageTestHooks.readReceiptState())).toMatchObject({
      revision: baseRev + 2,
      globalDefault: true,
      pausedInTab: false,
      failedPauseInTab: false,
    });
    expect(enableRevsSeen).toEqual([baseRev, baseRev + 1]);
    await page.unroute('**/api/settings');
    await page.close();
  }
});
});

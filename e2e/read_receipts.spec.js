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

async function saveReadReceipts(request, enabled) {
  const res = await request.post('/api/settings', { data: { read_receipts: { global_default: enabled } } });
  expect(res.ok()).toBe(true);
}

// Changes the server's setting from outside the page, as another tab would, and waits for the page to show it.
async function setReadReceipts(page, enabled) {
  await saveReadReceipts(page.request, enabled);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', enabled ? 'true' : 'false');
}

// Fails every change before it reaches the server. Reads still work.
async function refuseReadReceiptChanges(page) {
  await page.route('**/api/settings', route => (route.request().method() === 'POST'
    ? route.fulfill({ status: 500, json: { error: 'persist read receipt settings: disk full' } })
    : route.continue()));
}

// From its next load on, the page gets an event stream that never says anything.
async function silenceEventStream(page) {
  await page.addInitScript(() => {
    window.EventSource = class extends EventTarget { close() {} };
  });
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

  await saveReadReceipts(request, false);

  await page.goto('/');
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  await request.delete('/_e2e/read-receipts');
});

// Every spec file shares one server, so leave the switch off for the next test.
test.afterEach(async ({ request }) => {
  await saveReadReceipts(request, false);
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
  await setReadReceipts(page, true);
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
  await setReadReceipts(page, false);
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

  await setReadReceipts(page, true);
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
  await setReadReceipts(page, false);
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

  await setReadReceipts(page, true);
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

  await setReadReceipts(page, true);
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
  await setReadReceipts(page, true);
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

test('the server keeps the switch: a change shows in another tab and survives a reload', async ({ context, page, request }) => {
  const baseTS = Date.now() + 40000;
  const pageB = await context.newPage();
  const capturedB = await captureReadReceiptRequests(pageB);
  await pageB.goto(page.url());
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');

  // Enable in Tab A -> Tab B hears it from the server.
  await page.bringToFront();
  await page.locator('#read-receipts-btn').click();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
  await expect(pageB.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');

  // Turn off in Tab A -> Tab B follows and makes 0 requests.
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

  // Reloading Tab A keeps the setting; switch to Sarah Chen before re-enabling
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

  await setReadReceipts(page, true);
  await page.waitForTimeout(250);
  expect(askedMessageIDs(captured)).not.toContain(peekMsg.v2_message_id);
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);

  // Scroll down so the middle half of the line is inside #messages-area -> receipt is sent.
  await page.locator('#messages-area').evaluate((el) => { el.scrollTop = el.scrollHeight; });
  await expect.poll(() => askedMessageIDs(captured)).toContain(peekMsg.v2_message_id);
  expect(askedSourceIDs(captured)).toContain(peekMsg.source_id);
});

test('turning off aborts a receipt request in progress', async ({ page, request }) => {
  const baseTS = Date.now() + 60000;
  const inflightMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `In-flight abort check ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS,
  });
  const asksForIt = req => req.url().endsWith('/api/read-receipts')
    && askedMessageIDs([req.postDataJSON()]).includes(inflightMsg.v2_message_id);

  // Hold /api/read-receipts open, enable and open the conversation.
  let releaseRoute;
  const routeGate = new Promise(resolve => { releaseRoute = resolve; });
  await page.route('**/api/read-receipts', async (route) => {
    await routeGate;
    await route.abort().catch(() => {});
  });
  const asked = page.waitForRequest(asksForIt);
  await setReadReceipts(page, true);
  await openConversation(page, 'Lisa Rodriguez');
  await asked;

  const button = page.locator('#read-receipts-btn');
  const aborted = page.waitForEvent('requestfailed', asksForIt);
  await button.click();
  expect((await aborted).failure()?.errorText).toContain('ERR_ABORTED');
  await expect(button).toHaveAttribute('aria-pressed', 'false');
  releaseRoute();
});

test('a failed Off shows an error and leaves the switch on', async ({ page }) => {
  const button = page.locator('#read-receipts-btn');
  await setReadReceipts(page, true);

  // The change fails and reads get no answer, so nothing corrects what the button shows.
  await page.route('**/api/settings', (route) => {
    if (route.request().method() === 'POST') return route.abort();
  });
  await button.click();
  await expect(page.locator('#thread-feedback')).toHaveText("Couldn't confirm the change to read receipts. Check the button before you try again.");
  await expect(page.locator('#thread-feedback')).toHaveAttribute('data-tone', 'error');
  await expect(button).toBeEnabled();
  await expect(button).toHaveAttribute('aria-pressed', 'true');

  await page.unroute('**/api/settings');
  await page.reload();
  await expect(button).toHaveAttribute('aria-pressed', 'true');
});

test('when the answer to an Off is lost, the page shows an error and then what the server has', async ({ page }) => {
  const button = page.locator('#read-receipts-btn');
  await saveReadReceipts(page.request, true);
  await silenceEventStream(page);
  await page.reload();
  await expect(button).toHaveAttribute('aria-pressed', 'true');

  await page.route('**/api/settings', async (route) => {
    if (route.request().method() !== 'POST') return route.continue();
    await saveReadReceipts(page.request, false);
    await route.abort();
  });
  await button.click();
  await expect(page.locator('#thread-feedback')).toHaveText("Couldn't confirm the change to read receipts. Check the button before you try again.");
  await expect(button).toHaveAttribute('aria-pressed', 'false');
});

test('at phone width a failed Off shows its error over the list, and the next click tries Off again', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/');
  const button = page.locator('#read-receipts-btn');
  const feedback = page.locator('#thread-feedback');
  await setReadReceipts(page, true);
  const asked = [];
  page.on('request', (req) => {
    if (req.method() === 'POST' && req.url().endsWith('/api/settings')) {
      asked.push(req.postDataJSON().read_receipts.global_default);
    }
  });

  await refuseReadReceiptChanges(page);
  await button.click();
  await expect(feedback).toHaveText("Couldn't confirm the change to read receipts. Check the button before you try again.");
  await expect(feedback).toBeInViewport();
  // It sits on top of the list, and a tap on it reaches the list.
  const middle = await feedback.evaluate((el) => {
    const r = el.getBoundingClientRect();
    const hitsFeedback = () => el.contains(document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2));
    const blocksTaps = hitsFeedback();
    el.style.pointerEvents = 'auto';
    const onTop = hitsFeedback();
    el.style.pointerEvents = '';
    return { blocksTaps, onTop };
  });
  expect(middle).toEqual({ blocksTaps: false, onTop: true });

  await page.unroute('**/api/settings');
  await button.click();
  await expect(feedback).toHaveText('Read receipts paused.');
  await expect(button).toHaveAttribute('aria-pressed', 'false');
  expect(asked).toEqual([false, false]);
});

test('a change that gets no answer gives up after 15 seconds, and the switch works again', async ({ page }) => {
  const button = page.locator('#read-receipts-btn');
  // Neither the change nor the read that follows it gets an answer.
  await page.route('**/api/settings', () => {});
  await page.clock.install();
  await page.clock.pauseAt(new Date(Date.now() + 1000));

  await button.click();
  await expect(button).toBeDisabled();
  // Still off, so it still shows the slash.
  await expect(button.locator('.toggle-icon-slash')).toBeVisible();

  await page.clock.fastForward(15_000);
  await expect(page.locator('#thread-feedback')).toHaveText("Couldn't confirm the change to read receipts. Check the button before you try again.");
  await expect(button).toBeEnabled();

  await page.unroute('**/api/settings');
  await button.click();
  await expect(button).toHaveAttribute('aria-pressed', 'true');
});

test('a failed On shows an error and shows off', async ({ page, request }) => {
  const baseTS = Date.now() + 62000;
  const captured = await captureReadReceiptRequests(page);
  const button = page.locator('#read-receipts-btn');
  await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `After failed On ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS,
  });
  await openConversation(page, 'Lisa Rodriguez');
  await expect(page.locator('#messages-area')).toContainText(`After failed On ${baseTS}`);

  await refuseReadReceiptChanges(page);
  await button.click();
  await expect(page.locator('#thread-feedback')).toHaveText("Couldn't confirm the change to read receipts. Check the button before you try again.");
  await expect(page.locator('#thread-feedback')).toHaveAttribute('data-tone', 'error');
  await expect(button).toBeEnabled();
  await expect(button).toHaveAttribute('aria-pressed', 'false');
  await page.waitForTimeout(250);
  expect(captured).toHaveLength(0);
});

test('a page that still shows on sends nothing while the server is off', async ({ page, request }) => {
  const baseTS = Date.now() + 63000;
  await page.route('**/api/settings', route => route.fulfill({ json: { read_receipts: { global_default: true } } }));
  await page.reload();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');

  const shownMsg = await postSyntheticMessage(request, {
    conversation_id: 'conv5',
    body: `Shown while the server is off ${baseTS}`,
    sender_name: 'Lisa Rodriguez',
    sender_number: '+12025550109',
    timestamp_ms: baseTS,
  });
  const answered = page.waitForResponse(res => res.url().endsWith('/api/read-receipts')
    && askedMessageIDs([res.request().postDataJSON()]).includes(shownMsg.v2_message_id));
  await openConversation(page, 'Lisa Rodriguez');
  expect(await (await answered).json()).toMatchObject({ disabled: true, sent: 0 });
  expect(await (await request.get('/_e2e/read-receipts')).json()).toHaveLength(0);
});

test('an older answer that arrives after a newer one is ignored', async ({ page }) => {
  // Hold the answer to one read, made while the setting is off.
  let reads = 0;
  let hold;
  const held = new Promise(resolve => { hold = resolve; });
  await page.route('**/api/settings', async (route) => {
    reads += 1;
    if (reads > 1) return route.continue();
    hold({ route, response: await route.fetch() });
  });
  await saveReadReceipts(page.request, false);
  const { route, response } = await held;

  // The page asks again after the next change, and shows that answer.
  await setReadReceipts(page, true);

  await route.fulfill({ response });
  await page.waitForTimeout(250);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
});

test('a read that fails is tried again until the server answers', async ({ page }) => {
  await silenceEventStream(page);
  await page.goto('about:blank');
  let refused = 0;
  await page.route('**/api/settings', (route) => {
    refused += 1;
    return route.abort();
  });
  await page.goto('/');
  await expect.poll(() => refused).toBeGreaterThan(0);

  // The setting changes, and nothing tells the page.
  await saveReadReceipts(page.request, true);
  await page.unroute('**/api/settings');
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
});

test('without an event stream, the page asks for the setting when it polls', async ({ page }) => {
  await page.addInitScript(() => { window.EventSource = undefined; });
  await page.clock.install();
  await page.goto('about:blank');
  const firstRead = page.waitForResponse('**/api/settings');
  await page.goto('/');
  await firstRead;

  await saveReadReceipts(page.request, true);
  await page.clock.fastForward(10_000);
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'true');
});

test('removes the setting that older versions kept in the browser', async ({ page }) => {
  await page.evaluate(() => window.localStorage.setItem('openmessage:send-read-receipts', 'true'));
  await page.reload();
  await expect(page.locator('#read-receipts-btn')).toHaveAttribute('aria-pressed', 'false');
  expect(await page.evaluate(() => window.localStorage.getItem('openmessage:send-read-receipts'))).toBeNull();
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

  await setReadReceipts(page, true);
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
    await setReadReceipts(page, true);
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
  await setReadReceipts(page, true);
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

  await setReadReceipts(page, true);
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
    await setReadReceipts(page, true);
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

  await setReadReceipts(page, true);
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

  await setReadReceipts(page, true);
  await expect.poll(async () => (await googleReceiptIDs(request)).length).toBeGreaterThan(0);
  const sentIDs = await googleReceiptIDs(request);
  expect(sentIDs).not.toContain(burst[11].source_id);
  expect(sentIDs).not.toContain(burst[10].source_id);
});
});

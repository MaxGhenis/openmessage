const { test, expect } = require('@playwright/test');

test.use({ viewport: { width: 1280, height: 800 } });

const LIST = 'openmessage.pendingSends.v1';
const SEND_TEXT = /\/api\/(send|v1\/outbox\/messages)$/;
const SEND_MEDIA = /\/api\/(send-media|v1\/outbox\/media)$/;
const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAUAAAADCAIAAADUVFKvAAAAEElEQVR42mOQCVmAjBgI8AF3Aw/xEHXJlwAAAABJRU5ErkJggg==', 'base64');
const unique = text => `${text} ${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}`;
// Bytes after the end of a PNG are ignored, so each photo can differ.
const newPhoto = () => Buffer.concat([png, Buffer.from(unique('photo'))]);
const bubble = (page, text) => page.locator('#messages-area .msg').filter({ hasText: text });

// Opens Sarah Chen's thread and returns its ID.
async function openThread(page) {
  await page.goto('/');
  const name = page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first();
  await name.click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  return name.evaluate(el => el.closest('.convo-item').dataset.id);
}

const goOffline = page => page.evaluate(() => window.dispatchEvent(new Event('offline')));
const goOnline = page => page.evaluate(() => window.dispatchEvent(new Event('online')));

async function queueText(page, text) {
  await page.locator('#compose-input').fill(text);
  await page.locator('#send-btn').click();
  await expect(bubble(page, text)).toHaveCount(1);
}

const saved = page => page.evaluate(key => JSON.parse(localStorage.getItem(key) || '[]'), LIST);
const savedTexts = async page => (await saved(page)).map(item => item.body);
const savedStatuses = async page => (await saved(page)).map(item => item.status);

// Queues a text whose send fails, so the thread offers Retry.
async function queueFailedText(page, text) {
  await page.route(SEND_TEXT, route => route.fulfill({ status: 500, json: { error: 'local persistence failed' } }));
  await queueText(page, text);
  await expect(bubble(page, text).locator('.msg-retry-send')).toBeVisible();
  await page.unroute(SEND_TEXT);
  expect((await savedStatuses(page)).every(status => status === 'failed')).toBe(true);
}

// How many times the server has each text.
async function delivered(page, threadID, texts) {
  const response = await page.request.get(`/api/conversations/${encodeURIComponent(threadID)}/messages?limit=200`);
  const messages = await response.json();
  return texts.map(text => messages.filter(message => message.Body === text).length);
}

// Whether a message in the thread has exactly these bytes attached.
async function hasAttachment(page, threadID, bytes) {
  const response = await page.request.get(`/api/conversations/${encodeURIComponent(threadID)}/messages?limit=200`);
  for (const message of (await response.json()).filter(message => message.MediaID)) {
    const media = await page.request.get(`/api/media/${encodeURIComponent(message.MessageID)}`);
    if (media.ok() && bytes.equals(await media.body())) return true;
  }
  return false;
}

test('a save keeps the messages other tabs queued', async ({ page, context }) => {
  const other = await context.newPage();
  const texts = [unique('this tab'), unique('other tab'), unique('this tab again')];
  const threadID = await openThread(page);
  await openThread(other);
  await goOffline(page);
  await goOffline(other);
  await queueText(page, texts[0]);
  await queueText(other, texts[1]);
  await other.close();
  await queueText(page, texts[2]);
  expect(await savedTexts(page)).toEqual(texts);

  const order = [];
  page.on('request', request => {
    if (SEND_TEXT.test(request.url())) order.push(texts.findIndex(text => request.postData().includes(text)));
  });
  await page.reload();
  await expect.poll(() => delivered(page, threadID, texts)).toEqual([1, 1, 1]);
  await expect.poll(() => savedTexts(page)).toEqual([]);
  expect(order).toEqual([0, 1, 2]);
});

test('a message this tab sent does not come back with another tab\'s', async ({ page, context }) => {
  const other = await context.newPage();
  const texts = [unique('sent here'), unique('waiting there'), unique('waiting there too')];
  const threadID = await openThread(page);
  await openThread(other);
  await goOffline(page);
  await goOffline(other);
  await queueText(page, texts[0]);
  await queueText(other, texts[1]);
  await goOnline(page);
  await expect.poll(() => delivered(page, threadID, texts)).toEqual([1, 0, 0]);
  await expect.poll(() => savedTexts(page)).toEqual([texts[1]]);
  await queueText(other, texts[2]);
  expect(await savedTexts(page)).toEqual(texts.slice(1));
});

test('a message sent from one tab stays gone when another tab still shows it', async ({ page, context }) => {
  const texts = [unique('sent on retry'), unique('queued there'), unique('queued here')];
  const threadID = await openThread(page);
  await queueFailedText(page, texts[0]);
  const other = await context.newPage();
  await openThread(other);
  await expect(bubble(other, texts[0]).locator('.msg-retry-send')).toBeVisible();
  // The other tab doesn't hear about the new message, so it keeps its failed copy.
  await other.route(/\/messages\?/, () => {});
  await bubble(page, texts[0]).locator('.msg-retry-send').click();
  await expect.poll(() => delivered(page, threadID, texts)).toEqual([1, 0, 0]);
  await expect.poll(() => savedTexts(page)).toEqual([]);

  await goOffline(other);
  await queueText(other, texts[1]);
  await goOffline(page);
  await queueText(page, texts[2]);
  expect(await savedTexts(page)).toEqual(texts.slice(1));
});

// Gives the server a saved message under its own ID, as if only the answer to its send got lost.
async function sendUnderItsID(page, item) {
  const { id, conversation_id, body, reply_to_id } = item;
  const response = await page.request.post('/api/v1/outbox/messages', {
    data: { conversation_id, body, reply_to_id, idempotency_key: id },
  });
  expect(response.ok()).toBe(true);
}

test('a failed message that went out anyway is dropped in every tab', async ({ page, context }) => {
  const text = unique('went out anyway');
  const threadID = await openThread(page);
  await queueFailedText(page, text);
  const other = await context.newPage();
  await openThread(other);
  await expect(bubble(other, text).locator('.msg-retry-send')).toBeVisible();

  const [item] = await saved(page);
  await sendUnderItsID(page, item);
  for (const tab of [page, other]) {
    await expect(bubble(tab, text).locator('.msg-retry-send')).toHaveCount(0);
    await expect(bubble(tab, text)).toHaveCount(1);
  }
  expect(await saved(page)).toEqual([]);
  expect(await delivered(page, threadID, [text])).toEqual([1]);
});

test('a message goes out once when another tab finds it sent during a retry', async ({ page, context }) => {
  const text = unique('sent while retrying');
  const threadID = await openThread(page);
  await queueFailedText(page, text);
  const other = await context.newPage();
  await openThread(other);
  await expect(bubble(other, text).locator('.msg-retry-send')).toBeVisible();

  let release;
  const held = new Promise(resolve => { release = resolve; });
  await page.route(SEND_TEXT, async route => { await held; await route.continue(); });
  const [item] = await saved(page);
  const retried = page.waitForRequest(SEND_TEXT);
  await bubble(page, text).locator('.msg-retry-send').click();
  await retried;
  await sendUnderItsID(page, item);
  await expect(bubble(other, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await saved(page)).toEqual([]);

  const answered = page.waitForResponse(SEND_TEXT);
  release();
  expect((await answered).ok()).toBe(true);
  await expect(bubble(page, text)).toHaveCount(1);
  expect(await saved(page)).toEqual([]);
  expect(await delivered(page, threadID, [text])).toEqual([1]);
});

test('a message whose answer got lost is dropped though it shows already', async ({ page }) => {
  const text = unique('answer got lost');
  const threadID = await openThread(page);
  let loseAnswer;
  const held = new Promise(resolve => { loseAnswer = resolve; });
  await page.route(SEND_TEXT, async route => {
    await route.fetch();
    await held;
    await route.fulfill({ status: 500, json: { error: 'local persistence failed' } });
  });
  const shown = page.waitForResponse(async response => /\/messages\?/.test(response.url()) && (await response.text()).includes(text));
  await page.locator('#compose-input').fill(text);
  await page.locator('#send-btn').click();
  await shown;
  // Long enough for the thread to settle, so nothing but the failure can start the check.
  await page.waitForTimeout(2000);
  expect(await savedStatuses(page)).toEqual(['sending']);
  loseAnswer();
  await expect.poll(() => saved(page)).toEqual([]);
  await expect(bubble(page, text)).toHaveCount(1);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await delivered(page, threadID, [text])).toEqual([1]);
});

test('a failed photo that went out anyway is dropped with its file', async ({ page }) => {
  const threadID = await openThread(page);
  const photo = { name: 'photo.png', mimeType: 'image/png', buffer: newPhoto() };
  const savedFiles = () => page.evaluate(() => new Promise((resolve, reject) => {
    const request = indexedDB.open('openmessage-pending-sends', 1);
    request.onerror = () => reject(request.error);
    request.onsuccess = () => {
      const keys = request.result.transaction('files').objectStore('files').getAllKeys();
      keys.onerror = () => reject(keys.error);
      keys.onsuccess = () => { request.result.close(); resolve(keys.result); };
    };
  }));
  await page.route(SEND_MEDIA, route => route.fulfill({ status: 500, json: { error: 'local persistence failed' } }));
  await page.locator('#file-input').setInputFiles(photo);
  await page.locator('#send-btn').click();
  await expect(page.locator('.msg-retry-send')).toBeVisible();
  const [{ id }] = await saved(page);
  expect(await savedFiles()).toEqual([id]);

  const response = await page.request.post('/api/v1/outbox/media', {
    multipart: { conversation_id: threadID, idempotency_key: id, file: photo },
  });
  expect(response.ok()).toBe(true);
  await expect(page.locator('.msg-retry-send')).toHaveCount(0);
  expect(await saved(page)).toEqual([]);
  await expect.poll(savedFiles).toEqual([]);
  await expect.poll(() => hasAttachment(page, threadID, photo.buffer)).toBe(true);
});

test('a message with the same words does not drop a failed one', async ({ page, request }) => {
  const text = unique('identical text');
  const threadID = await openThread(page);
  await queueFailedText(page, text);
  await page.route(SEND_TEXT, route => route.fulfill({ status: 500, json: { error: 'local persistence failed' } }));
  await page.locator('#compose-input').fill(text);
  await page.locator('#send-btn').click();
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(2);
  await page.unroute(SEND_TEXT);
  const [first, second] = await saved(page);

  // The first went out, and the phone sent the same words too. The second did neither.
  await request.post('/_e2e/messages', {
    data: {
      body: text,
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now() + 5_000,
      status: 'OUTGOING_DELIVERED',
    },
  });
  await sendUnderItsID(page, first);
  await openThread(page);
  await expect.poll(async () => (await saved(page)).map(item => item.id)).toEqual([second.id]);
  const failed = bubble(page, text).filter({ has: page.locator('.msg-retry-send') });
  await expect(failed).toHaveCount(1);
  await failed.locator('.msg-retry-send').click();
  await expect.poll(() => saved(page)).toEqual([]);
  await expect.poll(() => delivered(page, threadID, [text])).toEqual([3]);
});

test('a failed photo retried in another tab stays when a stale tab removes it', async ({ page, context }) => {
  const threadID = await openThread(page);
  const photo = { name: 'photo.png', mimeType: 'image/png', buffer: newPhoto() };
  const savedFiles = () => page.evaluate(() => new Promise((resolve, reject) => {
    const request = indexedDB.open('openmessage-pending-sends', 1);
    request.onerror = () => reject(request.error);
    request.onsuccess = () => {
      const keys = request.result.transaction('files').objectStore('files').getAllKeys();
      keys.onerror = () => reject(keys.error);
      keys.onsuccess = () => { request.result.close(); resolve(keys.result); };
    };
  }));
  await page.route(SEND_MEDIA, route => route.fulfill({ status: 500, json: { error: 'local persistence failed' } }));
  await page.locator('#file-input').setInputFiles(photo);
  await page.locator('#send-btn').click();
  await expect(page.locator('#messages-area .msg-retry-send')).toBeVisible();
  await page.unroute(SEND_MEDIA);
  const [{ id }] = await saved(page);

  // The other tab retries it while offline, so the retry waits in the saved list.
  const other = await context.newPage();
  await openThread(other);
  await goOffline(other);
  await other.locator('#messages-area .msg-retry-send').click();
  await expect.poll(() => savedStatuses(page)).toEqual(['pending']);

  // This tab still shows the failed copy, and its menu still offers Remove.
  await page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') }).click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Remove failed message', { exact: true }).click();
  await expect(page.locator('#thread-feedback')).toContainText('retried in another tab');
  expect(await saved(page)).toEqual([expect.objectContaining({ id, status: 'pending' })]);
  expect(await savedFiles()).toEqual([id]);

  await goOnline(other);
  await expect.poll(() => hasAttachment(page, threadID, photo.buffer)).toBe(true);
  await expect.poll(() => saved(page)).toEqual([]);
});

test('a message that went out shows again once its failed copy is dropped', async ({ page }) => {
  const text = unique('shown under its own ID');
  const threadID = await openThread(page);
  await queueFailedText(page, text);
  const [item] = await saved(page);

  // The server's message has the ID the page sent it with, as a Google send
  // can, so the failed copy stands in for it in the thread.
  await page.route(/\/api\/conversations\/[^/]+\/messages\?/, async route => {
    const response = await route.fetch();
    const messages = await response.json();
    const mine = messages.find(message => message.IsFromMe) || messages[0];
    messages.push({ ...mine, MessageID: item.id, ConversationID: threadID, Body: text, TimestampMS: item.timestamp_ms, IsFromMe: true, Status: 'OUTGOING_DELIVERED', MediaID: '', MimeType: '', ReplyToID: '' });
    await route.fulfill({ response, json: messages });
  });
  // The answer comes late, once the thread has settled, so a load right
  // after it is the page asking again rather than one it was making anyway.
  await page.route(/\/api\/sent-keys\?/, async route => {
    await new Promise(resolve => setTimeout(resolve, 2000));
    await route.fulfill({ json: { sent: [item.id] } });
  });
  let answeredAt = 0;
  const askedAfter = [];
  page.on('response', response => {
    if (/\/api\/sent-keys\?/.test(response.url())) answeredAt = Date.now();
  });
  page.on('request', request => {
    if (answeredAt && /\/api\/conversations\/[^/]+\/messages\?/.test(request.url())) askedAfter.push(Date.now() - answeredAt);
  });
  const checked = page.waitForResponse(/\/api\/sent-keys\?/);
  await openThread(page);
  await checked;
  await expect.poll(() => saved(page)).toEqual([]);
  // It asks at once, rather than waiting for whatever load comes next.
  await expect.poll(() => askedAfter.some(ms => ms < 1000)).toBe(true);
  await expect(bubble(page, text)).toHaveCount(1);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
});

test('a failed message can be removed', async ({ page }) => {
  const texts = [unique('not any more'), unique('still wanted')];
  const threadID = await openThread(page);
  await queueFailedText(page, texts[0]);
  await queueFailedText(page, texts[1]);
  await bubble(page, texts[0]).click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Remove failed message', { exact: true }).click();
  await expect(bubble(page, texts[0])).toHaveCount(0);
  await openThread(page);
  await expect(bubble(page, texts[1]).locator('.msg-retry-send')).toBeVisible();
  await expect(bubble(page, texts[0])).toHaveCount(0);
  expect(await savedTexts(page)).toEqual([texts[1]]);
  expect(await delivered(page, threadID, texts)).toEqual([0, 0]);
});

test('a message that could not be stored is rolled back and keeps the composer text', async ({ page }) => {
  const text = unique('storage was full');
  const threadID = await openThread(page);
  await goOffline(page);
  await page.evaluate(key => {
    const setItem = Storage.prototype.setItem;
    Storage.prototype.setItem = function (name, value) {
      if (name === key) throw new DOMException('full', 'QuotaExceededError');
      return setItem.call(this, name, value);
    };
    window.__makeRoom = () => { Storage.prototype.setItem = setItem; };
  }, LIST);
  await page.locator('#compose-input').fill(text);
  await page.locator('#send-btn').click();
  await expect(page.locator('#thread-feedback')).toContainText('browser storage');
  await expect(bubble(page, text)).toHaveCount(0);
  expect(await savedTexts(page)).toEqual([]);
  await expect(page.locator('#compose-input')).toHaveValue(text);

  await page.evaluate(() => window.__makeRoom());
  await page.locator('#send-btn').click();
  await expect(bubble(page, text)).toHaveCount(1);
  expect(await savedTexts(page)).toEqual([text]);
  await goOnline(page);
  await expect.poll(() => delivered(page, threadID, [text])).toEqual([1]);
});

test('a photo with text writes both items together before waiting on attachment storage', async ({ page }) => {
  const text = unique('photo with text quota');
  const photo = newPhoto();
  const threadID = await openThread(page);

  await page.evaluate(key => {
    const setItem = Storage.prototype.setItem;
    const idbPut = IDBObjectStore.prototype.put;
    window.__setItemCalls = 0;
    window.__idbPutCalls = 0;
    window.__rejectedWrites = [];
    Storage.prototype.setItem = function (name, value) {
      if (name === key) {
        window.__setItemCalls += 1;
        window.__rejectedWrites.push(String(value));
        throw new DOMException('full', 'QuotaExceededError');
      }
      return setItem.call(this, name, value);
    };
    IDBObjectStore.prototype.put = function (...args) {
      window.__idbPutCalls += 1;
      return idbPut.apply(this, args);
    };
    window.__makeRoom = () => {
      Storage.prototype.setItem = setItem;
      IDBObjectStore.prototype.put = idbPut;
    };
  }, LIST);

  let sendRequests = 0;
  await page.route(/\/api\/(send|send-media|v1\/outbox\/(messages|media))$/, route => {
    sendRequests += 1;
    return route.continue();
  });

  await page.locator('#file-input').setInputFiles({ name: 'photo.png', mimeType: 'image/png', buffer: photo });
  await page.locator('#compose-input').fill(text);
  await page.locator('#send-btn').click();

  await expect(page.locator('#thread-feedback')).toContainText('browser storage');
  const attempted = await page.evaluate(() => ({
    setItemCalls: window.__setItemCalls,
    idbPutCalls: window.__idbPutCalls,
    writes: window.__rejectedWrites.map(raw => JSON.parse(raw)),
  }));
  expect(attempted.setItemCalls).toBe(1);
  expect(attempted.idbPutCalls).toBe(0);
  expect(attempted.writes).toHaveLength(1);
  expect(attempted.writes[0].map(item => ({
    type: item.type,
    body: item.body,
    file_name: item.file_name || '',
    conversation_id: item.conversation_id,
  }))).toEqual([
    { type: 'media', body: '', file_name: 'photo.png', conversation_id: threadID },
    { type: 'text', body: text, file_name: '', conversation_id: threadID },
  ]);
  expect(sendRequests).toBe(0);
  expect(await saved(page)).toEqual([]);
  await expect(bubble(page, text)).toHaveCount(0);
  await expect(page.locator('#messages-area .msg img[src^="blob:"]')).toHaveCount(0);
  await expect(page.locator('#compose-input')).toHaveValue(text);
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);

  await page.evaluate(() => window.__makeRoom());
  await page.locator('#send-btn').click();
  await expect.poll(() => delivered(page, threadID, [text])).toEqual([1]);
  await expect.poll(() => hasAttachment(page, threadID, photo)).toBe(true);
  await expect.poll(() => saved(page)).toEqual([]);
  expect(sendRequests).toBe(2);
});

test('a state update that could not be saved goes with the next save', async ({ page }) => {
  const texts = [unique('removal deferred'), unique('storage has room')];
  const threadID = await openThread(page);
  await goOffline(page);
  await queueText(page, texts[0]);
  expect(await savedTexts(page)).toEqual([texts[0]]);

  await page.evaluate(key => {
    const setItem = Storage.prototype.setItem;
    Storage.prototype.setItem = function (name, value) {
      if (name === key) throw new DOMException('full', 'QuotaExceededError');
      return setItem.call(this, name, value);
    };
    window.__makeRoom = () => { Storage.prototype.setItem = setItem; };
  }, LIST);
  await goOnline(page);
  await expect.poll(() => delivered(page, threadID, [texts[0]])).toEqual([1]);
  expect(await savedTexts(page)).toEqual([texts[0]]);

  await page.evaluate(() => window.__makeRoom());
  await goOffline(page);
  await queueText(page, texts[1]);
  expect(await savedTexts(page)).toEqual([texts[1]]);
});

test('a message two tabs hold is delivered once', async ({ page, context }) => {
  const text = unique('both tabs');
  const threadID = await openThread(page);
  await goOffline(page);
  await queueText(page, text);

  // The other tab loads the message, and its send reaches the server last.
  const other = await context.newPage();
  let release;
  const held = new Promise(resolve => { release = resolve; });
  await other.route(SEND_TEXT, async route => { await held; await route.continue(); });
  const second = other.waitForRequest(SEND_TEXT);
  await openThread(other);
  await second;
  await goOnline(page);
  await expect.poll(() => delivered(page, threadID, [text])).toEqual([1]);
  await expect.poll(() => savedTexts(page)).toEqual([]);
  const answered = other.waitForResponse(SEND_TEXT);
  release();
  expect((await answered).ok()).toBe(true);
  await expect.poll(() => savedTexts(other)).toEqual([]);
  expect(await delivered(page, threadID, [text])).toEqual([1]);
  await expect(bubble(other, text)).toHaveCount(1);
});

test('a photo queued in a tab that closed still sends', async ({ page, context }) => {
  const other = await context.newPage();
  const photo = newPhoto();
  const threadID = await openThread(page);
  await openThread(other);
  await goOffline(page);
  await goOffline(other);
  await other.locator('#file-input').setInputFiles({ name: 'photo.png', mimeType: 'image/png', buffer: photo });
  await other.locator('#send-btn').click();
  await expect(other.locator('#messages-area .msg img[src^="blob:"]')).toHaveCount(1);
  await other.close();
  await queueText(page, unique('after the photo'));
  await page.reload();
  await expect.poll(() => hasAttachment(page, threadID, photo)).toBe(true);
});

test('a failed message is still failed after a reload', async ({ page }) => {
  const text = unique('failed');
  let sends = 0;
  await openThread(page);
  await queueFailedText(page, text);
  await page.route(SEND_TEXT, route => {
    sends += 1;
    return route.continue();
  });
  await openThread(page);
  await expect(bubble(page, text).locator('.msg-retry-send')).toBeVisible();
  await page.waitForTimeout(1500);
  expect(sends).toBe(0);
});

test('damaged entries in the saved list do not hold up the others', async ({ page }) => {
  const texts = [unique('kept'), unique('queued next to damage'), unique('queued after a damaged list')];
  const threadID = await openThread(page);
  await goOffline(page);
  await queueText(page, texts[0]);
  await page.evaluate(key => {
    const items = JSON.parse(localStorage.getItem(key));
    localStorage.setItem(key, JSON.stringify([null, {}, 'x', ...items]));
  }, LIST);
  await queueText(page, texts[1]);
  expect(await savedTexts(page)).toEqual(texts.slice(0, 2));

  // This tab still holds the first two when the whole list becomes unreadable.
  await page.evaluate(key => localStorage.setItem(key, '{'), LIST);
  await queueText(page, texts[2]);
  expect(await savedTexts(page)).toEqual([texts[2]]);
  await goOnline(page);
  await expect.poll(() => delivered(page, threadID, texts)).toEqual([1, 1, 1]);
});

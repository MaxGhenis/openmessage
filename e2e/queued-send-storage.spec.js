const { test, expect } = require('@playwright/test');

test.use({ viewport: { width: 1280, height: 800 } });

const LIST = 'openmessage.pendingSends.v1';
const SEND_TEXT = /\/api\/(send|v1\/outbox\/messages)$/;
const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAUAAAADCAIAAADUVFKvAAAAEElEQVR42mOQCVmAjBgI8AF3Aw/xEHXJlwAAAABJRU5ErkJggg==', 'base64');
const unique = text => `${text} ${Date.now().toString(36)}${Math.random().toString(36).slice(2, 6)}`;
// Bytes after the end of a PNG are ignored, so each photo can differ.
const newPhoto = () => Buffer.concat([png, Buffer.from(unique('photo'))]);
const bubble = (page, text) => page.locator('#messages-area .msg').filter({ hasText: text });

const forceLegacyStatus = async p => {
  await p.route('/api/status', async route => {
    const response = await route.fetch();
    const json = await response.json();
    await route.fulfill({ response, json: { ...json, v2_primary: false } });
  });
};

// Opens Sarah Chen's thread and returns its ID.
async function openThread(page) {
  await page.goto('/');
  const name = page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first();
  await name.click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  return name.evaluate(el => el.closest('.convo-item').dataset.id);
}

// Opens Taylor Price's Signal thread (which exposes idempotency_key in v2read) and returns its ID.
const SIGNAL_THREAD_LEGACY_ID = 'signal:+14155550115';
async function openSignalThread(page) {
  await page.goto('/');
  const name = page.locator('#conversation-list .convo-name').getByText('Taylor Price', { exact: true }).first();
  await name.click();
  await expect(page.locator('#chat-header-name')).toHaveText('Taylor Price');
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

// The attachments saved in this browser, as base64. Reads only a store the
// page already made, so it never creates one itself.
async function storedFiles(page) {
  return page.evaluate(async () => {
    const names = (await indexedDB.databases()).map(info => info.name);
    if (!names.includes('openmessage-pending-sends')) return [];
    const db = await new Promise((resolve, reject) => {
      const req = indexedDB.open('openmessage-pending-sends');
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    });
    try {
      if (!db.objectStoreNames.contains('files')) return [];
      const files = await new Promise((resolve, reject) => {
        const req = db.transaction('files').objectStore('files').getAll();
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
      return Promise.all(files.map(async file => {
        const bytes = new Uint8Array(await file.arrayBuffer());
        let text = '';
        bytes.forEach(byte => { text += String.fromCharCode(byte); });
        return btoa(text);
      }));
    } finally {
      db.close();
    }
  });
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

test('a retry survives another tab that finds the message already sent', async ({ page, context, request }) => {
  const text = unique('sent twice on purpose');
  const threadID = await openSignalThread(page);
  await queueFailedText(page, text);
  const [{ id }] = await saved(page);
  const other = await context.newPage();
  await forceLegacyStatus(other);
  await openSignalThread(other);
  await expect(bubble(other, text).locator('.msg-retry-send')).toBeVisible();

  // This tab shows nothing new, so only the other one sees the phone's copy.
  await page.route(/\/messages\?/, () => {});
  await goOffline(page);
  await bubble(page, text).locator('.msg-retry-send').click();
  await expect.poll(() => savedStatuses(page)).toEqual(['pending']);
  await request.post('/_e2e/messages', {
    data: {
      body: text,
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
      idempotency_key: id,
    },
  });
  await expect(bubble(other, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedStatuses(page)).toEqual(['pending']);
});

test('an in-flight retry survives another tab that finds the message already sent', async ({ page, context, request }) => {
  const text = unique('sent while retrying');
  const threadID = await openSignalThread(page);
  await queueFailedText(page, text);
  const [{ id }] = await saved(page);
  const other = await context.newPage();
  await forceLegacyStatus(other);
  await openSignalThread(other);
  await expect(bubble(other, text).locator('.msg-retry-send')).toBeVisible();

  await page.route(/\/messages\?/, () => {});
  let release;
  const held = new Promise(resolve => { release = resolve; });
  await page.route(SEND_TEXT, async route => { await held; await route.continue(); });
  const inFlight = page.waitForRequest(SEND_TEXT);
  await bubble(page, text).locator('.msg-retry-send').click();
  await inFlight;
  await expect.poll(() => savedStatuses(page)).toEqual(['sending']);

  await request.post('/_e2e/messages', {
    data: {
      body: text,
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
      idempotency_key: id,
    },
  });
  await expect(bubble(other, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedStatuses(page)).toEqual(['sending']);

  const answered = page.waitForResponse(SEND_TEXT);
  release();
  expect((await answered).ok()).toBe(true);
  await expect.poll(() => savedTexts(page)).toEqual([]);
  await expect.poll(() => delivered(page, threadID, [text])).toEqual([1]);
});

test('an abandoned sending entry is removed once confirmed', async ({ page, context, request }) => {
  const text = unique('abandoned mid-send');
  await forceLegacyStatus(page);
  const threadID = await openSignalThread(page);
  await queueFailedText(page, text);
  const [{ id }] = await saved(page);
  const other = await context.newPage();
  await forceLegacyStatus(other);
  await openSignalThread(other);
  await expect(bubble(other, text).locator('.msg-retry-send')).toBeVisible();

  await other.evaluate(() => {
    const origFetch = window.fetch;
    window.fetch = (input, init) => {
      const url = typeof input === 'string' ? input : (input && input.url) || '';
      if (/\/api\/(send|v1\/outbox\/messages)$/.test(url)) {
        window.__sendingFetchStarted = (window.__sendingFetchStarted || 0) + 1;
        return new Promise(() => {});
      }
      return origFetch.call(window, input, init);
    };
  });
  await bubble(other, text).locator('.msg-retry-send').click();
  await expect.poll(() => other.evaluate(() => window.__sendingFetchStarted || 0)).toBe(1);
  await expect.poll(() => savedStatuses(page)).toEqual(['sending']);
  await other.close();

  await request.post('/_e2e/messages', {
    data: {
      body: text,
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
      idempotency_key: id,
    },
  });
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedTexts(page)).toEqual([]);

  await page.reload();
  await expect(bubble(page, text)).toHaveCount(1);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedTexts(page)).toEqual([]);
});

test('a confirmed retry is removed after its sending tab closes once its thread fetches fresh confirmation', async ({ page, context, request }) => {
  const text = unique('confirmed then closed');
  await forceLegacyStatus(page);
  const threadID = await openSignalThread(page);
  await queueFailedText(page, text);
  const [{ id }] = await saved(page);
  const other = await context.newPage();
  await forceLegacyStatus(other);
  await openSignalThread(other);
  await expect(bubble(other, text).locator('.msg-retry-send')).toBeVisible();

  await other.evaluate(() => {
    const origFetch = window.fetch;
    window.fetch = (input, init) => {
      const url = typeof input === 'string' ? input : (input && input.url) || '';
      if (/\/api\/(send|v1\/outbox\/messages)$/.test(url)) {
        window.__sendingFetchStarted = (window.__sendingFetchStarted || 0) + 1;
        return new Promise(() => {});
      }
      return origFetch.call(window, input, init);
    };
  });
  await bubble(other, text).locator('.msg-retry-send').click();
  await expect.poll(() => other.evaluate(() => window.__sendingFetchStarted || 0)).toBe(1);
  await expect.poll(() => savedStatuses(page)).toEqual(['sending']);

  // Confirm while the sending tab still holds the lock, so page drops it from
  // its own queue while keeping the stored sending copy.
  await request.post('/_e2e/messages', {
    data: {
      body: text,
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
      idempotency_key: id,
    },
  });
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedStatuses(page)).toEqual(['sending']);

  // Once the sending tab closes, fetching an unrelated thread must NOT prune
  // the remembered sending entry without fresh confirmation from its own thread;
  // returning to Taylor Price fetches fresh confirmation and prunes it.
  await other.close();
  const unrelatedFetch = page.waitForResponse(resp =>
    resp.url().includes('/messages?') && !resp.url().includes(encodeURIComponent(threadID)) && resp.ok());
  await page.locator('#conversation-list .convo-name').getByText('Weekend Hiking Group', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Weekend Hiking Group');
  await unrelatedFetch;
  await expect(page.locator('#messages-area .msg').first()).toBeVisible();
  expect(await savedTexts(page)).toEqual([text]);

  await page.locator('#conversation-list .convo-name').getByText('Taylor Price', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Taylor Price');
  await expect.poll(() => savedTexts(page)).toEqual([]);
  await expect(bubble(page, text)).toHaveCount(1);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);

  await page.reload();
  await expect(bubble(page, text)).toHaveCount(1);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
});

test('one confirming fetch removes failed and abandoned retries while keeping a held retry', async ({ page, context, request }) => {
  const texts = [unique('retried in flight'), unique('abandoned retry'), unique('confirmed failed')];
  await forceLegacyStatus(page);
  const threadID = await openSignalThread(page);
  await queueFailedText(page, texts[0]);
  await queueFailedText(page, texts[1]);
  await queueFailedText(page, texts[2]);
  const savedItems = await saved(page);
  const [retriedItem] = savedItems;
  const retriedID = retriedItem.id;

  const other = await context.newPage();
  await openSignalThread(other);
  await expect(bubble(other, texts[0]).locator('.msg-retry-send')).toBeVisible();

  await other.route(/\/messages\?/, () => {});
  let releaseSend;
  const heldSend = new Promise(resolve => { releaseSend = resolve; });
  await other.route(SEND_TEXT, async route => {
    await heldSend;
    await route.continue();
  });
  const inFlight = other.waitForRequest(SEND_TEXT);
  await bubble(other, texts[0]).locator('.msg-retry-send').click();
  await inFlight;
  await expect.poll(() => savedStatuses(other)).toEqual(['sending', 'failed', 'failed']);

  const abandoned = await context.newPage();
  await openSignalThread(abandoned);
  await expect(bubble(abandoned, texts[1]).locator('.msg-retry-send')).toBeVisible();
  await abandoned.evaluate(() => {
    const origFetch = window.fetch;
    window.fetch = (input, init) => {
      const url = typeof input === 'string' ? input : (input && input.url) || '';
      if (/\/api\/(send|v1\/outbox\/messages)$/.test(url)) {
        window.__sendingFetchStarted = (window.__sendingFetchStarted || 0) + 1;
        return new Promise(() => {});
      }
      return origFetch.call(window, input, init);
    };
  });
  await bubble(abandoned, texts[1]).locator('.msg-retry-send').click();
  await expect.poll(() => abandoned.evaluate(() => window.__sendingFetchStarted || 0)).toBe(1);
  await expect.poll(() => savedStatuses(page)).toEqual(['sending', 'sending', 'failed']);
  await abandoned.close();

  let releaseFetch;
  const heldFetch = new Promise(resolve => { releaseFetch = resolve; });
  await page.route(/\/messages\?/, async route => {
    await heldFetch;
    await route.continue();
  }, { times: 1 });
  const fetchStarted = page.waitForRequest(/\/messages\?/);
  for (let i = 0; i < texts.length; i += 1) {
    await request.post('/_e2e/messages', {
      data: {
        body: texts[i],
        conversation_id: SIGNAL_THREAD_LEGACY_ID,
        is_from_me: true,
        sender_name: 'Me',
        sender_number: '+15551234567',
        timestamp_ms: Date.now() + i,
        status: 'OUTGOING_DELIVERED',
        idempotency_key: savedItems[i].id,
      },
    });
  }
  await fetchStarted;
  const fetchDone = page.waitForResponse(/\/messages\?/);
  releaseFetch();
  expect((await fetchDone).ok()).toBe(true);

  for (const text of texts) {
    await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
  }
  const remaining = await saved(page);
  expect(remaining.map(item => ({ id: item.id, body: item.body, status: item.status }))).toEqual([
    { id: retriedID, body: texts[0], status: 'sending' },
  ]);

  const answered = other.waitForResponse(SEND_TEXT);
  releaseSend();
  expect((await answered).ok()).toBe(true);
  await expect.poll(() => savedTexts(page)).toEqual([]);
  await expect.poll(() => delivered(page, threadID, texts)).toEqual([1, 1, 1]);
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

  // Allow durable sending claim to persist, then fail localStorage writes before removal commits.
  await page.route(SEND_TEXT, async route => {
    await page.evaluate(key => {
      const setItem = Storage.prototype.setItem;
      Storage.prototype.setItem = function (name, value) {
        if (name === key) throw new DOMException('full', 'QuotaExceededError');
        return setItem.call(this, name, value);
      };
      window.__makeRoom = () => { Storage.prototype.setItem = setItem; };
    }, LIST);
    await route.continue();
  });
  await goOnline(page);
  await expect.poll(() => delivered(page, threadID, [texts[0]])).toEqual([1]);
  expect(await savedTexts(page)).toEqual([texts[0]]);

  await page.unroute(SEND_TEXT);
  await page.evaluate(() => window.__makeRoom());
  await goOffline(page);
  await queueText(page, texts[1]);
  expect(await savedTexts(page)).toEqual([texts[1]]);
});

test('a failed claim persistence blocks submission and preserves the queued message', async ({ page }) => {
  const text = unique('claim persist fail');
  const threadID = await openThread(page);
  await goOffline(page);
  await queueText(page, text);
  expect(await savedStatuses(page)).toEqual(['pending']);

  let sendCount = 0;
  await page.route(SEND_TEXT, async route => {
    sendCount += 1;
    await route.continue();
  });
  await page.evaluate(key => {
    const setItem = Storage.prototype.setItem;
    Storage.prototype.setItem = function (name, value) {
      if (name === key) throw new DOMException('full', 'QuotaExceededError');
      return setItem.call(this, name, value);
    };
    window.__restoreSetItem = () => { Storage.prototype.setItem = setItem; };
  }, LIST);

  await goOnline(page);
  await page.waitForTimeout(300);
  expect(sendCount).toBe(0);
  expect(await savedStatuses(page)).toEqual(['pending']);
  expect(await delivered(page, threadID, [text])).toEqual([0]);

  await page.evaluate(() => window.__restoreSetItem());
});

test('a stale thread poll aborted after querying send locks does not overwrite the new conversation', async ({ page, context, request }) => {
  await openThread(page);
  const failedText = unique('holding lock');
  await queueFailedText(page, failedText);

  const other = await context.newPage();
  await forceLegacyStatus(other);
  await openThread(other);
  await expect(bubble(other, failedText).locator('.msg-retry-send')).toBeVisible();
  await other.evaluate(() => {
    const origFetch = window.fetch;
    window.fetch = (input, init) => {
      const url = typeof input === 'string' ? input : (input && input.url) || '';
      if (/\/api\/(send|v1\/outbox\/messages)$/.test(url)) {
        window.__sendingFetchStarted = (window.__sendingFetchStarted || 0) + 1;
        return new Promise(() => {});
      }
      return origFetch.call(window, input, init);
    };
  });
  await bubble(other, failedText).locator('.msg-retry-send').click();
  await expect.poll(() => other.evaluate(() => window.__sendingFetchStarted || 0)).toBe(1);
  await expect.poll(() => savedStatuses(page)).toEqual(['sending']);

  const otherRow = page.locator('#conversation-list .convo-item').filter({ hasNotText: 'Sarah Chen' }).first();
  const otherConvoName = (await otherRow.locator('.convo-name').textContent()).trim();

  await page.evaluate(() => {
    const locks = navigator.locks;
    const origQuery = locks.query.bind(locks);
    let armed = true;
    window.__heldLockQueryStarted = false;
    window.__heldLockQueryFinished = false;
    locks.query = () => {
      if (!armed) return origQuery();
      armed = false;
      window.__heldLockQueryStarted = true;
      return new Promise(resolve => {
        window.__releaseHeldLockQuery = () => {
          origQuery().then(result => {
            window.__heldLockQueryFinished = true;
            resolve(result);
          });
        };
      });
    };
  });

  const markerA = unique('sarah poll marker');
  await request.post('/_e2e/messages', {
    data: {
      body: markerA,
      conversation_id: 'conv1',
      is_from_me: false,
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
      timestamp_ms: Date.now() + 1,
      status: 'INCOMING_COMPLETE',
    },
  });
  await expect.poll(() => page.evaluate(() => window.__heldLockQueryStarted)).toBe(true);

  await otherRow.click();
  await expect(page.locator('#chat-header-name')).toHaveText(otherConvoName);
  await expect(bubble(page, failedText)).toHaveCount(0);
  await expect(page.locator('#messages-area .msg').first()).toBeVisible();
  const otherMessagesBefore = await page.locator('#messages-area .msg').allInnerTexts();
  expect(otherMessagesBefore.length).toBeGreaterThan(0);
  await expect(bubble(page, markerA)).toHaveCount(0);

  await page.evaluate(() => window.__releaseHeldLockQuery());
  await expect.poll(() => page.evaluate(() => window.__heldLockQueryFinished)).toBe(true);
  await page.waitForTimeout(300);
  await expect(page.locator('#chat-header-name')).toHaveText(otherConvoName);
  expect(await page.locator('#messages-area .msg').allInnerTexts()).toEqual(otherMessagesBefore);
  await expect(bubble(page, markerA)).toHaveCount(0);
});

test('a message two tabs hold is delivered once', async ({ page, context }) => {
  const text = unique('both tabs');
  const threadID = await openThread(page);
  await goOffline(page);
  await queueText(page, text);

  // The other tab claims and sends the message while this tab comes online;
  // exclusive pending claim prevents a duplicate submission.
  const other = await context.newPage();
  let release;
  const held = new Promise(resolve => { release = resolve; });
  await other.route(SEND_TEXT, async route => { await held; await route.continue(); });
  const second = other.waitForRequest(SEND_TEXT);
  await openThread(other);
  await second;
  let pageSendCount = 0;
  await page.route(SEND_TEXT, async route => { pageSendCount += 1; await route.continue(); });
  await goOnline(page);
  await page.waitForTimeout(300);
  expect(pageSendCount).toBe(0);
  const answered = other.waitForResponse(SEND_TEXT);
  release();
  expect((await answered).ok()).toBe(true);
  await expect.poll(() => savedTexts(other)).toEqual([]);
  await expect.poll(() => savedTexts(page)).toEqual([]);
  expect(pageSendCount).toBe(0);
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

test('a photo is saved in the browser once storage that would not open recovers', async ({ page }) => {
  const first = newPhoto();
  const second = newPhoto();
  await page.addInitScript(() => {
    const open = IDBFactory.prototype.open;
    IDBFactory.prototype.open = function () { throw new DOMException('broken', 'UnknownError'); };
    window.__repair = () => { IDBFactory.prototype.open = open; };
  });
  const threadID = await openThread(page);
  await goOffline(page);
  await page.locator('#file-input').setInputFiles({ name: 'first.png', mimeType: 'image/png', buffer: first });
  await page.locator('#send-btn').click();
  await expect(page.locator('#messages-area .msg img[src^="blob:"]')).toHaveCount(1);

  // Storage opens again, so the next photo is saved and would survive a reload.
  await page.evaluate(() => window.__repair());
  await page.locator('#file-input').setInputFiles({ name: 'second.png', mimeType: 'image/png', buffer: second });
  await page.locator('#send-btn').click();
  await expect(page.locator('#messages-area .msg img[src^="blob:"]')).toHaveCount(2);
  await expect.poll(() => storedFiles(page)).toEqual([second.toString('base64')]);

  await goOnline(page);
  await expect.poll(() => hasAttachment(page, threadID, first)).toBe(true);
  await expect.poll(() => hasAttachment(page, threadID, second)).toBe(true);
});

test('an earlier identical echo or unkeyed echo does not delete a held failed retry', async ({ page, request }) => {
  const text = unique('identical text');
  await forceLegacyStatus(page);
  const threadID = await openSignalThread(page);
  await queueFailedText(page, text);
  await page.route(SEND_TEXT, route => route.fulfill({ status: 500, json: { error: 'local persistence failed' } }));
  await page.locator('#compose-input').fill(text);
  await page.locator('#send-btn').click();
  await expect(bubble(page, text)).toHaveCount(2);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(2);
  await page.unroute(SEND_TEXT);
  const [firstItem, secondItem] = await saved(page);
  expect(firstItem.id).not.toBe(secondItem.id);
  expect([firstItem.status, secondItem.status]).toEqual(['failed', 'failed']);

  await request.post('/_e2e/messages', {
    data: {
      body: text,
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
      idempotency_key: firstItem.id,
    },
  });
  await request.post('/_e2e/messages', {
    data: {
      body: text,
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now() + 5_000,
      status: 'OUTGOING_DELIVERED',
    },
  });

  await openSignalThread(page);
  await expect.poll(async () => (await saved(page)).map(item => item.id)).toEqual([secondItem.id]);
  const secondBubble = bubble(page, text).filter({ has: page.locator('.msg-retry-send') });
  await expect(secondBubble).toHaveCount(1);
  await expect(secondBubble.locator('.msg-retry-send')).toBeVisible();

  await page.unroute('/api/status');
  await openSignalThread(page);
  await secondBubble.locator('.msg-retry-send').click();
  await expect.poll(() => saved(page)).toEqual([]);
  await expect.poll(() => delivered(page, threadID, [text])).toEqual([3]);
});

test('a Google failure report on a keyed media send preserves the failed retry and stored attachment', async ({ page, request }) => {
  const photo = newPhoto();
  await forceLegacyStatus(page);
  const threadID = await openThread(page);
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, route =>
    route.fulfill({ status: 500, json: { error: 'media upload failed' } }));
  await page.locator('#file-input').setInputFiles({ name: 'failed-media.png', mimeType: 'image/png', buffer: photo });
  await expect(page.locator('#send-btn')).toBeEnabled();
  await page.locator('#send-btn').click();
  const failedBubble = page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') });
  await expect(failedBubble).toHaveCount(1);
  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);
  const [failedItem] = await saved(page);
  expect(failedItem.type).toBe('media');
  await expect.poll(() => storedFiles(page)).toEqual([photo.toString('base64')]);

  // Inject a server row with the SAME idempotency_key whose status is OUTGOING_SENDING
  // (e.g. phone accepted photo, not yet delivered). Even when v2read includes
  // idempotency_key on the sending row, the page must keep the failed retry and attachment.
  const sendingResp = await request.post('/_e2e/messages', {
    data: {
      body: '[Photo]',
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now() - 1000,
      status: 'OUTGOING_SENDING',
      idempotency_key: failedItem.id,
      media_mime: 'image/png',
      media_base64: photo.toString('base64'),
    },
  });
  expect(sendingResp.ok()).toBe(true);
  await openThread(page);
  await expect.poll(async () => (await saved(page)).map(item => item.id)).toEqual([failedItem.id]);
  await expect(failedBubble.locator('.msg-retry-send')).toBeVisible();
  expect(await storedFiles(page)).toEqual([photo.toString('base64')]);

  // Inject a server row with the SAME idempotency_key whose status is OUTGOING_FAILED:FAILURE_2.
  // Neither the backend nor the frontend may count it as delivered.
  const failedResp = await request.post('/_e2e/messages', {
    data: {
      body: '[Photo]',
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_FAILED:FAILURE_2',
      idempotency_key: failedItem.id,
      media_mime: 'image/png',
      media_base64: photo.toString('base64'),
    },
  });
  expect(failedResp.ok()).toBe(true);

  await openThread(page);
  await expect.poll(async () => (await saved(page)).map(item => item.id)).toEqual([failedItem.id]);
  await expect(failedBubble.locator('.msg-retry-send')).toBeVisible();
  expect(await storedFiles(page)).toEqual([photo.toString('base64')]);

  // Also verify the frontend guard directly: even if a messages response carries
  // idempotency_key on an OUTGOING_FAILED* row, the page must NOT remove the retry.
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(threadID)}/messages\\?`), async route => {
    const response = await route.fetch();
    const msgs = await response.json();
    const patched = msgs.map(m => String(m.Status || '').toUpperCase().includes('FAILED')
      ? { ...m, idempotency_key: failedItem.id }
      : m);
    await route.fulfill({ response, json: patched });
  });
  await openThread(page);
  await expect.poll(async () => (await saved(page)).map(item => item.id)).toEqual([failedItem.id]);
  await expect(failedBubble.locator('.msg-retry-send')).toBeVisible();
  expect(await storedFiles(page)).toEqual([photo.toString('base64')]);
  await page.unroute(new RegExp(`/api/conversations/${encodeURIComponent(threadID)}/messages\\?`));

  // Verify the server API also omits idempotency_key on the OUTGOING_FAILED* row.
  const msgsResp = await page.request.get(`/api/conversations/${encodeURIComponent(threadID)}/messages?limit=50`);
  const failedServerMsgs = (await msgsResp.json()).filter(m => String(m.Status || '').toUpperCase().includes('FAILED'));
  expect(failedServerMsgs.length).toBeGreaterThan(0);
  expect(failedServerMsgs.every(m => !m.idempotency_key)).toBe(true);

  let retriedKey = '';
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async route => {
    const postData = route.request().postData() || '';
    const match = /name="idempotency_key"\r\n\r\n([^\r\n]+)/.exec(postData);
    retriedKey = match ? match[1] : '';
    await route.fulfill({ status: 202, json: { outbox_id: 'ob-media-retry', local_message_id: failedItem.id, state: 'queued', status: 'SUCCESS', success: true } });
  });
  await failedBubble.locator('.msg-retry-send').click();
  await expect.poll(() => retriedKey).toBe(failedItem.id);
  await expect.poll(() => saved(page)).toEqual([]);
  await expect.poll(() => storedFiles(page)).toEqual([]);
});

test('an in-flight attachment retry keeps its stored bytes when another tab sees it confirmed', async ({ page, context, request }) => {
  const photo = newPhoto();
  await forceLegacyStatus(page);
  const threadID = await openSignalThread(page);
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, route =>
    route.fulfill({ status: 500, json: { error: 'media upload failed' } }));
  await page.locator('#file-input').setInputFiles({ name: 'inflight-media.png', mimeType: 'image/png', buffer: photo });
  await expect(page.locator('#send-btn')).toBeEnabled();
  await page.locator('#send-btn').click();
  const failedBubble = page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') });
  await expect(failedBubble).toHaveCount(1);
  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);
  const [{ id }] = await saved(page);

  const other = await context.newPage();
  await forceLegacyStatus(other);
  await openSignalThread(other);
  await expect(other.locator('#messages-area .msg .msg-retry-send')).toBeVisible();

  await page.route(/\/messages\?/, () => {});
  let release;
  const held = new Promise(resolve => { release = resolve; });
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async route => {
    await held;
    await route.fulfill({ status: 202, json: { outbox_id: 'ob-inflight-media', local_message_id: id, state: 'queued', status: 'SUCCESS', success: true } });
  });
  const inFlight = page.waitForRequest(/\/api\/(send-media|v1\/outbox\/media)$/);
  await failedBubble.locator('.msg-retry-send').click();
  await inFlight;
  await expect.poll(() => savedStatuses(page)).toEqual(['sending']);

  // Age both sending_at and lease_at past 60s; with live Web Locks held, other tab must still keep it.
  await page.evaluate((targetID) => {
    const raw = JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]');
    const updated = raw.map(item => item && item.id === targetID
      ? { ...item, sending_at: Date.now() - 120_000, lease_at: Date.now() - 120_000 }
      : item);
    localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify(updated));
  }, id);

  await request.post('/_e2e/messages', {
    data: {
      body: '[Photo]',
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
      idempotency_key: id,
    },
  });
  await expect(other.locator('#messages-area .msg .msg-retry-send')).toHaveCount(0);
  expect(await savedStatuses(page)).toEqual(['sending']);
  expect(await storedFiles(page)).toEqual([photo.toString('base64')]);

  const answered = page.waitForResponse(/\/api\/(send-media|v1\/outbox\/media)$/);
  release();
  expect((await answered).ok()).toBe(true);
  await expect.poll(() => saved(page)).toEqual([]);
  await expect.poll(() => storedFiles(page)).toEqual([]);
});

test('a V2 rejected replay rotates the key on Send again, clears even if response is lost, and Dismiss removes a failed send', async ({ page }) => {
  const photo = newPhoto();
  const text = unique('v2 rotated text');
  const threadID = await openThread(page);
  await page.route(/\/api\/v1\/outbox\/messages$/, route =>
    route.fulfill({ status: 200, json: { outbox_id: 'ob-rejected', local_message_id: 'loc-rejected', state: 'rejected', deduplicated: true, error_detail: 'Provider rejected' } }));
  await page.locator('#compose-input').fill(text);
  await page.locator('#send-btn').click();
  const failedBubble = bubble(page, text).filter({ has: page.locator('.msg-retry-send') });
  await expect(failedBubble).toHaveCount(1);
  await expect(failedBubble.locator('.msg-retry-send')).toHaveText('Send again (may duplicate)');
  await expect(failedBubble.locator('.msg-dismiss-send')).toBeVisible();
  const [rejectedItem] = await saved(page);

  // Send again rotates v2_idempotency_key; even if that response fails/is lost,
  // the confirmed echo carrying the rotated key removes the queue item naturally.
  await page.unroute(/\/api\/v1\/outbox\/messages$/);
  let sentV2Key = '';
  await page.route(/\/api\/v1\/outbox\/messages$/, async route => {
    const payload = JSON.parse(route.request().postData() || '{}');
    sentV2Key = payload.idempotency_key || '';
    await route.fulfill({ status: 500, json: { error: 'lost response' } });
  });
  await failedBubble.locator('.msg-retry-send').click();
  await expect.poll(() => sentV2Key).not.toBe('');
  expect(sentV2Key).not.toBe(rejectedItem.id);
  await expect(failedBubble.locator('.msg-retry-send')).toHaveText('Retry');

  await page.unroute(/\/api\/v1\/outbox\/messages$/);
  await forceLegacyStatus(page);
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(threadID)}/messages\\?`), async route => {
    const response = await route.fetch();
    const msgs = await response.json();
    await route.fulfill({
      response,
      json: [
        {
          MessageID: `msg-rot-${Date.now()}`,
          ConversationID: threadID,
          Body: text,
          IsFromMe: true,
          TimestampMS: Date.now(),
          Status: 'OUTGOING_DELIVERED',
          idempotency_key: sentV2Key,
        },
        ...msgs,
      ],
    });
  });
  await openThread(page);
  await expect.poll(() => saved(page)).toEqual([]);
  await page.unroute(new RegExp(`/api/conversations/${encodeURIComponent(threadID)}/messages\\?`));

  // Also verify Dismiss removes a failed media send + IDB attachment.
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, route =>
    route.fulfill({ status: 500, json: { error: 'media upload failed' } }));
  await page.locator('#file-input').setInputFiles({ name: 'dismiss-media.png', mimeType: 'image/png', buffer: photo });
  await page.locator('#send-btn').click();
  const mediaFailedBubble = page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') });
  await expect(mediaFailedBubble).toHaveCount(1);
  await mediaFailedBubble.locator('.msg-dismiss-send').click();
  await expect(mediaFailedBubble).toHaveCount(0);
  await expect.poll(() => saved(page)).toEqual([]);
  await expect.poll(() => storedFiles(page)).toEqual([]);
});

test('without Web Locks query, another tab does not prune an active sending attachment', async ({ page, context, request }) => {
  const photo = newPhoto();
  await forceLegacyStatus(page);
  const threadID = await openSignalThread(page);
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, route =>
    route.fulfill({ status: 500, json: { error: 'media upload failed' } }));
  await page.locator('#file-input').setInputFiles({ name: 'nolock-media.png', mimeType: 'image/png', buffer: photo });
  await expect(page.locator('#send-btn')).toBeEnabled();
  await page.locator('#send-btn').click();
  const failedBubble = page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') });
  await expect(failedBubble).toHaveCount(1);
  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);
  const [{ id }] = await saved(page);

  const other = await context.newPage();
  await forceLegacyStatus(other);
  await other.addInitScript(() => {
    if (navigator.locks) {
      Object.defineProperty(navigator.locks, 'query', { value: undefined, configurable: true });
    }
  });
  await openSignalThread(other);
  await expect(other.locator('#messages-area .msg .msg-retry-send')).toBeVisible();

  await page.route(/\/messages\?/, () => {});
  let release;
  const held = new Promise(resolve => { release = resolve; });
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async route => {
    await held;
    await route.fulfill({ status: 202, json: { outbox_id: 'ob-nolock', local_message_id: id, state: 'queued', status: 'SUCCESS', success: true } });
  });
  const inFlight = page.waitForRequest(/\/api\/(send-media|v1\/outbox\/media)$/);
  await failedBubble.locator('.msg-retry-send').click();
  await inFlight;
  await expect.poll(() => savedStatuses(page)).toEqual(['sending']);

  // While held is still active, age sending_at past 60s while keeping lease_at fresh
  // (simulating heartbeat renewal without navigator.locks.query): other tab must NOT prune it.
  await page.evaluate((targetID) => {
    const raw = JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]');
    const updated = raw.map(item => item && item.id === targetID
      ? { ...item, sending_at: Date.now() - 120_000, lease_at: Date.now() }
      : item);
    localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify(updated));
  }, id);
  await request.post('/_e2e/messages', {
    data: {
      body: '[Photo]',
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
      idempotency_key: id,
    },
  });
  await expect(other.locator('#messages-area .msg .msg-retry-send')).toHaveCount(0);
  expect(await savedStatuses(page)).toEqual(['sending']);
  expect(await storedFiles(page)).toEqual([photo.toString('base64')]);

  // Finish the held upload, then simulate an abandoned sending entry without
  // Web Locks (aged lease_at, sender closed) with stored bytes present before
  // cleanup, and verify other prunes both the entry and its IDB attachment bytes.
  const answered = page.waitForResponse(/\/api\/(send-media|v1\/outbox\/media)$/);
  release();
  expect((await answered).ok()).toBe(true);
  await expect.poll(() => saved(page)).toEqual([]);

  // Now queue a second photo that fails, confirm it on the server, and mark it
  // abandoned (aged lease_at, no sender); verify other prunes both entry and IDB bytes.
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, route =>
    route.fulfill({ status: 500, json: { error: 'media upload failed' } }));
  await page.locator('#file-input').setInputFiles({ name: 'abandoned-nolock.png', mimeType: 'image/png', buffer: photo });
  await page.locator('#send-btn').click();
  await expect(failedBubble).toHaveCount(1);
  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);
  const [{ id: abandonedID }] = await saved(page);
  expect(await storedFiles(other)).toEqual([photo.toString('base64')]);
  await page.evaluate(({ targetID, convoID }) => {
    localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify([{
      id: targetID,
      conversation_id: convoID,
      platform: 'signal',
      type: 'media',
      file_name: 'abandoned-nolock.png',
      mime_type: 'image/png',
      file_size: 91,
      timestamp_ms: Date.now() - 120_000,
      sending_at: Date.now() - 120_000,
      lease_at: Date.now() - 120_000,
      status: 'sending',
    }]));
  }, { targetID: abandonedID, convoID: threadID });
  await request.post('/_e2e/messages', {
    data: {
      body: '[Photo]',
      conversation_id: SIGNAL_THREAD_LEGACY_ID,
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
      idempotency_key: abandonedID,
    },
  });
  await openSignalThread(other);
  await expect.poll(() => saved(other)).toEqual([]);
  await expect.poll(() => storedFiles(other)).toEqual([]);
});

test('concurrent Retry and Dismiss without Web Locks preserves the retried attachment', async ({ page, context }) => {
  const photo = newPhoto();
  const disableLocks = p => p.addInitScript(() => {
    Object.defineProperty(navigator, 'locks', { value: undefined, configurable: true });
  });
  await disableLocks(page);
  await openThread(page);
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, route =>
    route.fulfill({ status: 500, json: { error: 'media upload failed' } }));
  await page.locator('#file-input').setInputFiles({ name: 'concurrent-nolock.png', mimeType: 'image/png', buffer: photo });
  await page.locator('#send-btn').click();
  const failedBubble = page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') });
  await expect(failedBubble).toHaveCount(1);
  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);

  const other = await context.newPage();
  await disableLocks(other);
  await openThread(other);
  const otherFailedBubble = other.locator('#messages-area .msg').filter({ has: other.locator('.msg-dismiss-send') });
  await expect(otherFailedBubble).toHaveCount(1);

  let release;
  const held = new Promise(resolve => { release = resolve; });
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async route => {
    await held;
    await route.fulfill({ status: 202, json: { outbox_id: 'ob-concurrent', local_message_id: 'loc-concurrent', state: 'queued', status: 'SUCCESS', success: true } });
  });
  const inFlight = page.waitForRequest(/\/api\/(send-media|v1\/outbox\/media)$/);
  await Promise.all([
    failedBubble.locator('.msg-retry-send').click(),
    otherFailedBubble.locator('.msg-dismiss-send').click(),
  ]);
  await inFlight;
  expect(await savedStatuses(page)).toEqual(['sending']);
  expect(await storedFiles(page)).toEqual([photo.toString('base64')]);

  const answered = page.waitForResponse(/\/api\/(send-media|v1\/outbox\/media)$/);
  release();
  expect((await answered).ok()).toBe(true);
  await expect.poll(() => saved(page)).toEqual([]);
  await expect.poll(() => storedFiles(page)).toEqual([]);
});

test('unconfirmed Google statuses keep failed media retry and failed Dismiss preserves queue + IDB bytes', async ({ page }) => {
  const photo = newPhoto();
  const threadID = await openThread(page);
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, route =>
    route.fulfill({ status: 500, json: { error: 'media upload failed' } }));
  await page.locator('#file-input').setInputFiles({ name: 'unconfirmed.png', mimeType: 'image/png', buffer: photo });
  await page.locator('#send-btn').click();
  const failedBubble = page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') });
  await expect(failedBubble).toHaveCount(1);
  const [failedItem] = await saved(page);
  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);

  let mockStatus = 'sent';
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(threadID)}/messages\\?`), async route => {
    const response = await route.fetch();
    const msgs = await response.json();
    await route.fulfill({
      response,
      json: [
        {
          MessageID: `msg-unconf-${Date.now()}`,
          ConversationID: threadID,
          Body: '[Photo]',
          IsFromMe: true,
          TimestampMS: Date.now(),
          Status: mockStatus,
          SourcePlatform: 'sms',
          idempotency_key: failedItem.id,
        },
        ...msgs,
      ],
    });
  });

  for (const status of ['sent', 'OUTGOING_SENT', 'unknown', '']) {
    mockStatus = status;
    await openThread(page);
    await expect.poll(async () => (await saved(page)).map(item => item.id)).toEqual([failedItem.id]);
    await expect(failedBubble.locator('.msg-retry-send')).toBeVisible();
    expect(await storedFiles(page)).toEqual([photo.toString('base64')]);
  }

  // If Dismiss cannot persist to localStorage, neither the queue entry nor IDB bytes are deleted.
  await page.evaluate(() => {
    const origSetItem = Storage.prototype.setItem;
    window.__origSetItem = origSetItem;
    Storage.prototype.setItem = function (k, v) {
      if (k === 'openmessage.pendingSends.v1') throw new Error('quota');
      return origSetItem.call(this, k, v);
    };
  });
  await failedBubble.locator('.msg-dismiss-send').click();
  await expect(page.locator('#thread-feedback')).toContainText('Unable to dismiss message in browser storage.');
  await expect(page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') })).toHaveCount(1);
  expect(await saved(page)).toHaveLength(1);
  expect(await storedFiles(page)).toEqual([photo.toString('base64')]);
  await page.evaluate(() => {
    if (window.__origSetItem) Storage.prototype.setItem = window.__origSetItem;
  });
  await page.reload();
  await openThread(page);
  await expect(page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') })).toHaveCount(1);
  expect(await saved(page)).toHaveLength(1);
  expect(await storedFiles(page)).toEqual([photo.toString('base64')]);

  // Confirm affirmative OUTGOING_COMPLETE clears the failed retry.
  mockStatus = 'OUTGOING_COMPLETE';
  await openThread(page);
  await expect.poll(() => saved(page)).toEqual([]);
  await expect.poll(() => storedFiles(page)).toEqual([]);
});

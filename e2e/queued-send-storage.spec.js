const { test, expect } = require('@playwright/test');

test.use({ viewport: { width: 1280, height: 800 } });

const LIST = 'openmessage.pendingSends.v1';
const SEND_TEXT = /\/api\/(send|v1\/outbox\/messages)$/;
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

test('a retry survives another tab that finds the message already sent', async ({ page, context, request }) => {
  const text = unique('sent twice on purpose');
  const threadID = await openThread(page);
  await queueFailedText(page, text);
  const other = await context.newPage();
  await openThread(other);
  await expect(bubble(other, text).locator('.msg-retry-send')).toBeVisible();

  // This tab shows nothing new, so only the other one sees the phone's copy.
  await page.route(/\/messages\?/, () => {});
  await goOffline(page);
  await bubble(page, text).locator('.msg-retry-send').click();
  await expect.poll(() => savedStatuses(page)).toEqual(['pending']);
  await request.post('/_e2e/messages', {
    data: {
      body: text,
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
    },
  });
  await expect(bubble(other, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedStatuses(page)).toEqual(['pending']);
});

test('an in-flight retry survives another tab that finds the message already sent', async ({ page, context, request }) => {
  const text = unique('sent while retrying');
  const threadID = await openThread(page);
  await queueFailedText(page, text);
  const other = await context.newPage();
  await openThread(other);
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
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
    },
  });
  await expect(bubble(other, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedStatuses(page)).toEqual(['sending']);

  const answered = page.waitForResponse(SEND_TEXT);
  release();
  expect((await answered).ok()).toBe(true);
  await expect.poll(() => savedTexts(page)).toEqual([]);
  await expect.poll(() => delivered(page, threadID, [text])).toEqual([2]);
});

test('an abandoned sending entry is removed once confirmed', async ({ page, context, request }) => {
  const text = unique('abandoned mid-send');
  await openThread(page);
  await queueFailedText(page, text);
  const other = await context.newPage();
  await openThread(other);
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
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
    },
  });
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedTexts(page)).toEqual([]);

  await page.reload();
  await expect(bubble(page, text)).toHaveCount(1);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedTexts(page)).toEqual([]);
});

test('a confirmed retry is removed after its sending tab closes even without a matching message on the next fetch', async ({ page, context, request }) => {
  const text = unique('confirmed then closed');
  await openThread(page);
  await queueFailedText(page, text);
  const other = await context.newPage();
  await openThread(other);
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
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: Date.now(),
      status: 'OUTGOING_DELIVERED',
    },
  });
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
  expect(await savedStatuses(page)).toEqual(['sending']);

  // Once the sending tab closes and another thread with only incoming messages
  // fetches, the remembered sending entry is pruned because its lock is gone.
  await other.close();
  await page.locator('#conversation-list .convo-name').getByText('Weekend Hiking Group', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Weekend Hiking Group');
  await expect.poll(() => savedTexts(page)).toEqual([]);

  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await expect(bubble(page, text)).toHaveCount(1);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);

  await page.reload();
  await expect(bubble(page, text)).toHaveCount(1);
  await expect(bubble(page, text).locator('.msg-retry-send')).toHaveCount(0);
});

test('one confirming fetch removes failed and abandoned retries while keeping a held retry', async ({ page, context, request }) => {
  const texts = [unique('retried in flight'), unique('abandoned retry'), unique('confirmed failed')];
  const threadID = await openThread(page);
  await queueFailedText(page, texts[0]);
  await queueFailedText(page, texts[1]);
  await queueFailedText(page, texts[2]);
  const [retriedItem] = await saved(page);
  const retriedID = retriedItem.id;

  const other = await context.newPage();
  await openThread(other);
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
  await openThread(abandoned);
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
        conversation_id: 'conv1',
        is_from_me: true,
        sender_name: 'Me',
        sender_number: '+15551234567',
        timestamp_ms: Date.now() + i,
        status: 'OUTGOING_DELIVERED',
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
  await expect.poll(() => delivered(page, threadID, texts)).toEqual([2, 1, 1]);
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

test('a stale thread poll aborted after querying send locks does not overwrite the new conversation', async ({ page, context, request }) => {
  await openThread(page);
  const failedText = unique('holding lock');
  await queueFailedText(page, failedText);

  const other = await context.newPage();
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

// Keeps the next attachment's IndexedDB save open until window.__endSave(),
// which lets it finish, or makes it fail if called with true.
const holdNextSave = page => page.evaluate(() => {
  const put = IDBObjectStore.prototype.put;
  IDBObjectStore.prototype.put = function (...args) {
    IDBObjectStore.prototype.put = put;
    const request = put.apply(this, args);
    let end = null;
    window.__endSave = fail => { end = { fail }; };
    const wait = () => {
      if (!end) {
        this.count().onsuccess = wait;
      } else if (end.fail) {
        this.transaction.abort();
      }
    };
    request.addEventListener('success', wait);
    return request;
  };
});

// Records the send requests of every tab, and whether each came before `released()`.
async function watchSends(context) {
  const sends = [];
  let isReleased = false;
  await context.route(/\/api\/(send|send-media|v1\/outbox\/(messages|media))$/, route => {
    sends.push({ url: route.request().url(), early: !isReleased });
    return route.continue();
  });
  return { sends, released: () => { isReleased = true; } };
}

async function attach(page, name, photo) {
  await page.locator('#file-input').setInputFiles({ name, mimeType: 'image/png', buffer: photo });
  await expect(page.locator('#attach-name')).toHaveText(name);
}

const unsavedNote = "Couldn't save this attachment in the browser";
const retryButtons = page => page.locator('#messages-area .msg-retry-send');

test('a photo the browser cannot save shows as failed, and Retry sends it', async ({ page, context }) => {
  const text = unique('text with an unsaved photo');
  const photo = newPhoto();
  const { sends } = await watchSends(context);
  const threadID = await openThread(page);
  await page.evaluate(() => {
    IDBObjectStore.prototype.put = function () { throw new DOMException('full', 'QuotaExceededError'); };
  });

  await attach(page, 'unsaved.png', photo);
  await page.locator('#compose-input').fill(text);
  await page.locator('#send-btn').click();

  await expect(page.locator('#thread-feedback')).toContainText(unsavedNote);
  await expect(page.locator('#compose-input')).toHaveValue('');
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await expect.poll(() => delivered(page, threadID, [text])).toEqual([1]);
  await expect.poll(() => saved(page)).toEqual([expect.objectContaining({
    type: 'media',
    file_name: 'unsaved.png',
    status: 'failed',
    last_error: expect.stringContaining(unsavedNote),
  })]);
  expect(await hasAttachment(page, threadID, photo)).toBe(false);
  expect(sends).toHaveLength(1);

  // Retry sends the copy this page still holds.
  await expect(retryButtons(page)).toHaveCount(1);
  await retryButtons(page).click();
  await expect.poll(() => hasAttachment(page, threadID, photo)).toBe(true);
  await expect.poll(() => saved(page)).toEqual([]);
  expect(sends).toHaveLength(2);
});

test('a photo whose save fails after the write shows as failed, and Retry sends it', async ({ page, context }) => {
  const photo = newPhoto();
  const { sends } = await watchSends(context);
  const threadID = await openThread(page);
  await holdNextSave(page);

  await attach(page, 'aborted.png', photo);
  await page.locator('#send-btn').click();
  await page.waitForFunction(() => window.__endSave);
  await page.evaluate(() => window.__endSave(true));

  await expect(page.locator('#thread-feedback')).toContainText(unsavedNote);
  await expect.poll(() => savedStatuses(page)).toEqual(['failed']);
  expect(sends).toEqual([]);

  await retryButtons(page).click();
  await expect.poll(() => hasAttachment(page, threadID, photo)).toBe(true);
  await expect.poll(() => saved(page)).toEqual([]);
  expect(sends).toHaveLength(1);
});

test('nothing in a batch goes out before its photo is saved, and typing meanwhile is kept', async ({ page, context }) => {
  const control = unique('queued before the photo');
  // What is typed next starts with what was sent.
  const sent = unique('Yes');
  const typed = `${sent} and more`;
  const photo = newPhoto();
  const { sends, released } = await watchSends(context);
  const threadID = await openThread(page);
  await goOffline(page);
  await queueText(page, control);

  await holdNextSave(page);
  await attach(page, 'slow.png', photo);
  await page.locator('#compose-input').fill(sent);
  await page.locator('#send-btn').click();
  await page.waitForFunction(() => window.__endSave);
  await expect(page.locator('#compose-input')).toHaveValue('');

  // Going online sends what was already queued, while the photo is still being saved.
  await goOnline(page);
  await expect.poll(() => delivered(page, threadID, [control])).toEqual([1]);
  await page.locator('#compose-input').press('ControlOrMeta+a');
  await page.locator('#compose-input').pressSequentially(typed);

  released();
  await page.evaluate(() => window.__endSave());
  await expect.poll(() => delivered(page, threadID, [sent, typed])).toEqual([1, 0]);
  await expect.poll(() => hasAttachment(page, threadID, photo)).toBe(true);
  await expect.poll(() => saved(page)).toEqual([]);
  expect(sends.filter(send => send.early)).toHaveLength(1);
  expect(sends).toHaveLength(3);
  await expect(page.locator('#compose-input')).toHaveValue(typed);
});

test('attachments are saved again once browser storage that would not open recovers', async ({ page, context }) => {
  const first = newPhoto();
  const second = newPhoto();
  await page.addInitScript(() => {
    const open = IDBFactory.prototype.open;
    IDBFactory.prototype.open = function () { throw new DOMException('broken', 'UnknownError'); };
    window.__repair = () => { IDBFactory.prototype.open = open; };
  });
  const { sends } = await watchSends(context);
  const threadID = await openThread(page);

  await attach(page, 'first.png', first);
  await page.locator('#send-btn').click();
  await expect(page.locator('#thread-feedback')).toContainText(unsavedNote);
  await expect.poll(() => savedStatuses(page)).toEqual(['failed']);

  await page.evaluate(() => window.__repair());
  await attach(page, 'second.png', second);
  await page.locator('#send-btn').click();
  await expect.poll(() => hasAttachment(page, threadID, second)).toBe(true);
  await expect.poll(() => savedStatuses(page)).toEqual(['failed']);
  expect(sends).toHaveLength(1);
});

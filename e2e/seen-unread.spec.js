const { test, expect } = require('@playwright/test');

const ONE_PIXEL_PNG_BASE64 =
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==';
// SMS. Other specs look for the oldest messages in Sarah Chen's chat, and a thread loads
// only the newest 100, so nothing here adds to that chat.
const david = { id: 'conv6', name: 'David Kim', number: '+14085550108' };
const lisa = { id: 'conv5', name: 'Lisa Rodriguez', number: '+12025550109' }; // WhatsApp
const taylor = { id: 'signal:+14155550115', name: 'Taylor Price', number: '+14155550115' };
// Taller than the thread's view.
const tall = Array.from({ length: 60 }, (_, i) => `Line ${i + 1}`).join('\n');

const message = (page, id) => page.locator(`#messages-area .msg[data-msg-id="${id}"]`);
const unread = (page, chat) => page.locator('#conversation-list .convo-item')
  .filter({ has: page.getByText(chat.name, { exact: true }) }).first().locator('.convo-unread');
const sentReceipts = async request => (await request.get('/_e2e/read-receipts')).json();

async function storedChats(request) {
  return (await request.get('/api/conversations?limit=200')).json();
}

async function storedChat(request, chat) {
  return (await storedChats(request)).find(conversation => conversation.Name === chat.name);
}

async function resetServer(request) {
  await request.post('/api/settings', { data: { read_receipts: { global_default: false } } });
  for (const { ConversationID, UnreadCount } of await storedChats(request)) {
    if (UnreadCount) await request.post('/api/mark-read', { data: { conversation_id: ConversationID } });
  }
  await request.delete('/_e2e/read-receipts');
}

// Just after the chat's newest message, so it is new whatever times other tests used there.
async function nextTime(request, chat) {
  const { ConversationID } = await storedChat(request, chat);
  const [newest] = await (await request.get(`/api/conversations/${encodeURIComponent(ConversationID)}/messages?limit=1`)).json();
  return newest.TimestampMS + 1;
}

// Adds a message, at the next time unless the data has one. Returns its ID and time.
async function receive(request, chat, data = {}) {
  const at = data.timestamp_ms || await nextTime(request, chat);
  const response = await request.post('/_e2e/messages', {
    data: {
      conversation_id: chat.id, body: `Seen check ${at}`, sender_name: chat.name, sender_number: chat.number, ...data, timestamp_ms: at,
    },
  });
  expect(response.ok()).toBe(true);
  return { id: (await response.json()).v2_message_id, at };
}

async function openChat(page, chat) {
  await page.locator('#conversation-list .convo-name').getByText(chat.name, { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText(chat.name);
  await expect(page.locator('#messages-area .msg').last()).toBeInViewport();
  // The first scroll to the bottom ignores the reader for 180 ms.
  await page.waitForTimeout(400);
}

async function scrollBy(page, distance) {
  await page.locator('#messages-area').evaluate(async (el, by) => {
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: by }));
    el.scrollTop += by;
    // The page learns of a scroll in the next frame. A message before then could still move the thread.
    await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
  }, distance);
}

// Scrolls until the message's top is this share of the view's height below its top.
async function scrollTopTo(page, id, share) {
  await scrollBy(page, await message(page, id).evaluate((el, by) => {
    const view = el.closest('#messages-area').getBoundingClientRect();
    return el.getBoundingClientRect().top - view.top - by * view.height;
  }, share));
}

async function setFocus(page, focused) {
  await page.evaluate(value => {
    if (!value) {
      Object.defineProperty(document, 'hasFocus', { configurable: true, value: () => false });
      return;
    }
    delete document.hasFocus;
    window.dispatchEvent(new Event('focus'));
  }, focused);
}

// Records what the page posts to /api/mark-read from here on.
function recordMarks(page) {
  const marks = [];
  page.on('request', sent => {
    if (new URL(sent.url()).pathname === '/api/mark-read') marks.push(sent.postDataJSON());
  });
  return marks;
}

const times = marks => marks.filter(mark => 'up_to_ms' in mark).map(mark => mark.up_to_ms);

// Handles the page's requests to mark up to this time. All others go through.
async function routeMark(page, at, handler) {
  await page.route('**/api/mark-read', route =>
    (route.request().postDataJSON().up_to_ms === at ? handler(route) : route.continue()));
}

const failMark = route => route.fulfill({ status: 500, json: { error: 'busy' } });

// A wait that the test ends. The cleanup ends it too, so a failed test leaves no request held.
const held = [];
function hold() {
  let release;
  const released = new Promise(resolve => { release = resolve; });
  held.push(release);
  return { released, release };
}

// Holds the page's requests for the list from here on, until the returned function is called.
async function holdList(page) {
  const { released, release } = hold();
  await page.route(url => url.pathname === '/api/conversations', async route => {
    await released;
    await route.continue();
  });
  return release;
}

async function expectCleared(page, request, chat, options) {
  await expect.poll(async () => (await storedChat(request, chat)).UnreadCount, options).toBe(0);
  await expect(unread(page, chat)).toHaveCount(0);
}

async function expectStaysUnread(page, request, chat, count = 1) {
  await expect(unread(page, chat)).toHaveText(String(count));
  await page.waitForTimeout(400);
  expect((await storedChat(request, chat)).UnreadCount).toBe(count);
  await expect(unread(page, chat)).toHaveText(String(count));
}

// The cover lies over the message from near its top to near its end.
async function expectCoveredBy(page, id, cover) {
  await expect.poll(() => message(page, id).evaluate((el, selector) => {
    const r = el.getBoundingClientRect();
    return [0.3, 0.6, 0.9].every(share =>
      !!document.elementFromPoint(r.left + r.width / 2, r.top + r.height * share)?.closest(selector));
  }, cover)).toBe(true);
}

test.beforeEach(async ({ page, request }) => {
  await resetServer(request);
  await page.goto('/');
});

test.afterEach(async ({ page, request }) => {
  held.splice(0).forEach(release => release());
  await page.unrouteAll({ behavior: 'wait' });
  await resetServer(request);
});

for (const [what, chat, data] of [
  ['an SMS', david],
  ['a WhatsApp message', lisa],
  ['a Signal message', taylor],
  ['a photo without a caption', lisa, { body: '[Photo]', media_mime: 'image/png', media_base64: ONE_PIXEL_PNG_BASE64 }],
]) {
  test(`${what} on screen in the open chat is marked read, with receipts off`, async ({ page, request }) => {
    await openChat(page, chat);
    const marks = recordMarks(page);
    const { at } = await receive(request, chat, data);
    await expect.poll(() => times(marks)).toContain(at);
    await expectCleared(page, request, chat);
    await expect(page).toHaveTitle('OpenMessage');
    expect(Math.max(...times(marks))).toBe(at);
    expect(await sentReceipts(request)).toEqual([]);
  });
}

test('a message below the view stays unread until you scroll to it', async ({ page, request }) => {
  await receive(request, lisa, { body: tall });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  const marks = recordMarks(page);
  await scrollBy(page, -500);
  const { id } = await receive(request, lisa, { body: tall });
  await expect(message(page, id)).toBeAttached();
  await expectStaysUnread(page, request, lisa);
  await expect(message(page, id)).not.toBeInViewport();
  // Its first 100 pixels are not enough.
  await scrollBy(page, await message(page, id).evaluate(el =>
    el.getBoundingClientRect().top + 100 - el.closest('#messages-area').getBoundingClientRect().bottom));
  await expect(message(page, id)).toBeInViewport();
  await expectStaysUnread(page, request, lisa);
  // With the count still above 0, no time is sent twice.
  expect(times(marks)).toEqual([...new Set(times(marks))]);
  await scrollBy(page, 5000);
  await expectCleared(page, request, lisa);
});

test('a message that arrives without focus or in a hidden window stays unread until you are back', async ({ page, request }) => {
  await openChat(page, lisa);
  await setFocus(page, false);
  const { id } = await receive(request, lisa);
  await expect(message(page, id)).toBeInViewport();
  await expectStaysUnread(page, request, lisa);
  await setFocus(page, true);
  await expectCleared(page, request, lisa);

  await page.evaluate(() => {
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' });
  });
  await receive(request, lisa);
  await expectStaysUnread(page, request, lisa);
  await page.evaluate(() => {
    delete document.visibilityState;
    document.dispatchEvent(new Event('visibilitychange'));
  });
  await expectCleared(page, request, lisa);
});

test('a message behind an open photo stays unread until the photo closes', async ({ page, request }) => {
  const photo = await receive(request, lisa, { body: '[Photo]', media_mime: 'image/png', media_base64: ONE_PIXEL_PNG_BASE64 });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  await message(page, photo.id).locator('.msg-media img').click();
  await expect(page.locator('.msg-image-fullscreen')).toBeVisible();
  const { id } = await receive(request, lisa);
  await expect(message(page, id)).toBeInViewport();
  await expectStaysUnread(page, request, lisa);
  await page.keyboard.press('Escape');
  await expectCleared(page, request, lisa);
});

for (const [what, close] of [
  ['Escape', page => page.keyboard.press('Escape')],
  ['a click', page => page.locator('#attach-btn').click()],
]) {
  test(`a message under the attachment menu stays unread until ${what} closes the menu`, async ({ page, request }) => {
    await openChat(page, lisa);
    // Another handler may stop the event.
    await page.evaluate(() => {
      for (const name of ['pointerup', 'keyup']) document.body.addEventListener(name, event => event.stopPropagation());
    });
    await page.locator('#attach-btn').click();
    await expect(page.locator('#context-menu')).toBeVisible();
    const { id } = await receive(request, lisa);
    await expect(message(page, id)).toBeInViewport();
    await expectCoveredBy(page, id, '#context-menu');
    await expectStaysUnread(page, request, lisa);
    await close(page);
    await expect(page.locator('#context-menu')).toBeHidden();
    await expectCleared(page, request, lisa);
  });
}

test('a message that something mostly covers stays unread until it is uncovered', async ({ page, request }) => {
  await openChat(page, lisa);
  await setFocus(page, false);
  const { id } = await receive(request, lisa, { body: tall });
  await expect(message(page, id)).toBeAttached();
  await expectStaysUnread(page, request, lisa);
  // The message fills three quarters of the view. The cover leaves its middle free,
  // but less than half of the view shows the message.
  await scrollTopTo(page, id, 0.25);
  await page.locator('#messages-area').evaluate(el => {
    const view = el.getBoundingClientRect();
    const cover = document.createElement('div');
    cover.id = 'test-cover';
    cover.style.cssText = `position: fixed; z-index: 99999; background: gray; left: ${view.left}px; width: ${view.width}px;
      top: ${view.top + view.height * 0.25}px; height: ${view.height * 0.75 * 0.44}px`;
    document.body.append(cover);
  });
  await page.waitForTimeout(300);
  await setFocus(page, true);
  await expectStaysUnread(page, request, lisa);
  await page.evaluate(() => document.getElementById('test-cover').remove());
  await setFocus(page, true);
  await expectCleared(page, request, lisa);
});

// WhatsApp times are whole seconds, so a burst can share one.
test('a message below the view stays unread when the one on screen has the same time', async ({ page, request }) => {
  await openChat(page, lisa);
  await setFocus(page, false);
  const first = await receive(request, lisa, { body: tall });
  const second = await receive(request, lisa, { body: tall, timestamp_ms: first.at });
  await expect(message(page, second.id)).toBeAttached();
  await expectStaysUnread(page, request, lisa, 2);
  // The IDs decide which of the two is lower. The upper one fills the view.
  await page.locator('#messages-area').evaluate(el => {
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -100 }));
    const upper = Array.from(el.querySelectorAll('.msg.received')).at(-2);
    el.scrollTop += upper.getBoundingClientRect().bottom - el.getBoundingClientRect().bottom;
  });
  await page.waitForTimeout(300);
  await setFocus(page, true);
  await expectStaysUnread(page, request, lisa, 2);
  await scrollBy(page, 5000);
  await expectCleared(page, request, lisa);
});

test('a message that arrives while a search result shows stays unread until the search is cleared', async ({ page, request }) => {
  const body = `Old hit ${Date.now()}`;
  await receive(request, lisa, { body });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  await page.locator('#thread-search-input').fill(body);
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await expect(page.locator('#thread-feedback')).toHaveText('Showing thread search result.');
  await receive(request, lisa);
  await expectStaysUnread(page, request, lisa);
  // Without a pointer or key, so only the reloaded thread can start the check.
  await page.locator('#thread-search-clear').evaluate(button => button.click());
  await expectCleared(page, request, lisa);
});

test('a message under the search results is marked read when you empty the search box by typing', async ({ page, request }) => {
  const body = `Old hit ${Date.now()}`;
  await receive(request, lisa, { body });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  // As if there were enough results to cover the thread.
  await page.addStyleTag({ content: '#thread-search-results { width: 2000px !important; height: 2000px !important; max-height: none !important; }' });
  await page.locator('#thread-search-input').fill(body);
  await expect(page.locator('#thread-search-results .thread-search-result').first()).toBeVisible();
  const { id } = await receive(request, lisa);
  await expect(message(page, id)).toBeInViewport();
  await expectCoveredBy(page, id, '#thread-search-results');
  await expectStaysUnread(page, request, lisa);
  await page.locator('#thread-search-input').press('ControlOrMeta+a');
  await page.locator('#thread-search-input').press('Backspace');
  await expect(page.locator('#thread-search-results')).toBeHidden();
  await expectCleared(page, request, lisa);
});

test('search results that you close stay closed when another search is on its way', async ({ page, request }) => {
  await receive(request, lisa, { body: `Closed hit ${Date.now()}` });
  await openChat(page, lisa);
  const results = page.locator('#thread-search-results');
  const searches = [];
  const { released, release } = hold();
  await page.route(url => url.pathname.endsWith('/search') && url.searchParams.get('q').startsWith('Closed'), async route => {
    searches.push(new URL(route.request().url()).searchParams.get('q'));
    if (searches.length === 2) await released;
    await route.continue();
  });

  await page.locator('#thread-search-input').fill('Closed');
  await expect(results.locator('.thread-search-result').first()).toBeVisible();
  await page.locator('#thread-search-input').fill('Closed h');
  await expect.poll(() => searches).toEqual(['Closed', 'Closed h']);
  await page.locator('#messages-area').evaluate(area => area.click());
  await expect(results).toBeHidden();
  const answered = page.waitForResponse(response => response.url().includes('/search?'));
  release();
  await (await answered).finished();
  await page.waitForTimeout(200);
  await expect(results).toBeHidden();

  // The same when you close them before the next search has started.
  await page.locator('#thread-search-input').fill('Closed hi');
  await expect(results.locator('.thread-search-result').first()).toBeVisible();
  await page.locator('#thread-search-input').evaluate(input => {
    input.value = 'Closed hit';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    document.querySelector('#messages-area').click();
  });
  await expect(results).toBeHidden();
  await page.waitForTimeout(500);
  await expect(results).toBeHidden();
  expect(searches).toEqual(['Closed', 'Closed h', 'Closed hi']);
});

test('emptying the search box brings back the latest messages, also when you click outside at once', async ({ page, request }) => {
  const body = `Old hit ${Date.now()}`;
  await receive(request, lisa, { body });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  await page.locator('#thread-search-input').fill(body);
  const results = page.locator('#thread-search-results');
  await results.locator('.thread-search-result').first().click();
  await expect(page.locator('#thread-feedback')).toHaveText('Showing thread search result.');
  const { id } = await receive(request, lisa);
  await expectStaysUnread(page, request, lisa);
  await expect(message(page, id)).toHaveCount(0);
  await page.locator('#thread-search-input').fill('Old');
  await expect(results.locator('.thread-search-result').first()).toBeVisible();
  await page.locator('#thread-search-input').evaluate(input => {
    input.value = '';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    document.querySelector('#messages-area').click();
  });
  await expect(results).toBeHidden();
  await expect(message(page, id)).toBeInViewport();
});

test('a message below the view is marked read when a search result shows it', async ({ page, request }) => {
  await receive(request, lisa, { body: tall });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  await scrollBy(page, -500);
  const body = `New hit ${Date.now()}`;
  const { id } = await receive(request, lisa, { body });
  await expect(message(page, id)).toBeAttached();
  await expectStaysUnread(page, request, lisa);
  await page.locator('#thread-search-input').fill(body);
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await expect(message(page, id)).toBeInViewport();
  await expectCleared(page, request, lisa);
  await expect(page.locator('#thread-feedback')).toHaveText('Showing thread search result.');
});

test('a message seen before the list counts it is marked read when the list does, though you scroll up', async ({ page, request }) => {
  await receive(request, lisa, { body: tall });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  const releaseList = await holdList(page);
  const { id } = await receive(request, lisa);
  await expect(message(page, id)).toBeInViewport();
  // Long enough to be seen. The thread also stays at its end for a moment.
  await page.waitForTimeout(400);
  await scrollTopTo(page, id, 1.1);
  await expect(message(page, id)).not.toBeInViewport();
  expect((await storedChat(request, lisa)).UnreadCount).toBe(1);
  await expect(unread(page, lisa)).toHaveCount(0);
  // The scroll starts a check of its own, which must be over before the list arrives.
  await page.waitForTimeout(400);
  releaseList();
  await expectCleared(page, request, lisa);
});

test('a message that a steady scroll passes is marked read', async ({ page, request }) => {
  await receive(request, lisa, { body: tall });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  const releaseList = await holdList(page);
  await setFocus(page, false);
  const { id } = await receive(request, lisa, { body: tall });
  await expect(message(page, id)).toBeInViewport();
  await page.waitForTimeout(400);
  // The scroll never pauses while the message is in view. Focus comes back without its event.
  await message(page, id).evaluate(async el => {
    const area = el.closest('#messages-area');
    const view = area.getBoundingClientRect();
    const step = (view.bottom + 50 - el.getBoundingClientRect().top) / 40;
    delete document.hasFocus;
    area.dispatchEvent(new WheelEvent('wheel', { deltaY: -100 }));
    for (let i = 0; i < 40; i++) {
      area.scrollTop -= step;
      await new Promise(resolve => setTimeout(resolve, 25));
    }
  });
  await expect(message(page, id)).not.toBeInViewport();
  await page.waitForTimeout(400);
  expect((await storedChat(request, lisa)).UnreadCount).toBe(1);
  releaseList();
  await expectCleared(page, request, lisa);
});

test('a failed mark-read is tried again', async ({ page, request }) => {
  await openChat(page, lisa);
  const at = await nextTime(request, lisa);
  const { released: failed, release: fail } = hold();
  let tries = 0;
  await routeMark(page, at, async route => {
    tries += 1;
    if (tries > 1) return route.continue();
    await failed;
    await failMark(route);
  });
  await receive(request, lisa, { timestamp_ms: at });
  await expect.poll(() => tries).toBe(1);
  // Fail late, when nothing but the retry is left to start another check.
  await expectStaysUnread(page, request, lisa);
  fail();
  await expectCleared(page, request, lisa, { timeout: 12_000 });
  expect(tries).toBe(2);
});

test('a message seen before a failed mark-read is marked read though you scroll up and leave', async ({ page, request }) => {
  await receive(request, lisa, { body: tall });
  await openChat(page, lisa);
  await expectCleared(page, request, lisa);
  const at = await nextTime(request, lisa);
  let failing = true;
  let failures = 0;
  await routeMark(page, at, async route => {
    if (!failing) return route.continue();
    await failMark(route);
    failures += 1;
  });
  const { id } = await receive(request, lisa, { body: tall, timestamp_ms: at });
  await expect.poll(() => failures).toBeGreaterThan(0);
  // A new message holds the thread at its end for a moment.
  await page.waitForTimeout(400);
  await scrollTopTo(page, id, 1.1);
  await expect(message(page, id)).not.toBeInViewport();
  await page.waitForTimeout(300);
  await setFocus(page, false);
  failing = false;
  await expectCleared(page, request, lisa, { timeout: 12_000 });
});

test('scrolling does not cut short the wait after a failed mark-read', async ({ page, request }) => {
  await openChat(page, lisa);
  const at = await nextTime(request, lisa);
  const tries = [];
  await routeMark(page, at, route => {
    tries.push(Date.now());
    return tries.length > 1 ? route.continue() : failMark(route);
  });
  await receive(request, lisa, { timestamp_ms: at });
  await expect.poll(() => tries.length).toBeGreaterThan(0);
  for (let i = 0; i < 5; i++) {
    await page.locator('#messages-area').dispatchEvent('scroll');
    await page.waitForTimeout(200);
  }
  await expectCleared(page, request, lisa, { timeout: 12_000 });
  // The wait is 5 seconds. The clocks of the page and the test can differ a little.
  expect(tries[1] - tries[0]).toBeGreaterThan(4900);
});

test('a message seen during a mark-read waits for its answer', async ({ page, request }) => {
  await openChat(page, lisa);
  const at = await nextTime(request, lisa);
  const marks = recordMarks(page);
  const { released: answered, release: answer } = hold();
  await routeMark(page, at, async route => {
    await answered;
    await route.continue();
  });
  await receive(request, lisa, { timestamp_ms: at });
  await expect.poll(() => times(marks)).toContain(at);
  const second = await receive(request, lisa);
  await expect(message(page, second.id)).toBeInViewport();
  await expectStaysUnread(page, request, lisa, 2);
  expect(times(marks).at(-1)).toBe(at);
  answer();
  await expectCleared(page, request, lisa);
  expect(times(marks).at(-1)).toBe(second.at);
});

test('opening an unread chat marks it read once', async ({ page, request }) => {
  await openChat(page, david);
  await receive(request, lisa);
  await expect(unread(page, lisa)).toHaveText('1');
  // A list answer from before the page's request would bring the count back.
  const releaseList = await holdList(page);
  const marks = recordMarks(page);
  const marked = page.waitForResponse('**/api/mark-read');
  await openChat(page, lisa);
  await marked;
  releaseList();
  await expectCleared(page, request, lisa);
  expect(marks).toEqual([{ conversation_id: (await storedChat(request, lisa)).ConversationID }]);
});

test('a chat is marked read after one with later messages', async ({ page, request }) => {
  const newestTime = async chat => (await storedChat(request, chat)).LastMessageTS;
  const chats = await newestTime(lisa) > await newestTime(david) ? [lisa, david] : [david, lisa];
  for (const chat of chats) {
    await openChat(page, chat);
    await receive(request, chat);
    await expectCleared(page, request, chat);
  }
});

test('pausing receipts leaves the count to clear and sends no receipt', async ({ page, request }) => {
  await openChat(page, lisa);
  await setFocus(page, false);
  await request.post('/api/settings', { data: { read_receipts: { global_default: true } } });
  const button = page.locator('#read-receipts-btn');
  await expect(button).toHaveAttribute('aria-pressed', 'true');
  await receive(request, lisa, { body: tall });
  await expectStaysUnread(page, request, lisa);
  // The notice about the setting makes the thread shorter. Away from its end,
  // the thread doesn't follow that, so the notice starts no new check.
  await scrollBy(page, -200);
  await page.waitForTimeout(300);
  await page.evaluate(() => {
    delete document.hasFocus;
    window.dispatchEvent(new Event('focus'));
    document.getElementById('read-receipts-btn').click();
  });
  await expectCleared(page, request, lisa);
  await expect(button).toHaveAttribute('aria-pressed', 'false');
  await page.waitForTimeout(250);
  expect(await sentReceipts(request)).toEqual([]);
});

async function enableLegacyPrimary(page) {
  await page.route('**/api/status', async route => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...(await response.json()), v2_primary: false } });
  });
  await page.reload();
}

test('with the older store the page marks seen chats read without up_to_ms and sends no receipt', async ({ page, request }) => {
  await enableLegacyPrimary(page);
  await openChat(page, taylor);
  const chatID = (await storedChat(request, taylor)).ConversationID;
  const marks = recordMarks(page);
  await receive(request, taylor);
  await expect.poll(() => marks.length).toBe(1);
  expect(marks).toEqual([{ conversation_id: chatID }]);
  expect(times(marks)).toEqual([]);
  await expectCleared(page, request, taylor);
  expect(await sentReceipts(request)).toEqual([]);
});

test('with the older store an off-screen message stays unread until scrolled into view', async ({ page, request }) => {
  await receive(request, lisa, { body: tall });
  await enableLegacyPrimary(page);
  await openChat(page, lisa);
  const chatID = (await storedChat(request, lisa)).ConversationID;
  await expectCleared(page, request, lisa);
  const marks = recordMarks(page);
  await scrollBy(page, -500);
  const { id } = await receive(request, lisa, { body: tall });
  await expect(message(page, id)).toBeAttached();
  await expectStaysUnread(page, request, lisa);
  expect(marks).toEqual([]);
  await scrollBy(page, 5000);
  await expect.poll(() => marks.length).toBe(1);
  expect(marks).toEqual([{ conversation_id: chatID }]);
  await expectCleared(page, request, lisa);
});

test('with the older store an unfocused or hidden message stays unread until focus returns', async ({ page, request }) => {
  await enableLegacyPrimary(page);
  await openChat(page, lisa);
  const chatID = (await storedChat(request, lisa)).ConversationID;
  const marks = recordMarks(page);
  await setFocus(page, false);
  const { id } = await receive(request, lisa);
  await expect(message(page, id)).toBeInViewport();
  await expectStaysUnread(page, request, lisa);
  expect(marks).toEqual([]);
  await setFocus(page, true);
  await expectCleared(page, request, lisa);
  expect(marks).toEqual([{ conversation_id: chatID }]);

  await page.evaluate(() => {
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' });
  });
  await receive(request, lisa);
  await expectStaysUnread(page, request, lisa);
  await page.evaluate(() => {
    delete document.visibilityState;
    document.dispatchEvent(new Event('visibilitychange'));
  });
  await expectCleared(page, request, lisa);
  expect(times(marks)).toEqual([]);
});

test('with the older store a same-timestamp message below the view stays unread until scrolled to it', async ({ page, request }) => {
  await enableLegacyPrimary(page);
  await openChat(page, lisa);
  const chatID = (await storedChat(request, lisa)).ConversationID;
  await setFocus(page, false);
  const first = await receive(request, lisa, { body: tall });
  const second = await receive(request, lisa, { body: tall, timestamp_ms: first.at });
  await expect(message(page, second.id)).toBeAttached();
  await expectStaysUnread(page, request, lisa, 2);
  await page.locator('#messages-area').evaluate(el => {
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -100 }));
    const upper = Array.from(el.querySelectorAll('.msg.received')).at(-2);
    el.scrollTop += upper.getBoundingClientRect().bottom - el.getBoundingClientRect().bottom;
  });
  await page.waitForTimeout(300);
  const marks = recordMarks(page);
  await setFocus(page, true);
  await expectStaysUnread(page, request, lisa, 2);
  expect(marks).toEqual([]);
  await scrollBy(page, 5000);
  await expectCleared(page, request, lisa);
  expect(marks).toEqual([{ conversation_id: chatID }]);
});

test('with the older store a message arriving while viewing a search result stays unread until search is cleared', async ({ page, request }) => {
  const body = `Legacy search hit ${Date.now()}`;
  await receive(request, lisa, { body });
  await enableLegacyPrimary(page);
  await openChat(page, lisa);
  const chatID = (await storedChat(request, lisa)).ConversationID;
  await expectCleared(page, request, lisa);
  await page.locator('#thread-search-input').fill(body);
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await expect(page.locator('#thread-feedback')).toHaveText('Showing thread search result.');
  const marks = recordMarks(page);
  await receive(request, lisa);
  await expectStaysUnread(page, request, lisa);
  expect(marks).toEqual([]);
  await page.locator('#thread-search-clear').evaluate(button => button.click());
  await expectCleared(page, request, lisa);
  expect(marks).toEqual([{ conversation_id: chatID }]);
});

test('with the older store local badge clears immediately on mark-read without waiting for list refresh and retries 500', async ({ page, request }) => {
  await enableLegacyPrimary(page);
  await openChat(page, lisa);
  let tries = 0;
  await page.route('**/api/mark-read', async route => {
    tries += 1;
    if (tries === 1) return failMark(route);
    return route.continue();
  });
  await receive(request, lisa);
  await expect.poll(() => tries).toBe(1);
  await expectStaysUnread(page, request, lisa);
  const releaseList = await holdList(page);
  await expectCleared(page, request, lisa, { timeout: 12_000 });
  releaseList();
  expect(tries).toBe(2);
});

const { test, expect } = require('@playwright/test');

test.use({ viewport: { width: 1280, height: 800 } });

const area = page => page.locator('#messages-area');
const button = page => page.locator('#scroll-to-latest-btn');

function makeMessages(first, last) {
  return Array.from({ length: last - first + 1 }, (_, index) => {
    const n = first + index;
    return {
      MessageID: `jump-${n}`,
      SenderName: 'Sarah Chen',
      SenderNumber: '+14155550105',
      Body: `Jump message ${n}. It has enough text to fill a line of the thread.`,
      TimestampMS: 1_700_000_000_000 + n * 60_000,
      Status: 'RECEIVED',
      IsFromMe: false,
      source_platform: 'sms',
    };
  });
}

const isThreadRead = path => url => /^\/api\/conversations\/[^/]+\//.test(url.pathname) && url.pathname.endsWith(`/${path}`);
const row = (page, name) => page.locator('#conversation-list .convo-name').getByText(name, { exact: true }).first();

// Opens Sarah Chen's thread with thread.latest() as its newest page,
// thread.older() as every page before it, and thread.drafts as its AI drafts.
async function openThread(page, thread) {
  await page.goto('/');
  await row(page, 'Marcus Johnson').click();
  await expect(page.locator('#chat-header-name')).toHaveText('Marcus Johnson');
  const id = await row(page, 'Sarah Chen').evaluate(name => name.closest('.convo-item').dataset.id);
  await page.route(isThreadRead('messages'), async route => {
    const url = new URL(route.request().url());
    if (decodeURIComponent(url.pathname.split('/')[3]) !== id) return route.fallback();
    const messages = url.searchParams.has('before') ? await thread.older() : await thread.latest();
    await route.fulfill({ json: messages.map(message => ({ ...message, ConversationID: id })).reverse() });
  });
  await page.route(url => url.pathname === '/api/drafts' && url.searchParams.get('conversation_id') === id, route => (
    route.fulfill({ json: (thread.drafts || []).map(draft => ({ ...draft, ConversationID: id })) })
  ));
  await row(page, 'Sarah Chen').click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await expect(area(page).locator('.msg').last()).toBeInViewport();
  // The first scroll to the bottom ignores the reader for 180 ms.
  await page.waitForTimeout(400);
}

async function scrollTo(page, top) {
  await area(page).evaluate((el, value) => {
    el.dispatchEvent(new WheelEvent('wheel', { deltaY: -500 }));
    el.scrollTop = value;
  }, top);
}

const scrollEnd = page => area(page).evaluate(el => el.scrollHeight - el.clientHeight);

// The last message is fully in view, the thread is at its end, and it stays so.
async function expectAtLatest(page, n) {
  const settled = () => area(page).evaluate((el, id) => {
    const last = Array.from(el.querySelectorAll('.msg')).at(-1);
    if (last?.dataset.msgId !== id) return `last message is ${last?.dataset.msgId}`;
    const gap = el.scrollHeight - el.scrollTop - el.clientHeight;
    return gap > 2 ? `${gap} px from the end` : 'latest';
  }, `jump-${n}`);
  await expect.poll(settled).toBe('latest');
  await page.waitForTimeout(300);
  expect(await settled()).toBe('latest');
  await expect(button(page)).toBeHidden();
}

// A message arrives in Marcus Johnson's chat, a second after the last one he
// starts with, so the list keeps its order. The open thread is then read again:
// the messages, then the drafts. Returns once the thread has had time to draw.
async function refreshFromAnotherChat(page, request) {
  const refreshed = page.waitForRequest(read => isThreadRead('messages')(new URL(read.url())))
    .then(() => page.waitForResponse(answer => new URL(answer.url()).pathname === '/api/drafts'));
  const response = await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv2',
      body: 'A message in another chat',
      sender_name: 'Marcus Johnson',
      sender_number: '+12125550106',
      timestamp_ms: 1738956601000,
    },
  });
  expect(response.ok()).toBe(true);
  await refreshed;
  await page.evaluate(async () => {
    for (let i = 0; i < 6; i++) await new Promise(resolve => requestAnimationFrame(resolve));
  });
}

test('the button shows away from the latest message, and a click goes there and follows it', async ({ page }) => {
  const thread = { latest: () => makeMessages(1, 60) };
  await openThread(page, thread);
  await expect(button(page)).toBeHidden();
  // Up to 72 px from the end, the thread still follows new messages.
  const end = await scrollEnd(page);
  await scrollTo(page, end - 73);
  await expect(button(page)).toBeVisible();
  await scrollTo(page, end - 72);
  await expect(button(page)).toBeHidden();

  await page.locator('#compose-input').fill('Half a message');
  await scrollTo(page, 300);
  await page.getByRole('button', { name: 'Scroll to latest messages' }).click();
  await expectAtLatest(page, 60);
  await expect(page.locator('#compose-input')).toHaveValue('Half a message');
  await expect(page.locator('#compose-input')).not.toBeFocused();

  thread.latest = () => makeMessages(1, 61);
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());
  await expectAtLatest(page, 61);
});

test('a click goes to the latest loaded message at once and then asks for newer ones', async ({ page }) => {
  const thread = { latest: () => makeMessages(1, 60) };
  await openThread(page, thread);
  await scrollTo(page, 300);
  let release;
  const held = new Promise(resolve => { release = resolve; });
  thread.latest = () => held;
  await button(page).click();
  await expectAtLatest(page, 60);
  release(makeMessages(1, 61));
  await expectAtLatest(page, 61);
});

test('a message in another chat leaves a slightly scrolled-up thread where it is', async ({ page, request }) => {
  const thread = { latest: () => makeMessages(1, 60) };
  await openThread(page, thread);
  const top = (await scrollEnd(page)) - 40;
  await scrollTo(page, top);
  await refreshFromAnotherChat(page, request);
  expect(await area(page).evaluate(el => el.scrollTop)).toBe(top);

  // A message in this chat still comes into view.
  thread.latest = () => makeMessages(1, 61);
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());
  await expectAtLatest(page, 61);
});

test('a thread left at its end by a long scroll follows it again after a refresh', async ({ page, request }) => {
  await openThread(page, { latest: () => makeMessages(1, 60) });
  await scrollTo(page, 300);
  // A flick can go on after its last touch stops counting as a scroll, 400 ms later.
  await page.waitForTimeout(500);
  await area(page).evaluate(el => { el.scrollTop = el.scrollHeight; });
  await refreshFromAnotherChat(page, request);
  await page.setViewportSize({ width: 1280, height: 600 });
  await expectAtLatest(page, 60);
});

test('a thread at its end stays there while a message of several lines is typed', async ({ page, request }) => {
  await openThread(page, { latest: () => makeMessages(1, 60) });
  // Measuring the message box can move the thread up. WebKit, which the Mac app
  // uses, leaves it there. Chromium moves it back by itself, most likely by scroll
  // anchoring, which WebKit lacks, so that is off here.
  await area(page).evaluate(el => { el.style.overflowAnchor = 'none'; });
  const box = page.locator('#compose-input');
  await box.fill('one\ntwo\nthree\nfour');
  await expectAtLatest(page, 60);
  // This listener runs right after the page's own, before a frame can scroll the thread.
  await box.evaluate(input => input.addEventListener('input', () => {
    const el = document.getElementById('messages-area');
    window.__gapAfterKey = el.scrollHeight - el.scrollTop - el.clientHeight;
  }));
  await box.press('x');
  expect(await page.evaluate(() => window.__gapAfterKey)).toBeLessThanOrEqual(2);
  await expectAtLatest(page, 60);
  // Each refresh of the conversation list measures the box again.
  await refreshFromAnotherChat(page, request);
  await expectAtLatest(page, 60);
});

// The list gives Sarah Chen's chat the count unread.now until the page marks it
// read as far as its newest message, number unread.newest.
async function countUnread(page, unread) {
  let id;
  await page.route(url => url.pathname === '/api/conversations', async route => {
    const response = await route.fetch();
    const conversations = await response.json();
    id = conversations.find(chat => chat.Name === 'Sarah Chen').ConversationID;
    await route.fulfill({
      response,
      json: conversations.map(chat => (chat.ConversationID === id ? { ...chat, UnreadCount: unread.now } : chat)),
    });
  });
  await page.route('**/api/mark-read', route => {
    const { conversation_id: marked, up_to_ms: upToMS } = route.request().postDataJSON();
    // openThread opens Marcus Johnson's chat first, which an earlier test can leave unread.
    if (marked !== id) return route.fallback();
    unread.asked.push(upToMS);
    if (upToMS >= timeOf(unread.newest)) unread.now = 0;
    return route.fulfill({ json: { status: 'ok' } });
  });
}

const timeOf = n => makeMessages(n, n)[0].TimestampMS;
const activeBadge = page => page.locator('#conversation-list .convo-item.active .convo-unread');

test('a message that arrives while older ones are read stays unread until the thread shows it', async ({ page, request }) => {
  let olderReads = 0;
  const thread = {
    latest: () => makeMessages(101, 200),
    older: () => { olderReads += 1; return makeMessages(1, 100); },
  };
  const unread = { now: 0, newest: 200, asked: [] };
  await countUnread(page, unread);
  await openThread(page, thread);
  await scrollTo(page, 0);
  await expect.poll(() => olderReads).toBeGreaterThan(0);
  await expect(area(page).locator('[data-msg-id="jump-90"]').first()).toBeAttached();
  await scrollTo(page, 1500);

  thread.latest = () => makeMessages(102, 201);
  unread.now = 1;
  unread.newest = 201;
  await refreshFromAnotherChat(page, request);
  await expect(activeBadge(page)).toHaveText('1');
  await expect(area(page).locator('[data-msg-id="jump-201"]')).toHaveCount(0);
  expect(unread.asked).toEqual([]);

  await button(page).click();
  await expectAtLatest(page, 201);
  await expect(activeBadge(page)).toHaveCount(0);
  expect(unread.asked).toEqual([timeOf(201)]);
});

test('scrolling down to a new message marks it read', async ({ page, request }) => {
  const thread = { latest: () => makeMessages(1, 60) };
  const unread = { now: 0, newest: 60, asked: [] };
  await countUnread(page, unread);
  await openThread(page, thread);
  await scrollTo(page, 300);
  thread.latest = () => makeMessages(1, 61);
  unread.now = 1;
  unread.newest = 61;
  await refreshFromAnotherChat(page, request);
  await expect(activeBadge(page)).toHaveText('1');
  await scrollTo(page, 400);
  await page.waitForTimeout(300);
  expect(unread.asked).toEqual([]);

  await scrollTo(page, await scrollEnd(page));
  await expect(activeBadge(page)).toHaveCount(0);
  expect(unread.asked).toEqual([timeOf(61)]);
});

test('the button covers neither the thread nor the typed text', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60) });
  for (const [width, height] of [[1280, 800], [1000, 700], [768, 900], [390, 844], [320, 640], [844, 390]]) {
    await page.setViewportSize({ width, height });
    await page.waitForTimeout(300);
    await scrollTo(page, 100);
    await expect(button(page)).toBeVisible();
    const at = await page.evaluate(() => {
      const el = document.getElementById('scroll-to-latest-btn');
      const box = el.getBoundingClientRect();
      const input = document.getElementById('compose-input');
      const bar = document.getElementById('compose-bar').getBoundingClientRect();
      return {
        belowThread: box.top - document.getElementById('messages-area').getBoundingClientRect().bottom,
        aboveText: input.getBoundingClientRect().top + parseFloat(getComputedStyle(input).paddingTop) - box.bottom,
        offCenter: Math.abs(box.left + box.right - bar.left - bar.right) / 2,
        onTop: el.contains(document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2)),
      };
    });
    const size = `${width}x${height}`;
    expect(at.belowThread, size).toBeGreaterThanOrEqual(0);
    expect(at.aboveText, size).toBeGreaterThanOrEqual(0);
    expect(at.offCenter, size).toBeLessThanOrEqual(1);
    expect(at.onTop, size).toBe(true);
  }
});

test('the second half of a double-click lands on the message box, not on a draft', async ({ page }) => {
  const changes = [];
  page.on('request', request => {
    if (request.method() !== 'GET' && /^\/api\/(drafts|send)/.test(new URL(request.url()).pathname)) changes.push(request.url());
  });
  await openThread(page, {
    latest: () => makeMessages(1, 60),
    drafts: [{ DraftID: 'jump-draft', Body: 'An AI draft reply that is long enough to wrap onto a few lines in a narrow window.' }],
  });
  await page.setViewportSize({ width: 320, height: 640 });
  await page.waitForTimeout(400);
  const box = await button(page).evaluate(el => el.getBoundingClientRect().toJSON());
  for (const y of [box.top + 1, box.bottom - 1]) {
    await scrollTo(page, 0);
    await expect(button(page)).toBeVisible();
    const x = box.left + box.width / 2;
    await page.mouse.click(x, y);
    await expect(button(page)).toBeHidden();
    await page.mouse.click(x, y);
    await expectAtLatest(page, 60);
    await expect(area(page).locator('.draft-banner')).toHaveCount(1);
    expect(changes).toEqual([]);
    expect(await page.evaluate(([px, py]) => {
      const under = document.elementFromPoint(px, py);
      return under.closest('#messages-area') ? 'thread' : 'below it';
    }, [x, y])).toBe('below it');
  }
});

test('from the keyboard, the focus goes on to the message box', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60) });
  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
  await button(page).focus();
  await page.keyboard.press('Enter');
  await expectAtLatest(page, 60);
  await expect(page.locator('#compose-input')).toBeFocused();
});

test('the button shows at the end of a part of the thread', async ({ page }) => {
  let olderReads = 0;
  await openThread(page, {
    latest: () => makeMessages(201, 300),
    older: () => {
      olderReads += 1;
      // The second older page never arrives, which keeps the latest messages undrawn.
      return olderReads === 1 ? makeMessages(101, 200) : new Promise(() => {});
    },
  });
  await expect.poll(async () => {
    await scrollTo(page, 0);
    return olderReads;
  }).toBe(2);
  await expect(area(page).locator('.msg[data-msg-id="jump-300"]')).toHaveCount(0);
  await scrollTo(page, await scrollEnd(page));
  // The button was already showing; give it time to go away.
  await page.waitForTimeout(400);
  await expect(button(page)).toBeVisible();
  await button(page).click();
  await expectAtLatest(page, 300);
});

test('the button goes away with the conversation', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60) });
  await scrollTo(page, 0);
  await expect(button(page)).toBeVisible();
  await page.route(isThreadRead('messages'), () => {});
  await row(page, 'Marcus Johnson').click();
  await expect(area(page)).toHaveText('Loading messages...');
  await expect(button(page)).toBeHidden();
});

test('the button follows a message or window that changes height without a scroll', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60) });
  await area(page).locator('.msg').last().evaluate(el => {
    const spacer = document.createElement('div');
    spacer.id = 'late-content';
    spacer.style.height = '140px';
    el.appendChild(spacer);
  });
  await page.waitForTimeout(400);
  await scrollTo(page, (await scrollEnd(page)) - 150);
  await expect(button(page)).toBeVisible();
  const setHeight = height => page.evaluate(value => { document.getElementById('late-content').style.height = value; }, height);
  await setHeight('0');
  await expect(button(page)).toBeHidden();
  await setHeight('140px');
  await expect(button(page)).toBeVisible();
  await page.setViewportSize({ width: 1280, height: 940 });
  await expect(button(page)).toBeHidden();
  await page.setViewportSize({ width: 1280, height: 800 });
  await expect(button(page)).toBeVisible();
});

test('the button stays away while the thread follows a smaller window', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60) });
  await button(page).evaluate(el => {
    window.__shown = 0;
    new MutationObserver(() => { if (el.classList.contains('show')) window.__shown += 1; }).observe(el, { attributes: true });
  });
  for (const height of [700, 550]) {
    await page.setViewportSize({ width: 1280, height });
    await expectAtLatest(page, 60);
  }
  expect(await page.evaluate(() => window.__shown)).toBe(0);
});

test('a search result keeps its own way back to the latest messages', async ({ page }) => {
  await page.route(isThreadRead('search'), route => route.fulfill({ json: makeMessages(1, 1) }));
  await page.route(isThreadRead('messages-around'), route => route.fulfill({ json: makeMessages(1, 40) }));
  await openThread(page, { latest: () => makeMessages(41, 140), older: () => [] });
  await page.locator('#thread-search-input').fill('message 1');
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await expect(area(page).locator('.msg[data-msg-id="jump-1"]')).toBeInViewport();
  await expect(button(page)).toBeHidden();

  await page.locator('#thread-search-clear').click();
  await expectAtLatest(page, 140);
  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
});

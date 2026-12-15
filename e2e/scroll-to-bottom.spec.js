const { test, expect } = require('@playwright/test');

test.use({ viewport: { width: 1280, height: 800 } });

const area = page => page.locator('#messages-area');
const button = page => page.getByRole('button', { name: 'Scroll to latest messages' });
// The button shows when the reader is more than this far above the end.
const SHOW_DISTANCE = 120;

function makeMessages(first, last, sender = { SenderName: 'Sarah Chen', SenderNumber: '+14155550105', source_platform: 'sms' }) {
  return Array.from({ length: last - first + 1 }, (_, index) => {
    const n = first + index;
    return {
      MessageID: `jump-${n}`,
      ...sender,
      Body: `Jump message ${n}. It has enough text to fill a line of the thread.`,
      TimestampMS: 1_700_000_000_000 + n * 60_000,
      Status: 'RECEIVED',
      IsFromMe: false,
    };
  });
}

const isThreadRead = path => url => /^\/api\/conversations\/[^/]+\//.test(url.pathname) && url.pathname.endsWith(`/${path}`);
const row = (page, name) => page.locator('#conversation-list .convo-name').getByText(name, { exact: true }).first();

// Opens a thread (Sarah Chen's unless another name is given) with
// thread.latest() as its newest page, thread.older() as every page before it,
// and thread.drafts, if set, as its AI drafts.
async function openThread(page, thread, name = 'Sarah Chen') {
  await page.goto('/');
  await row(page, 'Marcus Johnson').click();
  await expect(page.locator('#chat-header-name')).toHaveText('Marcus Johnson');
  const id = await row(page, name).evaluate(el => el.closest('.convo-item').dataset.id);
  await page.route(isThreadRead('messages'), async route => {
    const url = new URL(route.request().url());
    if (decodeURIComponent(url.pathname.split('/')[3]) !== id) return route.fallback();
    const messages = url.searchParams.has('before') ? await thread.older() : await thread.latest();
    await route.fulfill({ json: messages.map(message => ({ ...message, ConversationID: id })).reverse() });
  });
  if (thread.drafts) {
    await page.route(url => url.pathname === '/api/drafts' && url.searchParams.get('conversation_id') === id, route => (
      route.fulfill({ json: thread.drafts.map(draft => ({ ...draft, ConversationID: id })) })
    ));
  }
  await row(page, name).click();
  await expect(page.locator('#chat-header-name')).toHaveText(name);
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
async function expectAtLatest(page, n, { buttonHidden = true } = {}) {
  const settled = () => area(page).evaluate((el, id) => {
    const last = Array.from(el.querySelectorAll('.msg')).at(-1);
    if (last?.dataset.msgId !== id) return `last message is ${last?.dataset.msgId}`;
    const gap = el.scrollHeight - el.scrollTop - el.clientHeight;
    if (gap > 2) return `${gap} px from the end`;
    const box = last.getBoundingClientRect();
    const view = el.getBoundingClientRect();
    return box.top >= view.top && box.bottom <= view.bottom + 1 ? 'latest' : 'last message is cut off';
  }, `jump-${n}`);
  await expect.poll(settled).toBe('latest');
  await page.waitForTimeout(300);
  expect(await settled()).toBe('latest');
  if (buttonHidden) await expect(button(page)).toBeHidden();
}

// The message at the top of the view and how far down it starts.
const placeOf = page => area(page).evaluate(el => {
  const top = el.getBoundingClientRect().top;
  const first = Array.from(el.querySelectorAll('.msg')).find(msg => msg.getBoundingClientRect().bottom >= top);
  return { id: first.dataset.msgId, offset: Math.round(first.getBoundingClientRect().top - top) };
});

async function expectPlace(page, place) {
  await page.waitForTimeout(300);
  const now = await placeOf(page);
  expect(now.id).toBe(place.id);
  expect(Math.abs(now.offset - place.offset)).toBeLessThanOrEqual(1);
}

const loadedCount = page => page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages);
const message = (page, n) => area(page).locator(`.msg[data-msg-id="jump-${n}"]`);

// Starts a refresh that doesn't finish until the returned function is called.
async function holdRefresh(page, thread, latest) {
  let release;
  const held = new Promise(resolve => { release = resolve; });
  thread.latest = () => held.then(() => latest);
  const started = page.waitForRequest(request => isThreadRead('messages')(new URL(request.url())));
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());
  await started;
  return release;
}

// Whether a message's action bar, put over the button, takes a click there.
const actionBarIsOnTop = page => page.evaluate(() => {
  const at = document.getElementById('scroll-to-latest-btn').getBoundingClientRect();
  const x = at.left + at.width / 2;
  const y = at.top + at.height / 2;
  const msg = Array.from(document.querySelectorAll('#messages-area .msg.received')).filter(el => el.getBoundingClientRect().top < y).at(-1);
  const bar = msg.querySelector('.msg-actions');
  bar.style.display = 'flex';
  const box = msg.getBoundingClientRect();
  bar.style.left = `${x - box.left - bar.offsetWidth / 2}px`;
  bar.style.top = `${y - box.top - bar.offsetHeight / 2}px`;
  const hit = document.elementFromPoint(x, y);
  bar.removeAttribute('style');
  return !!hit && bar.contains(hit);
});

test('the button appears when the reader is well above the latest message and jumps to it', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [] });
  await expect(button(page)).toBeHidden();
  const end = await scrollEnd(page);
  await scrollTo(page, end - SHOW_DISTANCE - 1);
  await expect(button(page)).toBeVisible();
  await scrollTo(page, end - SHOW_DISTANCE);
  await expect(button(page)).toBeHidden();

  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
  const view = await area(page).boundingBox();
  const box = await button(page).boundingBox();
  expect(box.y + box.height).toBeLessThanOrEqual(view.y + view.height);
  expect(Math.abs(box.x + box.width / 2 - view.x - view.width / 2)).toBeLessThanOrEqual(2);

  // In a very short thread the button would cover the messages.
  const setThreadHeight = flex => area(page).evaluate((el, value) => { el.style.flex = value; }, flex);
  await setThreadHeight('0 0 110px');
  await expect(button(page)).toBeHidden();
  await setThreadHeight('0 0 130px');
  await expect(button(page)).toBeVisible();
  await setThreadHeight('');

  await button(page).click();
  await expectAtLatest(page, 60);

  // By keyboard it comes just before the composer. It keeps the focus until the
  // reader moves on, and only then goes away.
  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
  await page.getByRole('button', { name: 'Attach media' }).focus();
  await page.keyboard.press('Shift+Tab');
  await expect(button(page)).toBeFocused();
  await page.keyboard.press('Enter');
  await expectAtLatest(page, 60, { buttonHidden: false });
  await page.waitForTimeout(800);
  await expect(button(page)).toBeVisible();
  await expect(button(page)).toBeFocused();
  await page.keyboard.press('Tab');
  await expect(button(page)).toBeHidden();

  // A message's action bar over the button takes the click.
  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
  expect(await actionBarIsOnTop(page)).toBe(true);

  // It doesn't stay behind while another conversation loads.
  await scrollTo(page, 0);
  await expect(button(page)).toBeVisible();
  await page.route(isThreadRead('messages'), () => {});
  await row(page, 'Marcus Johnson').click();
  await expect(area(page)).toHaveText('Loading messages...');
  await expect(button(page)).toBeHidden();
});

test('a group message\'s action bar over the button takes the click', async ({ page }) => {
  const sender = { SenderName: 'Devon Hart', SenderNumber: 'a1a98e48-7fa6-402e-9f62-b687098fed68', source_platform: 'signal' };
  await openThread(page, { latest: () => makeMessages(1, 60, sender), older: () => [] }, 'Strategy Lab');
  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
  expect(await actionBarIsOnTop(page)).toBe(true);
});

test('a double-click jumps once, and a draft\'s Discard under the button is left alone', async ({ page }) => {
  const discards = [];
  await page.route(url => url.pathname.startsWith('/api/drafts/') && url.pathname !== '/api/drafts/send', route => {
    if (route.request().method() === 'DELETE') discards.push(route.request().url());
    return route.fulfill({ json: {} });
  });
  const draft = { DraftID: 'jump-draft', Body: 'An AI draft reply that is long enough to wrap onto a few lines in a narrow window.' };
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [], drafts: [draft] });
  await expect(area(page).locator('.draft-banner')).toHaveCount(1);
  // A narrow window, where the draft's controls reach up under the button.
  await page.setViewportSize({ width: 320, height: 640 });
  await expect(area(page).locator('.draft-banner')).toBeInViewport();
  await page.waitForTimeout(400);

  // One jump, to find a point that is on the button before a jump and on
  // Discard after it.
  await scrollTo(page, 0);
  await expect(button(page)).toBeVisible();
  const box = await button(page).boundingBox();
  await button(page).click();
  await expect(button(page)).toBeHidden();
  const target = await area(page).locator('.draft-discard-btn').boundingBox();
  const left = Math.max(box.x, target.x) + 2;
  const right = Math.min(box.x + box.width, target.x + target.width) - 2;
  const top = Math.max(box.y, target.y) + 2;
  const bottom = Math.min(box.y + box.height, target.y + target.height) - 2;
  // Otherwise this window size doesn't test anything.
  expect(left < right && top < bottom).toBe(true);
  const x = (left + right) / 2;
  const y = (top + bottom) / 2;

  await page.waitForTimeout(400);
  await scrollTo(page, 0);
  await expect(button(page)).toBeVisible();
  await page.mouse.click(x, y);
  await page.waitForTimeout(150);
  await page.mouse.click(x, y);
  await expect(button(page)).toBeHidden();
  expect(discards).toEqual([]);
  await expect(area(page).locator('.draft-banner')).toHaveCount(1);
  // Discard is under that point now, and a click there would have reached it.
  const under = await page.evaluate(([px, py]) => document.elementFromPoint(px, py)?.className || '', [x, y]);
  expect(under).toContain('draft-discard-btn');

  // Just above the end, the button stays away and Discard takes its click.
  await scrollTo(page, (await scrollEnd(page)) - 26);
  await page.waitForTimeout(200);
  await expect(button(page)).toBeHidden();
  const discard = await area(page).locator('.draft-discard-btn').boundingBox();
  const hit = await page.evaluate(([px, py]) => document.elementFromPoint(px, py)?.className || '', [discard.x + discard.width / 2, discard.y + discard.height / 2]);
  expect(hit).toContain('draft-discard-btn');
});

test('the button goes away with the conversation', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [] });
  await scrollTo(page, 0);
  await expect(button(page)).toBeVisible();
  await page.waitForTimeout(300);
  await page.keyboard.press('Escape');
  await expect(page.locator('#empty-state')).toBeVisible();
  await expect(button(page)).toBeHidden();
});

test('the button follows a message that changes height without a scroll', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [] });
  await message(page, 60).evaluate(el => {
    const spacer = document.createElement('div');
    spacer.id = 'late-content';
    spacer.style.height = '140px';
    el.appendChild(spacer);
  });
  await page.waitForTimeout(400);
  const end = await scrollEnd(page);
  await scrollTo(page, end - 150);
  await expect(button(page)).toBeVisible();
  await page.evaluate(() => { document.getElementById('late-content').style.height = '0'; });
  await expect(button(page)).toBeHidden();
  await page.evaluate(() => { document.getElementById('late-content').style.height = '140px'; });
  await expect(button(page)).toBeVisible();
});

test('the button stays away while the thread follows a smaller window', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [] });
  await page.evaluate(() => {
    const el = document.getElementById('scroll-to-latest-btn');
    window.__shown = 0;
    new MutationObserver(() => { if (!el.hidden) window.__shown += 1; }).observe(el, { attributes: true });
  });
  for (const height of [750, 600]) {
    await page.setViewportSize({ width: 1280, height });
    await expectAtLatest(page, 60);
  }
  expect(await page.evaluate(() => window.__shown)).toBe(0);
});

test('the button keeps the keyboard focus while the window grows', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [] });
  await page.setViewportSize({ width: 1280, height: 600 });
  const end = await scrollEnd(page);
  await scrollTo(page, end - 150);
  await expect(button(page)).toBeVisible();
  await page.getByRole('button', { name: 'Attach media' }).focus();
  await page.keyboard.press('Shift+Tab');
  await expect(button(page)).toBeFocused();
  // Now the end of the thread is in view, but the button has the focus.
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.waitForTimeout(300);
  await expect(button(page)).toBeVisible();
  await expect(button(page)).toBeFocused();
  await page.locator('#compose-input').focus();
  await expect(button(page)).toBeHidden();
});

// Opens the thread with messages 101 to 300 loaded and 1 to 100 on the way.
// Returns release(), which lets them arrive, and reads(), how many older pages
// the page asked for.
async function holdOlderPage(page) {
  let release;
  const held = new Promise(resolve => { release = resolve; });
  let olderReads = 0;
  const thread = {
    latest: () => makeMessages(201, 300),
    older: () => {
      olderReads += 1;
      return olderReads === 1 ? makeMessages(101, 200) : held;
    },
  };
  await openThread(page, thread);
  await expect.poll(async () => {
    await scrollTo(page, 0);
    return olderReads;
  }).toBe(2);
  expect(await loadedCount(page)).toBe(200);
  return { thread, reads: () => olderReads, release: () => release(makeMessages(1, 100)) };
}

test('an older page that arrives after a jump leaves the reader at the latest message', async ({ page }) => {
  const older = await holdOlderPage(page);
  // The latest messages aren't drawn this far up, so even the end of what is
  // drawn isn't the end of the thread.
  await expect(message(page, 300)).toHaveCount(0);
  await scrollTo(page, 1_000_000);
  await expect(button(page)).toBeVisible();

  await button(page).click();
  await expectAtLatest(page, 300);
  older.release();
  await page.waitForTimeout(400);
  await expectAtLatest(page, 300);
  // It was dropped, so going back to the top asks for it again.
  expect(await loadedCount(page)).toBe(200);
  await expect.poll(async () => {
    await scrollTo(page, 0);
    return loadedCount(page);
  }).toBe(300);
  expect(older.reads()).toBe(3);
});

test('an older page that arrives after a jump keeps the place of a reader who scrolled back up', async ({ page }) => {
  const older = await holdOlderPage(page);
  await button(page).click();
  await expectAtLatest(page, 300);
  await page.waitForTimeout(400);
  await scrollTo(page, (await scrollEnd(page)) - 400);
  const place = await placeOf(page);
  older.release();
  await expectPlace(page, place);
  await expect(button(page)).toBeVisible();
});

test('a refresh follows a reader at the latest message and leaves others alone', async ({ page }) => {
  const thread = { latest: () => makeMessages(1, 60), older: () => [] };
  await openThread(page, thread);

  // Up in the thread when it starts and when it lands.
  await scrollTo(page, 300);
  let place = await placeOf(page);
  let release = await holdRefresh(page, thread, makeMessages(1, 61));
  release();
  await expect.poll(() => loadedCount(page)).toBe(61);
  await expectPlace(page, place);

  // Jumped while it loaded, and then stayed there for the next one.
  release = await holdRefresh(page, thread, makeMessages(1, 62));
  await button(page).click();
  release();
  await expectAtLatest(page, 62);
  release = await holdRefresh(page, thread, makeMessages(1, 63));
  release();
  await expectAtLatest(page, 63);

  // Jumped while it loaded, then scrolled up somewhere else before it landed.
  await page.waitForTimeout(400);
  await scrollTo(page, 600);
  release = await holdRefresh(page, thread, makeMessages(1, 64));
  await button(page).click();
  await page.waitForTimeout(400);
  await scrollTo(page, 300);
  place = await placeOf(page);
  release();
  await expect.poll(() => loadedCount(page)).toBe(64);
  await expectPlace(page, place);

  // As on main, a refresh that started at the latest message goes back there,
  // even if the reader scrolled up while it loaded.
  await button(page).click();
  await expectAtLatest(page, 64);
  await page.waitForTimeout(400);
  release = await holdRefresh(page, thread, makeMessages(1, 65));
  await scrollTo(page, 300);
  release();
  await expectAtLatest(page, 65);
});

test('a search result keeps its own way back to the latest messages', async ({ page }) => {
  await page.route(isThreadRead('search'), route => route.fulfill({ json: makeMessages(1, 1) }));
  await page.route(isThreadRead('messages-around'), route => route.fulfill({ json: makeMessages(1, 40) }));
  await openThread(page, { latest: () => makeMessages(41, 140), older: () => [] });
  await page.locator('#thread-search-input').fill('message 1');
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await expect(message(page, 1)).toBeInViewport();
  await expect(button(page)).toBeHidden();

  await page.locator('#thread-search-clear').click();
  await expectAtLatest(page, 140);
  await page.waitForTimeout(400);
  await scrollTo(page, 300);
  await button(page).click();
  await expectAtLatest(page, 140);
});

test('a refresh leaves a reader at the end of a part of the thread', async ({ page }) => {
  const older = await holdOlderPage(page);
  // While the older page loads, the end of what is drawn is short of the latest.
  const release = await holdRefresh(page, older.thread, makeMessages(201, 300));
  await scrollTo(page, 1_000_000);
  await expect(message(page, 300)).toHaveCount(0);
  const place = await placeOf(page);
  release();
  await expectPlace(page, place);
  await expect(message(page, 300)).toHaveCount(0);
});

test('a reader who scrolls up after the jump stays there', async ({ page }) => {
  const thread = { latest: () => makeMessages(1, 60), older: () => [] };
  await openThread(page, thread);
  await scrollTo(page, 300);
  await button(page).click();
  // As after opening a thread on main, the first 180 ms ignore the reader.
  await page.waitForTimeout(400);
  await scrollTo(page, 300);
  const place = await placeOf(page);
  await page.waitForTimeout(400);
  const release = await holdRefresh(page, thread, makeMessages(1, 61));
  release();
  await expect.poll(() => loadedCount(page)).toBe(61);
  await expectPlace(page, place);
});

test('the button stays away while the latest messages load after a search', async ({ page }) => {
  await page.route(isThreadRead('search'), route => route.fulfill({ json: makeMessages(1, 1) }));
  // More than one window of the thread, so the end of the result isn't drawn.
  await page.route(isThreadRead('messages-around'), route => route.fulfill({ json: makeMessages(1, 200) }));
  const thread = { latest: () => makeMessages(201, 300), older: () => [] };
  await openThread(page, thread);
  await page.locator('#thread-search-input').fill('message 1');
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await expect(message(page, 1)).toBeInViewport();
  let release;
  const held = new Promise(resolve => { release = resolve; });
  thread.latest = () => held;
  await page.locator('#thread-search-clear').click();
  await expect(area(page)).toHaveText('Loading latest messages...');
  await page.waitForTimeout(300);
  await expect(button(page)).toBeHidden();
  release(makeMessages(201, 300));
  await expectAtLatest(page, 300);
});

const { test, expect } = require('@playwright/test');

test.use({ viewport: { width: 1280, height: 800 } });

const area = page => page.locator('#messages-area');
const button = page => page.getByRole('button', { name: 'Scroll to latest messages' });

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

// Opens Sarah Chen's thread with thread.latest() as its newest page and
// thread.older() as every page before it.
async function openThread(page, thread) {
  await page.goto('/');
  const row = name => page.locator('#conversation-list .convo-name').getByText(name, { exact: true }).first();
  await row('Marcus Johnson').click();
  await expect(page.locator('#chat-header-name')).toHaveText('Marcus Johnson');
  const id = await row('Sarah Chen').evaluate(name => name.closest('.convo-item').dataset.id);
  await page.route(isThreadRead('messages'), async route => {
    const url = new URL(route.request().url());
    if (decodeURIComponent(url.pathname.split('/')[3]) !== id) return route.fallback();
    const messages = url.searchParams.has('before') ? await thread.older() : await thread.latest();
    await route.fulfill({ json: messages.map(message => ({ ...message, ConversationID: id })).reverse() });
  });
  await row('Sarah Chen').click();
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

// The last message is fully in view, the thread is at its end, and it stays so.
async function expectAtLatest(page, n) {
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
  await expect(button(page)).toBeHidden();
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

test('the button appears while the latest message is out of view and jumps to it', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [] });
  await expect(button(page)).toBeHidden();
  const end = await area(page).evaluate(el => el.scrollHeight - el.clientHeight);
  await scrollTo(page, end - 25);
  await expect(button(page)).toBeVisible();
  await scrollTo(page, end - 24);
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

  // By keyboard, it comes just before the composer and hands over to it.
  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
  await page.getByRole('button', { name: 'Attach media' }).focus();
  await page.keyboard.press('Shift+Tab');
  await expect(button(page)).toBeFocused();
  await page.keyboard.press('Enter');
  await expectAtLatest(page, 60);
  await expect(page.locator('#compose-input')).toBeFocused();

  // A message's action bar over the button takes the click.
  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
  const onTop = await page.evaluate(() => {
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
  expect(onTop).toBe(true);

  // It doesn't stay behind while another conversation loads.
  await scrollTo(page, 0);
  await expect(button(page)).toBeVisible();
  await page.route(isThreadRead('messages'), () => {});
  await page.locator('#conversation-list .convo-name').getByText('Marcus Johnson', { exact: true }).first().click();
  await expect(area(page)).toHaveText('Loading messages...');
  await expect(button(page)).toBeHidden();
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
  const end = await area(page).evaluate(el => el.scrollHeight - el.clientHeight);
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

// Opens the thread with messages 101 to 300 loaded and 1 to 100 still on the
// way. Returns the function that lets them arrive, with the thread as .thread.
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
  const done = async () => {
    expect(olderReads).toBe(2);
    release(makeMessages(1, 100));
    await expect.poll(() => loadedCount(page)).toBe(300);
  };
  done.thread = thread;
  return done;
}

test('an older page keeps a reader who jumped at the latest message', async ({ page }) => {
  const release = await holdOlderPage(page);
  // The latest messages aren't drawn this far up, so even the end of what is
  // drawn isn't the end of the thread.
  await expect(message(page, 300)).toHaveCount(0);
  await scrollTo(page, 1_000_000);
  await expect(button(page)).toBeVisible();

  await button(page).click();
  await expectAtLatest(page, 300);
  // Going back to the top, however often, doesn't ask for the same page twice:
  // release() checks. The first times may only draw messages further up.
  await page.waitForTimeout(400);
  for (let i = 0; i < 5; i += 1) {
    for (const top of [200, 0]) {
      await scrollTo(page, top);
      await page.waitForTimeout(60);
    }
  }
  await expect(button(page)).toBeVisible();
  await button(page).click();
  await release();
  await expectAtLatest(page, 300);
});

test('an older page keeps the place of a reader who jumped and scrolled back up', async ({ page }) => {
  const release = await holdOlderPage(page);
  await button(page).click();
  await expectAtLatest(page, 300);
  const end = await area(page).evaluate(el => el.scrollHeight - el.clientHeight);
  await scrollTo(page, end - 400);
  const place = await placeOf(page);
  await release();
  await expectPlace(page, place);
  await expect(button(page)).toBeVisible();
});

test('a refresh follows a reader at the latest message and leaves others alone', async ({ page }) => {
  const thread = { latest: () => makeMessages(1, 60), older: () => [] };
  await openThread(page, thread);

  // Still up in the thread.
  await scrollTo(page, 300);
  let place = await placeOf(page);
  let release = await holdRefresh(page, thread, makeMessages(1, 61));
  release();
  await expect.poll(() => loadedCount(page)).toBe(61);
  await expectPlace(page, place);

  // Jumped while it loaded, and then stayed there for the next one.
  release = await holdRefresh(page, thread, makeMessages(1, 62));
  await button(page).click();
  await expect(button(page)).toBeHidden();
  release();
  await expectAtLatest(page, 62);
  release = await holdRefresh(page, thread, makeMessages(1, 63));
  release();
  await expectAtLatest(page, 63);

  // Scrolled up while it loaded.
  await page.waitForTimeout(400);
  release = await holdRefresh(page, thread, makeMessages(1, 64));
  await scrollTo(page, 300);
  place = await placeOf(page);
  release();
  await expect.poll(() => loadedCount(page)).toBe(64);
  await expectPlace(page, place);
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

test('a reader who scrolls up right after the jump stays there', async ({ page }) => {
  const thread = { latest: () => makeMessages(1, 60), older: () => [] };
  await openThread(page, thread);
  await scrollTo(page, 300);
  await button(page).click();
  await scrollTo(page, 300);
  const place = await placeOf(page);
  await page.waitForTimeout(400);
  const release = await holdRefresh(page, thread, makeMessages(1, 61));
  release();
  await expect.poll(() => loadedCount(page)).toBe(61);
  await expectPlace(page, place);
});

test('the keyboard goes on to the thread when the conversation can\'t be answered', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [] });
  await page.locator('#compose-input').evaluate(el => { el.disabled = true; });
  await scrollTo(page, 300);
  await button(page).focus();
  await page.keyboard.press('Enter');
  await expectAtLatest(page, 60);
  await expect(area(page)).toBeFocused();
});

test('a wheel over the button scrolls the thread', async ({ page }) => {
  await openThread(page, { latest: () => makeMessages(1, 60), older: () => [] });
  await scrollTo(page, 300);
  await expect(button(page)).toBeVisible();
  const box = await button(page).boundingBox();
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.wheel(0, 200);
  await expect.poll(() => area(page).evaluate(el => el.scrollTop)).toBeGreaterThan(400);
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

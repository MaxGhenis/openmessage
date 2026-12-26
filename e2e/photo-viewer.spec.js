const { readFileSync } = require('node:fs');
const { test, expect } = require('@playwright/test');

test.use({ viewport: { width: 1280, height: 800 } });

// 5 by 3 pixels, so the photo this test sends can be told from every other.
const queuedPhoto = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAUAAAADCAIAAADUVFKvAAAAEElEQVR42mOQCVmAjBgI8AF3Aw/xEHXJlwAAAABJRU5ErkJggg==', 'base64');

const viewer = page => page.getByRole('dialog', { name: 'Image preview', exact: true });
const photo = page => viewer(page).locator('img');
const next = page => viewer(page).getByRole('button', { name: 'Next photo' });
const previous = page => viewer(page).getByRole('button', { name: 'Previous photo' });
const inlinePhoto = (page, id) => page.locator(`[data-msg-id="${id}"] .msg-media img`);
const isThreadRead = url => /^\/api\/conversations\/[^/]+\/messages$/.test(url.pathname);
const conversationOf = route => decodeURIComponent(new URL(route.request().url()).pathname.split('/')[3]);
const photoMessage = (id, at, extra = {}) => ({
  MessageID: id, SenderName: 'Sarah Chen', Body: `About ${id}`, TimestampMS: at, Status: 'RECEIVED', IsFromMe: false,
  source_platform: 'sms', MimeType: 'image/png', MediaID: id, ...extra,
});

function photoHistory(length, photos) {
  const at = Date.now() - 60_000;
  return Array.from({ length }, (_, i) => {
    const n = photos[i];
    return n ? photoMessage(`photo-${n}`, at + i) : photoMessage(`words-${i}`, at + i, { MimeType: '', MediaID: '' });
  });
}

// Serves photos 1200 pixels wide, plus the number in their ID, so each one's
// width says which it is.
async function servePhotos(page, answer = () => null) {
  await page.route(/\/api\/media\/photo-\d+(\?|$)/, async route => {
    const n = Number(/photo-(\d+)/.exec(route.request().url())[1]);
    const status = await answer(n, route.request().method());
    if (status) return route.fulfill({ status, body: 'Not here' });
    await route.fulfill({
      contentType: 'image/svg+xml',
      body: `<svg xmlns="http://www.w3.org/2000/svg" width="${1200 + n}" height="900"><rect width="100%" height="100%" fill="teal"/></svg>`,
    });
  });
}

async function openConversation(page, name) {
  await page.locator('#conversation-list .convo-name').getByText(name, { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText(name);
}

// Serves messages, oldest first, as the open thread.
async function openThread(page, messages, older = () => []) {
  await page.route(isThreadRead, async route => {
    const params = new URL(route.request().url()).searchParams;
    const batch = params.has('before') ? await older(params.get('before_id')) : messages;
    await route.fulfill({ json: batch.map(message => ({ ...message, ConversationID: conversationOf(route) })).reverse() });
  });
  await openConversation(page, 'Sarah Chen');
}

const redrawThread = page => page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());

// Opens a thread holding photos 1, 2 and 3, with a text, a video and a photo
// whose file is known to be missing between them. The video is still loading,
// so only its kind keeps the viewer off it. Returns the messages, oldest first.
async function openPhotoThread(page, answer) {
  await page.goto('/');
  await servePhotos(page, answer);
  await page.route(/\/api\/media\/clip(\?|$)/, () => {});
  const at = Date.now() - 60_000;
  const messages = [
    photoMessage('photo-1', at),
    photoMessage('photo-gone', at + 1, { media_unavailable: 'Image unavailable' }),
    photoMessage('photo-2', at + 2),
    { ...photoMessage('words', at + 3), MimeType: '', MediaID: '' },
    photoMessage('clip', at + 4, { MimeType: 'video/mp4' }),
    photoMessage('photo-3', at + 5),
  ];
  await openThread(page, messages);
  await expect.poll(() => inlinePhoto(page, 'photo-2').evaluate(el => el.naturalWidth)).toBe(1202);
  return messages;
}

// The open photo is photo n, and the buttons say whether there are others.
async function expectPhoto(page, n, { before = n > 1, after = n < 3 } = {}) {
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(1200 + n);
  await expect(photo(page)).toBeVisible();
  await expect(previous(page)).toHaveAttribute('aria-disabled', String(!before));
  await expect(next(page)).toHaveAttribute('aria-disabled', String(!after));
}

async function downloadedURL(page) {
  const [download] = await Promise.all([
    page.waitForEvent('download'),
    viewer(page).getByRole('button', { name: 'Download media' }).click(),
  ]);
  return download.url();
}

test('the buttons and arrow keys move between the photos in a conversation', async ({ page }) => {
  await openPhotoThread(page);
  await inlinePhoto(page, 'photo-1').click();
  await expectPhoto(page, 1);
  await page.keyboard.press('ArrowLeft');
  await page.keyboard.press('Control+ArrowRight');
  await expectPhoto(page, 1);
  await page.keyboard.press('ArrowRight');
  await expectPhoto(page, 2);
  await page.keyboard.press('ArrowRight');
  await expectPhoto(page, 3);
  await page.keyboard.press('ArrowRight');
  await next(page).click({ force: true }); // Playwright won't click a disabled button otherwise.
  await expectPhoto(page, 3);
  expect(await downloadedURL(page)).toContain('/api/media/photo-3');
  await previous(page).click();
  await expectPhoto(page, 2);
  await page.keyboard.press('ArrowLeft');
  await expectPhoto(page, 1);
  await next(page).click();
  await expectPhoto(page, 2);
});

test('arrow keys move around a zoomed photo, and the next photo opens unzoomed', async ({ page }) => {
  await openPhotoThread(page);
  await inlinePhoto(page, 'photo-2').click();
  await expectPhoto(page, 2);
  await page.keyboard.press('+');
  await page.keyboard.press('+');
  await expect(viewer(page)).toHaveClass(/is-zoomed/);
  const left = () => photo(page).evaluate(el => el.getBoundingClientRect().left);
  const start = await left();
  await page.keyboard.press('ArrowRight');
  await expect.poll(left).toBeLessThan(start);
  await page.keyboard.press('ArrowLeft');
  await page.keyboard.press('ArrowLeft');
  await expect.poll(left).toBeGreaterThan(start);
  await expectPhoto(page, 2);

  await next(page).click();
  await expectPhoto(page, 3);
  await expect(viewer(page)).not.toHaveClass(/is-zoomed/);
});

test('from the keyboard, focus stays on the button in use and returns to the photo shown last', async ({ page }) => {
  await openPhotoThread(page);
  await inlinePhoto(page, 'photo-1').focus();
  await page.keyboard.press('Enter');
  await expectPhoto(page, 1);
  // Focus starts on Close, the first control. These two are the last.
  await page.keyboard.press('Shift+Tab');
  for (const n of [2, 3]) {
    await expect(next(page)).toBeFocused();
    await page.keyboard.press('Enter');
    await expectPhoto(page, n);
  }
  await expect(next(page)).toBeFocused();
  await page.keyboard.press('Shift+Tab');
  await expect(previous(page)).toBeFocused();
  await page.keyboard.press('Enter');
  await expectPhoto(page, 2);
  await expect(previous(page)).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(viewer(page)).toHaveCount(0);
  await expect(inlinePhoto(page, 'photo-2')).toBeFocused();
});

test('Space on Next and Previous skips a failed outgoing photo and keeps button focus', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  const messages = photoHistory(3, { 0: 1, 1: 2, 2: 3 });
  Object.assign(messages[1], { IsFromMe: true, Status: 'OUTGOING_FAILED' });
  await openThread(page, messages);
  await expect.poll(() => inlinePhoto(page, 'photo-2').evaluate(el => el.naturalWidth)).toBe(1202);
  await inlinePhoto(page, 'photo-1').press('Enter');
  await expectPhoto(page, 1);
  await page.keyboard.press('Shift+Tab');
  await expect(next(page)).toBeFocused();
  await page.keyboard.press('Space');
  await expectPhoto(page, 3);
  await expect(next(page)).toBeFocused();
  await page.keyboard.press('Shift+Tab');
  await expect(previous(page)).toBeFocused();
  await page.keyboard.press('Space');
  await expectPhoto(page, 1);
  await expect(previous(page)).toBeFocused();
});

test('Shift+Left selects draft text without changing the photo', async ({ page }) => {
  await openPhotoThread(page);
  const composer = page.locator('#compose-input');
  await composer.fill('draft');
  await inlinePhoto(page, 'photo-2').click();
  await expectPhoto(page, 2);
  // An edit can finish and refocus the restored draft while the viewer is open.
  await composer.focus();
  await composer.evaluate(el => el.setSelectionRange(5, 5));
  await page.keyboard.press('Shift+ArrowLeft');
  await expect(composer).toBeFocused();
  expect(await composer.evaluate(el => [el.selectionStart, el.selectionEnd])).toEqual([4, 5]);
  await expectPhoto(page, 2);
});

test('Space does not close the viewer after an arrow key, and closing returns focus after the mouse too', async ({ page }) => {
  await openPhotoThread(page);
  await inlinePhoto(page, 'photo-1').focus();
  await page.keyboard.press('Enter');
  await expectPhoto(page, 1);
  await page.keyboard.press('ArrowRight');
  await expectPhoto(page, 2);
  await page.keyboard.press('Space');
  await expectPhoto(page, 2);
  await page.keyboard.press('Escape');

  await inlinePhoto(page, 'photo-2').click();
  await next(page).click();
  await expectPhoto(page, 3);
  await page.keyboard.press('Escape');
  await expect(viewer(page)).toHaveCount(0);
  await expect(inlinePhoto(page, 'photo-3')).toBeFocused();
});

// Only a photo opened or browsed from the keyboard gives focus back to its
// thumbnail, as before.
test('closing a photo opened with the mouse leaves its thumbnail unfocused', async ({ page }) => {
  await openPhotoThread(page);
  await inlinePhoto(page, 'photo-2').click();
  await expectPhoto(page, 2);
  await page.keyboard.press('Escape');
  await expect(viewer(page)).toHaveCount(0);
  await expect(inlinePhoto(page, 'photo-2')).not.toBeFocused();
});

test('a photo on its own has no buttons', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  await openThread(page, [photoMessage('photo-1', Date.now() - 60_000)]);
  await inlinePhoto(page, 'photo-1').click();
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(1201);
  await expect(viewer(page).getByRole('button', { name: 'Zoom in' })).toBeEnabled();
  await expect(next(page)).toHaveCount(0);
  await expect(previous(page)).toHaveCount(0);
  await page.keyboard.press('ArrowRight');
  await expect(photo(page)).toBeVisible();
});

test('a photo that goes missing while open can be left, and is then skipped', async ({ page }) => {
  let release;
  const held = new Promise(resolve => { release = resolve; });
  const messages = await openPhotoThread(page, n => (n === 3 ? held.then(() => 404) : null));
  await inlinePhoto(page, 'photo-2').click();
  await next(page).click();
  release();
  await expect(viewer(page)).toContainText('Image unavailable');
  // The next read of the thread says so too, and has no image for it.
  messages.at(-1).media_unavailable = 'Image unavailable';
  await redrawThread(page);
  await expect(page.locator('.msg[data-msg-id="photo-3"]')).toContainText('Image unavailable');
  await expect(inlinePhoto(page, 'photo-3')).toHaveCount(0);
  await expect(viewer(page)).toContainText('Image unavailable');
  await previous(page).click();
  await expectPhoto(page, 2, { after: false });
});

test('a failed photo is skipped, drawn or not, until it loads', async ({ page }) => {
  await page.goto('/');
  let missing = true;
  await servePhotos(page, n => n === 2 && missing ? 404 : null);
  const messages = photoHistory(200, { 10: 1, 198: 2, 199: 3 });
  await openThread(page, messages);
  await expect(page.locator('.msg[data-msg-id="photo-2"]')).toContainText('Image unavailable');
  await inlinePhoto(page, 'photo-3').click();
  await page.keyboard.press('ArrowLeft');
  await expectPhoto(page, 1);
  await expect(inlinePhoto(page, 'photo-2')).toHaveCount(0);
  await page.keyboard.press('ArrowRight');
  await expectPhoto(page, 3);
  await page.keyboard.press('ArrowLeft');
  await expectPhoto(page, 1);
  // Going back redraws the thumbnail, and this time it loads.
  missing = false;
  await page.keyboard.press('ArrowRight');
  await expectPhoto(page, 3);
  await expect.poll(() => inlinePhoto(page, 'photo-2').evaluate(el => el.naturalWidth)).toBe(1202);
  await page.keyboard.press('ArrowLeft');
  await expectPhoto(page, 2);
});

test('a late 404 cannot hide a photo that loaded on a later visit', async ({ page }) => {
  await page.goto('/');
  let release;
  const held = new Promise(resolve => { release = resolve; });
  let missing = true;
  let checking = false;
  await servePhotos(page, (n, method) => {
    if (n !== 3) return null;
    if (method !== 'HEAD') return missing ? 404 : null;
    checking = true;
    return held;
  });
  await openThread(page, photoHistory(200, { 10: 1, 198: 2, 199: 3 }));
  await expect.poll(() => checking).toBe(true);
  // The thread can be redrawn while it opens, so the photo fails for every
  // thumbnail drawn before this one is picked.
  const old = await inlinePhoto(page, 'photo-3').elementHandle();
  missing = false;

  // Leave the first thumbnail behind, then redraw it with the same media version.
  await inlinePhoto(page, 'photo-2').click();
  await previous(page).click();
  await expectPhoto(page, 1);
  await expect(inlinePhoto(page, 'photo-3')).toHaveCount(0);
  await next(page).click();
  await expectPhoto(page, 2);
  await expect(inlinePhoto(page, 'photo-3')).toHaveAttribute('data-media-loaded', 'true');
  release(404);
  await expect.poll(() => old.evaluate(el => el.dataset.mediaFailed)).toBe('true');
  await next(page).click();
  await expectPhoto(page, 3);
});

test('a failed photo is offered again once its media version changes', async ({ page }) => {
  await page.goto('/');
  let missing = true;
  await servePhotos(page, n => n === 2 && missing ? 404 : null);
  const messages = photoHistory(200, { 20: 2, 199: 3 });
  await openThread(page, messages);
  await inlinePhoto(page, 'photo-3').click();
  await page.keyboard.press('ArrowLeft');
  await expect(viewer(page)).toContainText('Image unavailable');
  await page.keyboard.press('ArrowRight');
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(1203);
  await expect(previous(page)).toHaveCount(0);
  await expect(inlinePhoto(page, 'photo-2')).toHaveCount(0);
  missing = false;
  messages[20].media_version = 'new';
  await redrawThread(page);
  await expectPhoto(page, 3);
  await page.keyboard.press('ArrowLeft');
  await expectPhoto(page, 2, { before: false });
});

test('the buttons follow the thread and keep focus: the only neighbor goes missing, and another photo arrives', async ({ page }) => {
  let release;
  const held = new Promise(resolve => { release = resolve; });
  await page.goto('/');
  await servePhotos(page, n => (n === 3 ? held.then(() => 404) : null));
  const at = Date.now() - 60_000;
  const messages = [photoMessage('photo-2', at), photoMessage('photo-3', at + 1)];
  await openThread(page, messages);
  await inlinePhoto(page, 'photo-2').click();
  await expectPhoto(page, 2, { before: false });
  await next(page).focus();
  release();
  await expectPhoto(page, 2, { before: false, after: false });
  await expect(next(page)).toBeFocused();

  messages.push(photoMessage('photo-4', at + 2));
  await redrawThread(page);
  await expectPhoto(page, 2, { before: false });
  await page.keyboard.press('Enter');
  await expectPhoto(page, 4);
  expect(await downloadedURL(page)).toContain('/api/media/photo-4');
});

test('a photo that is not ready yet loads without leaving it, and can then be zoomed', async ({ page }) => {
  let ready = false;
  await openPhotoThread(page, n => (n === 3 && !ready ? 503 : null));
  await inlinePhoto(page, 'photo-2').click();
  await next(page).click();
  await expect(viewer(page).locator('.msg-media-loading')).toBeVisible();
  // Its image in the thread is hidden, so the message box gets focus instead.
  await page.keyboard.press('Escape');
  await expect(page.locator('#compose-input')).toBeFocused();

  await inlinePhoto(page, 'photo-2').click();
  await next(page).click();
  ready = true;
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth), { timeout: 15_000 }).toBe(1203);
  await expectPhoto(page, 3);
  await expect(viewer(page).locator('.msg-media-loading')).toHaveCount(0);
  await viewer(page).getByRole('button', { name: 'Zoom in' }).click();
  await expect(viewer(page).getByRole('button', { name: 'Reset zoom' })).toHaveText('150%');
});

test('Escape focuses the thread when the thumbnail is retrying and the composer is disabled', async ({ page }) => {
  await openPhotoThread(page, n => n === 3 ? 503 : null);
  await inlinePhoto(page, 'photo-2').press('Enter');
  await page.keyboard.press('ArrowRight');
  await expect(viewer(page)).toContainText('Waiting for image');
  await expect(inlinePhoto(page, 'photo-3')).toHaveCSS('display', 'none');
  await page.locator('#compose-input').evaluate(el => { el.disabled = true; });
  await page.keyboard.press('Escape');
  await expect(viewer(page)).toHaveCount(0);
  await expect(page.locator('#messages-area :focus')).toHaveCount(1);
});

test('a photo still being sent is skipped until it is sent', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  const at = Date.now() - 60_000;
  const messages = [
    photoMessage('photo-1', at),
    photoMessage('photo-2', at + 1, { IsFromMe: true, Status: 'OUTGOING_SENDING' }),
    photoMessage('photo-3', at + 2),
  ];
  await openThread(page, messages);
  await expect.poll(() => inlinePhoto(page, 'photo-2').evaluate(el => el.naturalWidth)).toBe(1202);
  await inlinePhoto(page, 'photo-1').click();
  await next(page).click();
  await expectPhoto(page, 3);
  messages[1].Status = 'OUTGOING_DELIVERED';
  await redrawThread(page);
  await expect(page.locator('.msg[data-msg-id="photo-2"] .status-delivered')).toHaveCount(1);
  await previous(page).click();
  await expectPhoto(page, 2);
});

test('delivery of an undrawn photo reveals Previous', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  const messages = photoHistory(200, { 10: 1, 199: 2 });
  Object.assign(messages[10], { IsFromMe: true, Status: 'OUTGOING_SENDING' });
  await openThread(page, messages);
  await inlinePhoto(page, 'photo-2').click();
  await expect(viewer(page)).toBeVisible();
  await expect(previous(page)).toHaveCount(0);
  await expect(inlinePhoto(page, 'photo-1')).toHaveCount(0);
  messages[10].Status = 'OUTGOING_DELIVERED';
  await redrawThread(page);
  await expectPhoto(page, 2, { after: false });
  await expect(inlinePhoto(page, 'photo-1')).toHaveCount(0);
  await previous(page).click();
  await expectPhoto(page, 1);
});

test('Previous still works after a UUID placeholder is confirmed with the same media ID', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  const id = '4d17cd9c-79c2-44f1-abf7-e6d6f89c7217';
  await page.route(url => url.pathname === `/api/media/${id}` || url.pathname === '/api/media/photo-2',
    route => route.fulfill({ contentType: 'image/png', body: queuedPhoto }));
  const at = Date.now() - 60_000;
  const messages = [
    photoMessage('photo-1', at),
    photoMessage(id, at + 1, { IsFromMe: true, Status: 'OUTGOING_SENDING', MediaID: 'shared-media' }),
  ];
  await openThread(page, messages);
  await inlinePhoto(page, id).press('Enter');
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(5);
  Object.assign(messages[1], { MessageID: 'photo-2', Status: 'OUTGOING_DELIVERED' });
  await redrawThread(page);
  await expect(inlinePhoto(page, 'photo-2')).toBeVisible();
  await expect(inlinePhoto(page, id)).toHaveCount(0);
  await expect(previous(page)).toBeEnabled();
  await previous(page).click();
  await expectPhoto(page, 1);
});

test('a photo that is in the thread twice keeps its own place', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  const at = Date.now() - 60_000;
  await openThread(page, [
    photoMessage('photo-1', at, { MediaID: 'same' }),
    photoMessage('photo-2', at + 1),
    photoMessage('photo-3', at + 2, { MediaID: 'same' }),
    photoMessage('photo-4', at + 3),
  ]);
  await inlinePhoto(page, 'photo-3').press('Enter');
  await expectPhoto(page, 3, { after: true });
  await page.keyboard.press('ArrowRight');
  await expectPhoto(page, 4, { after: false });
  await page.keyboard.press('Escape');
  await expect(inlinePhoto(page, 'photo-4')).toBeFocused();
});

async function confirmFirstCopy(page, { first = 'tmp_v2_first', second = 'tmp_v2_second', sameMediaID = false } = {}) {
  await page.goto('/');
  await servePhotos(page);
  await page.route(url => url.pathname === `/api/media/${first}` || url.pathname === `/api/media/${second}`,
    route => route.fulfill({ contentType: 'image/png', body: queuedPhoto }));
  const at = Date.now() - 60_000;
  const sending = { IsFromMe: true, Status: 'OUTGOING_SENDING', MediaID: 'v2blob:same' };
  const messages = [
    photoMessage('photo-1', at),
    photoMessage(first, at + 1, sending),
    photoMessage(second, at + 2, sending),
  ];
  await openThread(page, messages);
  await inlinePhoto(page, first).press('Enter');
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(5);
  messages[1] = photoMessage('photo-2', at + 1, {
    IsFromMe: true, Status: 'OUTGOING_DELIVERED', MediaID: sameMediaID ? sending.MediaID : 'photo-2',
  });
  await redrawThread(page);
  await expect(inlinePhoto(page, 'photo-2')).toBeVisible();
  await expect(inlinePhoto(page, first)).toHaveCount(0);
}

test('a photo being sent twice is not confused with its copy when the first is confirmed', async ({ page }) => {
  await confirmFirstCopy(page);
  await page.keyboard.press('Escape');
  await expect(viewer(page)).toHaveCount(0);
  await expect(page.locator('#compose-input')).toBeFocused();
});

test('Previous still works when confirmation changes both the message and media IDs', async ({ page }) => {
  await confirmFirstCopy(page);
  await previous(page).click();
  await expectPhoto(page, 1);
});

test('a sending UUID copy cannot take focus when only it keeps the old media ID', async ({ page }) => {
  await confirmFirstCopy(page, { second: 'fb3e08d3-e887-4e0e-aaaf-ad7a0b16daba' });
  await page.keyboard.press('Escape');
  await expect(page.locator('#compose-input')).toBeFocused();
});

test('Escape returns to the confirmed copy when two UUID placeholders share a media ID', async ({ page }) => {
  await confirmFirstCopy(page, {
    first: '4d17cd9c-79c2-44f1-abf7-e6d6f89c7217',
    second: 'fb3e08d3-e887-4e0e-aaaf-ad7a0b16daba',
    sameMediaID: true,
  });
  await page.keyboard.press('Escape');
  await expect(inlinePhoto(page, 'photo-2')).toBeFocused();
});

test('a photo sent again is not confused with the earlier copy when it is confirmed', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  await page.route(/\/api\/media\/tmp_v2_again(\?|$)/,
    route => route.fulfill({ contentType: 'image/png', body: queuedPhoto }));
  const at = Date.now() - 60_000;
  const sent = { IsFromMe: true, Status: 'OUTGOING_DELIVERED', MediaID: 'v2blob:same' };
  const messages = [
    photoMessage('photo-1', at, sent),
    photoMessage('tmp_v2_again', at + 1, { ...sent, Status: 'OUTGOING_SENDING' }),
  ];
  await openThread(page, messages);
  await inlinePhoto(page, 'tmp_v2_again').press('Enter');
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(5);
  messages[1] = photoMessage('photo-2', at + 1, sent);
  await redrawThread(page);
  await expect(inlinePhoto(page, 'photo-2')).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(viewer(page)).toHaveCount(0);
  await expect(page.locator('#compose-input')).toBeFocused();
});

test('an older page reveals Previous and Escape restores the photo displaced by a later page', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  const messages = photoHistory(300, { 100: 1, 200: 2 });
  const release = new Map();
  await openThread(page, messages.slice(200), before => new Promise(resolve => release.set(before, resolve)));
  await inlinePhoto(page, 'photo-2').waitFor({ state: 'attached' });
  await page.evaluate(() => window.scrollToMessage('photo-2'));
  await expect.poll(() => release.has('photo-2')).toBe(true);
  await inlinePhoto(page, 'photo-2').press('Enter');
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(1202);
  await expect(previous(page)).toHaveCount(0);
  release.get('photo-2')(messages.slice(100, 200));
  await expectPhoto(page, 2, { after: false });
  await previous(page).click();
  await expectPhoto(page, 1);

  // Visiting the oldest loaded photo starts the next page. Return before it arrives.
  await expect.poll(() => release.has('photo-1')).toBe(true);
  await page.keyboard.press('ArrowRight');
  await expectPhoto(page, 2, { after: false });
  await expect(inlinePhoto(page, 'photo-2')).toBeInViewport();
  release.get('photo-1')(messages.slice(0, 100));
  await expect(inlinePhoto(page, 'photo-2')).toHaveCount(0);
  await page.keyboard.press('Escape');
  await expect(inlinePhoto(page, 'photo-2')).toBeFocused();
  await expect(inlinePhoto(page, 'photo-2')).toBeInViewport();
});

test('every loaded photo can be reached, and closing returns to the last one', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  // The thread draws 140 messages at a time, so only photo 3 is drawn at first,
  // and never all three.
  const messages = photoHistory(400, { 10: 1, 200: 2, 390: 3 });
  await openThread(page, messages);
  await expect(inlinePhoto(page, 'photo-2')).toHaveCount(0);
  await inlinePhoto(page, 'photo-3').click();
  for (const n of [3, 2, 1]) {
    await expectPhoto(page, n);
    await expect(inlinePhoto(page, `photo-${n}`)).toBeInViewport();
    await page.keyboard.press('ArrowLeft');
  }
  // The thread stays at the photo when a message arrives.
  messages.push(photoMessage('words-new', Date.now(), { MimeType: '', MediaID: '' }));
  const read = page.waitForResponse(response => isThreadRead(new URL(response.url())));
  await redrawThread(page);
  await read;
  await page.keyboard.press('ArrowRight');
  await expectPhoto(page, 2);
  await page.keyboard.press('Escape');
  await expect(inlinePhoto(page, 'photo-2')).toBeFocused();
  await expect(inlinePhoto(page, 'photo-2')).toBeInViewport();
});

test('a photo you send can be browsed once it is sent', async ({ page }) => {
  await page.goto('/');
  await servePhotos(page);
  // Newer than anything an earlier test sent, and older than this test's photo.
  const earlier = photoMessage('photo-1', Date.now());
  await page.route(isThreadRead, async route => {
    const response = await route.fetch();
    const messages = (await response.json()).filter(message => !message.MediaID || message.IsFromMe);
    const at = messages.findIndex(message => message.TimestampMS < earlier.TimestampMS);
    messages.splice(at < 0 ? messages.length : at, 0, { ...earlier, ConversationID: conversationOf(route) });
    await route.fulfill({ response, json: messages });
  });
  await openConversation(page, 'Sarah Chen');
  await expect.poll(() => inlinePhoto(page, 'photo-1').evaluate(el => el.naturalWidth)).toBe(1201);
  const rowIDs = () => page.evaluate(() => Array.from(document.querySelectorAll('#messages-area .msg'), row => row.dataset.msgId));
  const oldIDs = await rowIDs();

  await page.evaluate(() => window.dispatchEvent(new Event('offline')));
  await page.locator('#file-input').setInputFiles({ name: 'queued.png', mimeType: 'image/png', buffer: queuedPhoto });
  await page.locator('#send-btn').click();
  const queued = page.locator('#messages-area .msg img[src^="blob:"]');
  await expect.poll(() => queued.evaluate(el => el.naturalWidth)).toBe(5);
  await queued.click();
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(5);
  await previous(page).click();
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(1201);
  // It's still being sent, so there's no other photo to go to.
  // With no photo on either side the button is hidden too, so don't find it by role.
  await expect(viewer(page).locator('.fullscreen-next')).toHaveAttribute('aria-disabled', 'true');

  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  // Found in the thread, not by asking the viewer.
  const newIDs = async () => (await rowIDs()).filter(id => !oldIDs.includes(id) && !id.startsWith('tmp_'));
  await expect.poll(async () => (await newIDs()).length).toBe(1);
  await expect(next(page)).toHaveAttribute('aria-disabled', 'false');
  const [id] = await newIDs();
  await next(page).click();
  await expect.poll(() => photo(page).evaluate(el => el.naturalWidth)).toBe(5);
  expect(await photo(page).getAttribute('src')).toContain(`/api/media/${encodeURIComponent(id)}`);
  const download = page.waitForEvent('download');
  await viewer(page).getByRole('button', { name: 'Download media' }).click();
  expect(readFileSync(await (await download).path())).toEqual(queuedPhoto);
});

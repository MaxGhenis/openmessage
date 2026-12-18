const { test, expect } = require('@playwright/test');

const onePixelPNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
  'base64',
);

const LIST_KEY = 'openmessage.pendingSends.v1';

async function openConversation(page, name, platformText = '') {
  let row = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText(name, { exact: true }),
  });
  if (platformText) {
    row = row.filter({ hasText: platformText });
  }
  await row.first().click();
  await expect(page.locator('#chat-header-name')).toHaveText(name);
}

test('exposes Android Photo Picker attributes on #file-input, distinguishes #file-input vs #file-any-input, and attaches files from both', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Sarah Chen');

  const fileInput = page.locator('#file-input');
  await expect(fileInput).toHaveAttribute('accept', 'image/*,video/*');
  await expect(fileInput).toHaveAttribute('multiple', '');

  const anyInput = page.locator('#file-any-input');
  await expect(anyInput).not.toHaveAttribute('accept', /.+/);
  await expect(anyInput).toHaveAttribute('multiple', '');

  await page.locator('#attach-btn').click();
  const menu = page.locator('#context-menu');
  await expect(menu).toBeVisible();
  await expect(menu.locator('.context-menu-item', { hasText: 'Photos & videos' })).toBeVisible();
  await expect(menu.locator('.context-menu-item', { hasText: 'Audio & files' })).toBeVisible();

  const [photoChooser] = await Promise.all([
    page.waitForEvent('filechooser'),
    menu.locator('.context-menu-item', { hasText: 'Photos & videos' }).click(),
  ]);
  expect(photoChooser.isMultiple()).toBe(true);
  expect(await photoChooser.element().evaluate(el => el.id)).toBe('file-input');
  await expect(menu).toBeHidden();

  await photoChooser.setFiles({ name: 'photo.png', mimeType: 'image/png', buffer: onePixelPNG });
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-name')).toHaveText('photo.png');
  await page.locator('#attach-remove').click();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);

  await page.locator('#attach-btn').click();
  await expect(menu).toBeVisible();
  const [anyChooser] = await Promise.all([
    page.waitForEvent('filechooser'),
    menu.locator('.context-menu-item', { hasText: 'Audio & files' }).click(),
  ]);
  expect(anyChooser.isMultiple()).toBe(true);
  expect(await anyChooser.element().evaluate(el => el.id)).toBe('file-any-input');
  await expect(menu).toBeHidden();

  await anyChooser.setFiles({ name: 'voice-note.mp3', mimeType: 'audio/mpeg', buffer: Buffer.from('mp3') });
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-name')).toHaveText('voice-note.mp3');
  await page.locator('#attach-remove').click();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);

  // Clicking #attach-btn toggles the menu closed; Escape also closes it.
  await page.locator('#attach-btn').click();
  await expect(menu).toBeVisible();
  await page.locator('#attach-btn').click();
  await expect(menu).toBeHidden();

  await page.locator('#attach-btn').click();
  await expect(menu).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(menu).toBeHidden();
});

test('supports multi-photo selection, per-item removal, add-more, drag-and-drop, mobile viewport bounds, and disables Schedule for >1 attachment', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Jordan Rivera', 'WhatsApp');

  // Single attachment keeps Schedule enabled.
  await page.locator('#file-input').setInputFiles([
    { name: 'beach-1.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await expect(page.locator('#schedule-btn')).toBeEnabled();
  await expect(page.locator('#schedule-btn')).toHaveAttribute('title', 'Schedule send');

  // Adding more files disables Schedule with an explanatory tooltip.
  await page.locator('#file-input').setInputFiles([
    { name: 'beach-2.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'beach-3.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(3);
  await expect(page.locator('#attach-name')).toHaveText('3 photos');
  await expect(page.locator('#schedule-btn')).toBeDisabled();
  await expect(page.locator('#schedule-btn')).toHaveAttribute('title', 'Scheduling supports one attachment at a time');

  // Remove the middle item and verify the other two remain.
  await page.locator('.attach-item-remove[aria-label="Remove beach-2.png"]').click();
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
  await expect(page.locator('.attach-item-remove[aria-label="Remove beach-1.png"]')).toBeVisible();
  await expect(page.locator('.attach-item-remove[aria-label="Remove beach-3.png"]')).toBeVisible();
  await expect(page.locator('#schedule-btn')).toBeDisabled();

  // Drag-and-drop two more files onto #compose-bar appends to the queue.
  await page.locator('#compose-bar').evaluate((composeBar) => {
    const dt = new DataTransfer();
    dt.items.add(new File(['note one'], 'itinerary.txt', { type: 'text/plain' }));
    dt.items.add(new File(['note two'], 'tickets.pdf', { type: 'application/pdf' }));
    const ev = new Event('drop', { bubbles: true, cancelable: true });
    Object.defineProperty(ev, 'dataTransfer', { value: dt });
    composeBar.dispatchEvent(ev);
  });
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(4);
  await expect(page.locator('#attach-name')).toHaveText('4 attachments');

  // Narrow mobile viewport must keep #attach-preview bounded inside .chat-pane.
  await page.setViewportSize({ width: 340, height: 760 });
  const bounds = await page.evaluate(() => {
    const pane = document.querySelector('.chat-pane');
    const paneRect = pane.getBoundingClientRect();
    const previewRect = document.querySelector('#attach-preview').getBoundingClientRect();
    return {
      docOverflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
      paneOverflow: pane.scrollWidth - pane.clientWidth,
      previewRight: previewRect.right,
      paneRight: paneRect.right,
    };
  });
  expect(bounds.docOverflow).toBeLessThanOrEqual(1);
  expect(bounds.paneOverflow).toBeLessThanOrEqual(1);
  expect(bounds.previewRight).toBeLessThanOrEqual(bounds.paneRight + 1);

  // Removing items down to 1 transitions cleanly back to the single-item preview and re-enables Schedule.
  await page.locator('.attach-item-remove[aria-label="Remove beach-1.png"]').click();
  await page.locator('.attach-item-remove[aria-label="Remove beach-3.png"]').click();
  await page.locator('.attach-item-remove[aria-label="Remove itinerary.txt"]').click();
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(0);
  await expect(page.locator('#attach-name')).toHaveText('tickets.pdf');
  await expect(page.locator('#schedule-btn')).toBeEnabled();
  await expect(page.locator('#schedule-btn')).toHaveAttribute('title', 'Schedule send');

  // #attach-add-more opens #file-input directly to append another photo.
  const [addChooser] = await Promise.all([
    page.waitForEvent('filechooser'),
    page.locator('#attach-add-more').click(),
  ]);
  expect(addChooser.isMultiple()).toBe(true);
  await page.locator('#file-input').setInputFiles({ name: 'extra.png', mimeType: 'image/png', buffer: onePixelPNG });
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
  await expect(page.locator('#schedule-btn')).toBeDisabled();

  // Clicking #attach-remove clears the whole queue.
  await page.locator('#attach-remove').click();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(0);

  // Pasting multiple images into #compose-input queues all pasted images.
  await page.locator('#compose-input').evaluate((input, pngBase64) => {
    const bytes = Uint8Array.from(atob(pngBase64), c => c.charCodeAt(0));
    const dt = new DataTransfer();
    dt.items.add(new File([bytes], 'paste-1.png', { type: 'image/png' }));
    dt.items.add(new File([bytes], 'paste-2.png', { type: 'image/png' }));
    const ev = new Event('paste', { bubbles: true, cancelable: true });
    Object.defineProperty(ev, 'clipboardData', { value: dt });
    input.dispatchEvent(ev);
  }, onePixelPNG.toString('base64'));
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
  await expect(page.locator('#attach-name')).toHaveText('2 photos');
  await expect(page.locator('#schedule-btn')).toBeDisabled();
  await page.locator('#attach-remove').click();
});

test('allows picking attachments when queue is full for scheduling, and enforces exact batch capacity on send', async ({ page }) => {
  await page.addInitScript((storageKey) => {
    const existing = Array.from({ length: 49 }, (_, idx) => ({
      id: `prefill-${idx}`,
      conversation_id: 'other-convo',
      platform: 'sms',
      type: 'text',
      body: `queued ${idx}`,
      timestamp_ms: 1700000000000 + idx,
      status: 'failed',
      attempts: 1,
    }));
    localStorage.setItem(storageKey, JSON.stringify(existing));
  }, LIST_KEY);

  await page.goto('/');
  await openConversation(page, 'Sarah Chen');

  // Picking 1 photo when 49 items are queued succeeds (so Schedule remains available).
  await page.locator('#file-input').setInputFiles([
    { name: 'one.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#schedule-btn')).toBeEnabled();

  // Picking another photo also succeeds at pick time, and sending with SMS text (49 + 2 + 1 = 52 > 50)
  // is refused by sendMessage with exact count enforcement.
  await page.locator('#file-input').setInputFiles([
    { name: 'two.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
  await page.locator('#compose-input').fill('Trailing text pushes past 50');
  await page.locator('#send-btn').click();

  await expect(page.locator('#thread-feedback')).toContainText('Too many queued messages');
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
  await expect(page.locator('#compose-input')).toHaveValue('Trailing text pushes past 50');
});

test('preserves multi-photo attachments across edit cancel and sends sequential batches on WhatsApp, Signal, and SMS without doubling captions', async ({ page }) => {
  await page.goto('/');

  // 1. WhatsApp: 3 photos + caption + reply + edit-cancel preservation.
  await openConversation(page, 'Jordan Rivera', 'WhatsApp');
  const waSent = [];
  let waTextSends = 0;
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const req = route.request();
    const raw = req.postDataBuffer() ? req.postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const captionMatch = /name="caption"\r\n\r\n([^\r]*)/.exec(raw);
    const replyMatch = /name="reply_to_id"\r\n\r\n([^\r]*)/.exec(raw);
    waSent.push({
      filename: nameMatch ? nameMatch[1] : '',
      caption: captionMatch ? captionMatch[1] : '',
      replyToId: replyMatch ? replyMatch[1] : '',
    });
    await route.continue();
  });
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async (route) => {
    waTextSends += 1;
    await route.continue();
  });

  // Ensure an editable sent message exists for edit-preservation and reply tests.
  await page.locator('#compose-input').fill('Editable WA line');
  await page.locator('#send-btn').click();
  await expect(page.locator('#messages-area .msg.sent').filter({ hasText: 'Editable WA line' })).toBeVisible();
  waTextSends = 0;

  await page.locator('#file-input').setInputFiles([
    { name: 'wa-1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'wa-2.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'wa-3.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('Weekend batch');

  // Start and cancel editing a message: all 3 attachments should restore cleanly.
  const editableMsg = page.locator('#messages-area .msg.sent').filter({ hasText: 'Editable WA line' }).last();
  const editableMsgID = await editableMsg.getAttribute('data-msg-id');
  await editableMsg.hover();
  await editableMsg.locator('.action-edit').click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await page.locator('#compose-input').press('Escape');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(3);
  await expect(page.locator('#compose-input')).toHaveValue('Weekend batch');

  // Reply to the message and send the 3-photo batch: caption + reply_to_id go on the first photo only.
  await editableMsg.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);

  await page.locator('#send-btn').click();
  await expect(page.locator('#thread-feedback')).not.toContainText('reconnects');
  await expect.poll(() => waSent.length).toBe(3);
  expect(waSent).toEqual([
    { filename: 'wa-1.png', caption: 'Weekend batch', replyToId: editableMsgID || '' },
    { filename: 'wa-2.png', caption: '', replyToId: '' },
    { filename: 'wa-3.png', caption: '', replyToId: '' },
  ]);
  expect(waTextSends).toBe(0);
  await expect(page.locator('#messages-area .msg.sent').filter({ hasText: 'Weekend batch' })).toHaveCount(1);
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);

  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);
  await page.unroute(/\/api\/(send|v1\/outbox\/messages)$/);

  // 2. Signal: 2 photos + caption sends 2 media requests with caption on the first photo only.
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#chat-header-source')).toContainText('Signal');
  const signalSent = [];
  let signalTextSends = 0;
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const captionMatch = /name="caption"\r\n\r\n([^\r]*)/.exec(raw);
    signalSent.push({
      filename: nameMatch ? nameMatch[1] : '',
      caption: captionMatch ? captionMatch[1] : '',
    });
    await route.continue();
  });
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async (route) => {
    signalTextSends += 1;
    await route.continue();
  });

  await page.locator('#file-input').setInputFiles([
    { name: 'sig-1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'sig-2.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('Signal batch');
  await page.locator('#send-btn').click();

  await expect.poll(() => signalSent.length).toBe(2);
  expect(signalSent).toEqual([
    { filename: 'sig-1.png', caption: 'Signal batch' },
    { filename: 'sig-2.png', caption: '' },
  ]);
  expect(signalTextSends).toBe(0);
  await expect(page.locator('#messages-area .msg.sent').filter({ hasText: 'Signal batch' })).toHaveCount(1);

  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);
  await page.unroute(/\/api\/(send|v1\/outbox\/messages)$/);

  // 3. SMS/RCS: 2 photos + text sends 2 media requests without caption followed by 1 text request.
  await openConversation(page, 'Sarah Chen');
  const smsEvents = [];
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const captionMatch = /name="caption"\r\n\r\n([^\r]*)/.exec(raw);
    smsEvents.push({
      kind: 'media',
      filename: nameMatch ? nameMatch[1] : '',
      caption: captionMatch ? captionMatch[1] : '',
    });
    await route.continue();
  });
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async (route) => {
    const payload = route.request().postDataJSON();
    smsEvents.push({ kind: 'text', body: (payload && (payload.body || payload.message)) || '' });
    await route.continue();
  });

  await page.locator('#file-input').setInputFiles([
    { name: 'sms-1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'sms-2.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('SMS caption');
  await page.locator('#send-btn').click();

  await expect.poll(() => smsEvents.length).toBe(3);
  expect(smsEvents).toEqual([
    { kind: 'media', filename: 'sms-1.png', caption: '' },
    { kind: 'media', filename: 'sms-2.png', caption: '' },
    { kind: 'text', body: 'SMS caption' },
  ]);
  await expect(page.locator('#messages-area .msg.sent').filter({ hasText: 'SMS caption' })).toHaveCount(1);
});

test('handles offline IndexedDB queuing atomically and restores composer + reply when IndexedDB fails', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Jordan Rivera', 'WhatsApp');

  // Ensure a message exists to reply to on error restore.
  await page.locator('#compose-input').fill('Reply target for IDB error');
  await page.locator('#send-btn').click();
  const targetMsg = page.locator('#messages-area .msg.sent').filter({ hasText: 'Reply target for IDB error' }).last();
  await expect(targetMsg).toBeVisible();

  // Inject an IndexedDB put failure while offline.
  await page.evaluate(() => {
    window.dispatchEvent(new Event('offline'));
    window.__origIdbPut = IDBObjectStore.prototype.put;
    IDBObjectStore.prototype.put = function () {
      throw new DOMException('IDB write failed', 'QuotaExceededError');
    };
  });

  await targetMsg.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);

  await page.locator('#file-input').setInputFiles([
    { name: 'offline-1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'offline-2.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('Offline batch text');
  await page.locator('#send-btn').click();

  await expect(page.locator('#thread-feedback')).toContainText('browser storage');
  // localStorage must remain empty when IndexedDB transaction fails.
  expect(await page.evaluate(key => JSON.parse(localStorage.getItem(key) || '[]'), LIST_KEY)).toEqual([]);
  // Composer text, attachments, and reply target must all be restored.
  await expect(page.locator('#compose-input')).toHaveValue('Offline batch text');
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);

  // Restore IDB and verify offline queuing succeeds and flushes when back online.
  await page.evaluate(() => {
    IDBObjectStore.prototype.put = window.__origIdbPut;
  });
  const sentFilenames = [];
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    sentFilenames.push(nameMatch ? nameMatch[1] : '');
    await route.continue();
  });

  await page.locator('#send-btn').click();
  await expect.poll(() => page.evaluate(key => JSON.parse(localStorage.getItem(key) || '[]').length, LIST_KEY)).toBe(2);
  expect(sentFilenames).toEqual([]);

  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect.poll(() => sentFilenames.length).toBe(2);
  expect(sentFilenames).toEqual(['offline-1.png', 'offline-2.png']);
});

test('does not flush later queued items in the same conversation ahead of an earlier failed item waiting to retry', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Sarah Chen');

  let firstAttempt = true;
  const events = [];
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const filename = nameMatch ? nameMatch[1] : '';
    if (filename === 'order-1.png' && firstAttempt) {
      firstAttempt = false;
      events.push('fail:order-1.png');
      await route.fulfill({ status: 504, json: { error: 'gateway timeout' } });
      return;
    }
    events.push(`ok:${filename}`);
    await route.continue();
  });
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async (route) => {
    const payload = route.request().postDataJSON();
    events.push(`ok:text:${(payload && (payload.body || payload.message)) || ''}`);
    await route.continue();
  });

  await page.locator('#file-input').setInputFiles([
    { name: 'order-1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'order-2.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('Trailing SMS caption');
  await page.locator('#send-btn').click();

  // Wait for first failure and ensure order-2.png and text do NOT send ahead of order-1.png.
  await expect.poll(() => events.length).toBe(1);
  await page.waitForTimeout(300);
  expect(events).toEqual(['fail:order-1.png']);

  // Once the timed retry succeeds, items flush in strict FIFO order.
  await expect.poll(() => events.length, { timeout: 10000 }).toBe(4);
  expect(events).toEqual([
    'fail:order-1.png',
    'ok:order-1.png',
    'ok:order-2.png',
    'ok:text:Trailing SMS caption',
  ]);
});

test('places reply_to_id on caption entry or trailing text only on WhatsApp, Signal, and SMS', async ({ page }) => {
  await page.goto('/');

  // 1. WhatsApp: audio first + photo -> reply and caption both on photo;
  //    all audio + text -> reply on trailing text only (never quoted twice).
  await openConversation(page, 'Jordan Rivera', 'WhatsApp');
  let waMedia = [];
  let waTexts = [];
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const captionMatch = /name="caption"\r\n\r\n([^\r]*)/.exec(raw);
    const replyMatch = /name="reply_to_id"\r\n\r\n([^\r]*)/.exec(raw);
    waMedia.push({
      filename: nameMatch ? nameMatch[1] : '',
      caption: captionMatch ? captionMatch[1] : '',
      replyToId: replyMatch ? replyMatch[1] : '',
    });
    await route.continue();
  });
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async (route) => {
    const payload = route.request().postDataJSON();
    waTexts.push({
      body: (payload && (payload.body || payload.message)) || '',
      replyToId: (payload && payload.reply_to_id) || '',
    });
    await route.continue();
  });

  await page.locator('#compose-input').fill('WA reply target');
  await page.locator('#send-btn').click();
  const waTarget = page.locator('#messages-area .msg.sent').filter({ hasText: 'WA reply target' }).last();
  await expect(waTarget).toBeVisible();
  await expect(waTarget).not.toHaveAttribute('data-msg-id', /^tmp_/);
  const waTargetID = await waTarget.getAttribute('data-msg-id');
  waTexts = [];

  // Audio first + photo + caption + reply: reply goes on photo alongside caption.
  await waTarget.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await page.locator('#file-any-input').setInputFiles([
    { name: 'voice-first.mp3', mimeType: 'audio/mpeg', buffer: Buffer.from('mp3-1') },
    { name: 'photo-second.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('Photo carries caption and reply');
  await page.locator('#send-btn').click();

  await expect.poll(() => waMedia.length).toBe(2);
  expect(waMedia).toEqual([
    { filename: 'voice-first.mp3', caption: '', replyToId: '' },
    { filename: 'photo-second.png', caption: 'Photo carries caption and reply', replyToId: waTargetID || '' },
  ]);
  expect(waTexts).toEqual([]);

  // All audio + text + reply: reply goes on trailing text only (not duplicated on audio).
  waMedia = [];
  waTexts = [];
  await waTarget.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await page.locator('#file-any-input').setInputFiles([
    { name: 'audio-1.mp3', mimeType: 'audio/mpeg', buffer: Buffer.from('mp3-a') },
    { name: 'audio-2.mp3', mimeType: 'audio/mpeg', buffer: Buffer.from('mp3-b') },
  ]);
  await page.locator('#compose-input').fill('All audio trailing reply');
  await page.locator('#send-btn').click();

  await expect.poll(() => waMedia.length + waTexts.length).toBe(3);
  expect(waMedia).toEqual([
    { filename: 'audio-1.mp3', caption: '', replyToId: '' },
    { filename: 'audio-2.mp3', caption: '', replyToId: '' },
  ]);
  expect(waTexts).toEqual([
    { body: 'All audio trailing reply', replyToId: waTargetID || '' },
  ]);

  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);
  await page.unroute(/\/api\/(send|v1\/outbox\/messages)$/);

  // 2. Signal: reply + caption both go on the first attachment.
  await openConversation(page, 'Taylor Price');
  let sigMedia = [];
  let sigTexts = [];
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const captionMatch = /name="caption"\r\n\r\n([^\r]*)/.exec(raw);
    const replyMatch = /name="reply_to_id"\r\n\r\n([^\r]*)/.exec(raw);
    sigMedia.push({
      filename: nameMatch ? nameMatch[1] : '',
      caption: captionMatch ? captionMatch[1] : '',
      replyToId: replyMatch ? replyMatch[1] : '',
    });
    await route.continue();
  });
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async (route) => {
    sigTexts.push(route.request().postDataJSON());
    await route.continue();
  });

  await page.locator('#compose-input').fill('Signal reply target');
  await page.locator('#send-btn').click();
  const sigTarget = page.locator('#messages-area .msg.sent').filter({ hasText: 'Signal reply target' }).last();
  await expect(sigTarget).toBeVisible();
  await expect(sigTarget).not.toHaveAttribute('data-msg-id', /^tmp_/);
  const sigTargetID = await sigTarget.getAttribute('data-msg-id');
  sigTexts = [];

  await sigTarget.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await page.locator('#file-input').setInputFiles([
    { name: 'sig-r1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'sig-r2.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('Signal reply caption');
  await page.locator('#send-btn').click();

  await expect.poll(() => sigMedia.length).toBe(2);
  expect(sigMedia).toEqual([
    { filename: 'sig-r1.png', caption: 'Signal reply caption', replyToId: sigTargetID || '' },
    { filename: 'sig-r2.png', caption: '', replyToId: '' },
  ]);
  expect(sigTexts).toEqual([]);

  await page.unroute(/\/api\/(send-media|v1\/outbox\/media)$/);
  await page.unroute(/\/api\/(send|v1\/outbox\/messages)$/);

  // 3. SMS: reply goes on the trailing text only, never on attachments.
  await openConversation(page, 'Sarah Chen');
  let smsMedia = [];
  let smsTexts = [];
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const captionMatch = /name="caption"\r\n\r\n([^\r]*)/.exec(raw);
    const replyMatch = /name="reply_to_id"\r\n\r\n([^\r]*)/.exec(raw);
    smsMedia.push({
      filename: nameMatch ? nameMatch[1] : '',
      caption: captionMatch ? captionMatch[1] : '',
      replyToId: replyMatch ? replyMatch[1] : '',
    });
    await route.continue();
  });
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async (route) => {
    const payload = route.request().postDataJSON();
    smsTexts.push({
      body: (payload && (payload.body || payload.message)) || '',
      replyToId: (payload && payload.reply_to_id) || '',
    });
    await route.continue();
  });

  await page.locator('#compose-input').fill('SMS reply target');
  await page.locator('#send-btn').click();
  const smsTarget = page.locator('#messages-area .msg.sent').filter({ hasText: 'SMS reply target' }).last();
  await expect(smsTarget).toBeVisible();
  await expect(smsTarget).not.toHaveAttribute('data-msg-id', /^tmp_/);
  const smsTargetID = await smsTarget.getAttribute('data-msg-id');
  smsTexts = [];

  await smsTarget.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await page.locator('#file-input').setInputFiles([
    { name: 'sms-r1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'sms-r2.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('SMS trailing reply');
  await page.locator('#send-btn').click();

  await expect.poll(() => smsMedia.length + smsTexts.length).toBe(3);
  expect(smsMedia).toEqual([
    { filename: 'sms-r1.png', caption: '', replyToId: '' },
    { filename: 'sms-r2.png', caption: '', replyToId: '' },
  ]);
  expect(smsTexts).toEqual([
    { body: 'SMS trailing reply', replyToId: smsTargetID || '' },
  ]);
});

test('a stuck batch item holds only its batch and does not block later plain text, and failure releases later batch items', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Sarah Chen');

  let stuckMode = 'reconnect';
  const events = [];
  await page.route(/\/api\/(send-media|v1\/outbox\/media)$/, async (route) => {
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const filename = nameMatch ? nameMatch[1] : '';
    if (filename === 'stuck-1.png') {
      if (stuckMode === 'reconnect') {
        events.push('reconnect:stuck-1.png');
        await route.fulfill({ status: 500, json: { error: 'connection reset by peer' } });
        return;
      }
      events.push('fail413:stuck-1.png');
      await route.fulfill({ status: 413, json: { error: 'attachment too large' } });
      return;
    }
    events.push(`ok:${filename}`);
    await route.continue();
  });
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async (route) => {
    const payload = route.request().postDataJSON();
    events.push(`ok:text:${(payload && (payload.body || payload.message)) || ''}`);
    await route.continue();
  });

  await page.locator('#file-input').setInputFiles([
    { name: 'stuck-1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'stuck-2.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#send-btn').click();

  await expect.poll(() => events).toEqual(['reconnect:stuck-1.png']);
  // stuck-2.png is in the same batch, so it waits behind stuck-1.png.
  await page.waitForTimeout(250);
  expect(events).toEqual(['reconnect:stuck-1.png']);

  // A later plain text in the same conversation is NOT held by the stuck batch item.
  await page.locator('#compose-input').fill('Later plain text');
  await page.locator('#send-btn').click();
  await expect.poll(() => events).toEqual([
    'reconnect:stuck-1.png',
    'ok:text:Later plain text',
  ]);
  await expect(page.locator('#messages-area .msg.sent').filter({ hasText: 'Later plain text' })).toHaveCount(1);

  // Once stuck-1.png permanently fails (413), stuck-2.png is released and sends.
  stuckMode = 'fail413';
  const stuckBubble = page.locator('#messages-area .msg').filter({ has: page.locator('.msg-retry-send') }).first();
  await stuckBubble.locator('.msg-retry-send').click();
  await expect.poll(() => events).toEqual([
    'reconnect:stuck-1.png',
    'ok:text:Later plain text',
    'fail413:stuck-1.png',
    'ok:stuck-2.png',
  ]);
});

test('disables add-more and refuses drop and paste with a message while a schedule or send is in flight, and keeps newer text on save failure', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Sarah Chen');

  // 1. In-flight schedule disables #attach-add-more and refuses drop & paste with feedback.
  let releaseSchedule;
  const scheduleHeld = new Promise(resolve => { releaseSchedule = resolve; });
  let scheduleStartedResolve;
  const scheduleStarted = new Promise(resolve => { scheduleStartedResolve = resolve; });
  await page.route(/\/api\/(schedule-media|v1\/outbox\/media)$/, async (route) => {
    scheduleStartedResolve();
    await scheduleHeld;
    await route.continue();
  });

  await page.locator('#file-input').setInputFiles({ name: 'sched-1.png', mimeType: 'image/png', buffer: onePixelPNG });
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').first().click();
  await scheduleStarted;

  await expect(page.locator('#attach-add-more')).toBeDisabled();

  // Drop during in-flight schedule shows feedback and does not add a file.
  await page.locator('#compose-bar').evaluate((composeBar) => {
    const dt = new DataTransfer();
    dt.items.add(new File(['drop'], 'drop.txt', { type: 'text/plain' }));
    const ev = new Event('drop', { bubbles: true, cancelable: true });
    Object.defineProperty(ev, 'dataTransfer', { value: dt });
    composeBar.dispatchEvent(ev);
  });
  await expect(page.locator('#thread-feedback')).toContainText(/finish before attaching/i);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(0);

  // Paste during in-flight schedule shows feedback and does not add a file.
  await page.locator('#compose-input').evaluate((input, pngBase64) => {
    const bytes = Uint8Array.from(atob(pngBase64), c => c.charCodeAt(0));
    const dt = new DataTransfer();
    dt.items.add(new File([bytes], 'paste-inflight.png', { type: 'image/png' }));
    const ev = new Event('paste', { bubbles: true, cancelable: true });
    Object.defineProperty(ev, 'clipboardData', { value: dt });
    input.dispatchEvent(ev);
  }, onePixelPNG.toString('base64'));
  await expect(page.locator('#thread-feedback')).toContainText(/finish before attaching/i);

  const scheduleDone = page.waitForResponse(/\/api\/(schedule-media|v1\/outbox\/media)$/);
  releaseSchedule();
  await scheduleDone;
  await page.unroute(/\/api\/(schedule-media|v1\/outbox\/media)$/);
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);

  // 2. If IDB save fails after the user typed new text, the old text does not overwrite the new text.
  await page.evaluate(() => {
    window.__putRejectFn = null;
    const origPut = IDBObjectStore.prototype.put;
    IDBObjectStore.prototype.put = function (...args) {
      const store = this;
      const tx = store.transaction;
      window.__putStarted = true;
      const hold = () => {
        if (window.__failHeldPut) {
          try { tx.abort(); } catch (_) {}
          return;
        }
        const req = store.get('__hold_fail__');
        req.onsuccess = hold;
      };
      hold();
      return { addEventListener() {}, removeEventListener() {}, onsuccess: null, onerror: null };
    };
    window.__restorePut = () => { IDBObjectStore.prototype.put = origPut; };
  });

  await page.locator('#file-input').setInputFiles({ name: 'fail-late.png', mimeType: 'image/png', buffer: onePixelPNG });
  await page.locator('#compose-input').fill('Original doomed text');
  await page.locator('#send-btn').click();

  await expect.poll(() => page.evaluate(() => !!window.__putStarted)).toBe(true);
  await page.locator('#compose-input').fill('Newer typed message');
  await page.evaluate(() => { window.__failHeldPut = true; });

  await expect(page.locator('#thread-feedback')).toContainText('browser storage');
  await expect(page.locator('#compose-input')).toHaveValue('Newer typed message');
  await page.evaluate(() => window.__restorePut());
});

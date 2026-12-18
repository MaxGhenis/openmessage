const { test, expect } = require('@playwright/test');

const onePixelPNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
  'base64',
);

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

test('exposes Android Photo Picker attributes on #file-input and splits Photos & videos vs Audio & files menu', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Sarah Chen');

  const fileInput = page.locator('#file-input');
  await expect(fileInput).toHaveAttribute('accept', 'image/*,video/*');
  await expect(fileInput).toHaveAttribute('multiple', '');

  const anyInput = page.locator('#file-any-input');
  await expect(anyInput).toHaveAttribute('multiple', '');
  await expect(anyInput).not.toHaveAttribute('accept', /.+/);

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
  await expect(menu).toBeHidden();

  await page.locator('#attach-btn').click();
  await expect(menu).toBeVisible();
  const [anyChooser] = await Promise.all([
    page.waitForEvent('filechooser'),
    menu.locator('.context-menu-item', { hasText: 'Audio & files' }).click(),
  ]);
  expect(anyChooser.isMultiple()).toBe(true);
  await expect(menu).toBeHidden();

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

test('supports multi-photo selection, per-item removal, add-more, drag-and-drop, and mobile viewport bounds', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Jordan Rivera', 'WhatsApp');

  await page.locator('#file-input').setInputFiles([
    { name: 'beach-1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'beach-2.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'beach-3.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(3);
  await expect(page.locator('#attach-name')).toHaveText('3 photos');

  // Remove the middle item and verify the other two remain.
  await page.locator('.attach-item-remove[aria-label="Remove beach-2.png"]').click();
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
  await expect(page.locator('.attach-item-remove[aria-label="Remove beach-1.png"]')).toBeVisible();
  await expect(page.locator('.attach-item-remove[aria-label="Remove beach-3.png"]')).toBeVisible();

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

  // Removing items down to 1 transitions cleanly back to the single-item preview.
  await page.locator('.attach-item-remove[aria-label="Remove beach-1.png"]').click();
  await page.locator('.attach-item-remove[aria-label="Remove beach-3.png"]').click();
  await page.locator('.attach-item-remove[aria-label="Remove itinerary.txt"]').click();
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(0);
  await expect(page.locator('#attach-name')).toHaveText('tickets.pdf');

  // #attach-add-more opens #file-input directly to append another photo.
  const [addChooser] = await Promise.all([
    page.waitForEvent('filechooser'),
    page.locator('#attach-add-more').click(),
  ]);
  expect(addChooser.isMultiple()).toBe(true);
  await page.locator('#file-input').setInputFiles({ name: 'extra.png', mimeType: 'image/png', buffer: onePixelPNG });
  await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);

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
  await page.locator('#attach-remove').click();
});

test('preserves multi-photo attachments across edit cancel and sends sequential batches on WhatsApp, Signal, and SMS', async ({ page }) => {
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

  // Ensure an editable sent message exists for ArrowUp edit-preservation and reply tests.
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
  await expect.poll(() => waSent.length).toBe(3);
  expect(waSent).toEqual([
    { filename: 'wa-1.png', caption: 'Weekend batch', replyToId: editableMsgID || '' },
    { filename: 'wa-2.png', caption: '', replyToId: '' },
    { filename: 'wa-3.png', caption: '', replyToId: '' },
  ]);
  expect(waTextSends).toBe(0);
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
});

test('scheduleSend partial failure drops already-scheduled prefix and retries only remaining files', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Taylor Price');

  let mediaAttempt = 0;
  const scheduledFilenames = [];
  await page.route(/\/api\/(schedule-media|v1\/outbox\/media)$/, async (route) => {
    mediaAttempt += 1;
    const raw = route.request().postDataBuffer() ? route.request().postDataBuffer().toString('latin1') : '';
    const nameMatch = /filename="([^"]+)"/.exec(raw);
    const filename = nameMatch ? nameMatch[1] : '';
    if (mediaAttempt === 2) {
      await route.fulfill({ status: 500, contentType: 'text/plain', body: 'Injected second-file failure' });
      return;
    }
    scheduledFilenames.push(filename);
    await route.continue();
  });

  await page.locator('#file-input').setInputFiles([
    { name: 'sched-1.png', mimeType: 'image/png', buffer: onePixelPNG },
    { name: 'sched-2.png', mimeType: 'image/png', buffer: onePixelPNG },
  ]);
  await page.locator('#compose-input').fill('Scheduled batch');

  await page.locator('#schedule-btn').click();
  await page.locator('.context-menu-item[data-action="sched:9"]').click();

  await expect(page.locator('#thread-feedback')).toContainText('Injected second-file failure');
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-name')).toHaveText('sched-2.png');
  await expect(page.locator('#compose-input')).toHaveValue('');

  // Retrying schedules only sched-2.png without duplicating sched-1.png.
  await page.locator('#schedule-btn').click();
  await page.locator('.context-menu-item[data-action="sched:9"]').click();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  expect(scheduledFilenames).toEqual(['sched-1.png', 'sched-2.png']);
});

test('receives multiple shared photos from PWA share_target via service worker and attaches them on thread selection', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');
  const context = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await context.newPage();
    await page.goto('/');

    // Wait for /sw.js to activate and control this page.
    await page.evaluate(async () => {
      const reg = await navigator.serviceWorker.ready;
      if (!navigator.serviceWorker.controller && reg.active) {
        await new Promise((resolve) => {
          navigator.serviceWorker.addEventListener('controllerchange', resolve, { once: true });
        });
      }
    });

    // Submit a multipart/form-data POST to /share-target like Android Chrome's Web Share Target v2.
    await page.evaluate((pngBase64) => {
      const bytes = Uint8Array.from(atob(pngBase64), c => c.charCodeAt(0));
      const dt = new DataTransfer();
      dt.items.add(new File([bytes], 'shared-1.png', { type: 'image/png' }));
      dt.items.add(new File([bytes], 'shared-2.png', { type: 'image/png' }));

      const form = document.createElement('form');
      form.method = 'POST';
      form.action = '/share-target';
      form.enctype = 'multipart/form-data';

      const textInput = document.createElement('input');
      textInput.type = 'hidden';
      textInput.name = 'text';
      textInput.value = 'From Google Photos';
      form.appendChild(textInput);

      const fileInput = document.createElement('input');
      fileInput.type = 'file';
      fileInput.name = 'media';
      fileInput.multiple = true;
      fileInput.files = dt.files;
      form.appendChild(fileInput);

      document.body.appendChild(form);
      form.submit();
    }, onePixelPNG.toString('base64'));

    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-copy')).toContainText('2 photos + text ready');
    expect(new URL(page.url()).searchParams.has('share')).toBe(false);

    // Selecting a conversation populates the multi-photo queue and compose input, then clears the banner.
    await openConversation(page, 'Jordan Rivera', 'WhatsApp');
    await expect(page.locator('#share-target-banner')).toBeHidden();
    await expect(page.locator('#attach-preview')).toHaveClass(/active/);
    await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
    await expect(page.locator('#attach-name')).toHaveText('2 photos');
    await expect(page.locator('#compose-input')).toHaveValue('From Google Photos');

    // Reloading after consumption does not resurrect the share banner.
    await page.reload();
    await expect(page.locator('#share-target-banner')).toBeHidden();
  } finally {
    await context.close();
  }
});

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

async function waitForServiceWorkerControl(page) {
  await page.goto('/');
  await page.evaluate(async () => {
    await navigator.serviceWorker.ready;
    if (!navigator.serviceWorker.controller) {
      await new Promise((resolve) => {
        navigator.serviceWorker.addEventListener('controllerchange', resolve, { once: true });
      });
    }
  });
}

async function submitShareTargetForm(page, { files = [], text = '', title = '', url = '' } = {}) {
  await page.evaluate(({ pngBase64, files, text, title, url }) => {
    const defaultBytes = Uint8Array.from(atob(pngBase64), c => c.charCodeAt(0));
    const dt = new DataTransfer();
    for (const f of files) {
      let content;
      if (Array.isArray(f.bytes)) {
        content = new Uint8Array(f.bytes);
      } else if (f.sizeBytes) {
        content = new Uint8Array(f.sizeBytes);
      } else {
        content = defaultBytes;
      }
      dt.items.add(new File([content], f.name, { type: f.type }));
    }

    const form = document.createElement('form');
    form.method = 'POST';
    form.action = '/share-target';
    form.enctype = 'multipart/form-data';

    const addHidden = (name, value) => {
      if (!value) return;
      const input = document.createElement('input');
      input.type = 'hidden';
      input.name = name;
      input.value = value;
      form.appendChild(input);
    };
    addHidden('title', title);
    addHidden('text', text);
    addHidden('url', url);

    if (files.length) {
      const fileInput = document.createElement('input');
      fileInput.type = 'file';
      fileInput.name = 'media';
      fileInput.multiple = true;
      fileInput.files = dt.files;
      form.appendChild(fileInput);
    }

    document.body.appendChild(form);
    form.submit();
  }, { pngBase64: onePixelPNG.toString('base64'), files, text, title, url });
}

async function readAllShareIDs(page) {
  return page.evaluate(async () => {
    const db = await new Promise((resolve, reject) => {
      const req = indexedDB.open('openmessage-share-target', 1);
      req.onupgradeneeded = () => {
        if (!req.result.objectStoreNames.contains('shares')) {
          req.result.createObjectStore('shares', { keyPath: 'id' });
        }
      };
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    });
    try {
      return await new Promise((resolve, reject) => {
        const tx = db.transaction('shares', 'readonly');
        const req = tx.objectStore('shares').getAllKeys();
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
    } finally {
      db.close();
    }
  });
}

async function readAllShareRecordsSummary(page) {
  return page.evaluate(async () => {
    const db = await new Promise((resolve, reject) => {
      const req = indexedDB.open('openmessage-share-target', 1);
      req.onupgradeneeded = () => {
        if (!req.result.objectStoreNames.contains('shares')) {
          req.result.createObjectStore('shares', { keyPath: 'id' });
        }
      };
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    });
    try {
      return await new Promise((resolve, reject) => {
        const tx = db.transaction('shares', 'readonly');
        const req = tx.objectStore('shares').getAll();
        req.onsuccess = () => resolve((req.result || []).map(r => ({
          id: r.id,
          text: r.text,
          createdAt: r.createdAt,
          fileNames: (r.files || []).map(f => f.name),
        })));
        req.onerror = () => reject(req.error);
      });
    } finally {
      db.close();
    }
  });
}

test('survives reload, shows names and text, preserves bytes/order on Attach here, handles multi-tab, and deletes on Attach or Cancel', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');
  const context = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await context.newPage();
    await waitForServiceWorkerControl(page);

    const file1Bytes = Array.from(Buffer.concat([onePixelPNG, Buffer.from('ALPHA-111')]));
    const file2Bytes = Array.from(Buffer.from('VIDEO-BETA-222222'));
    const file3Bytes = Array.from(Buffer.concat([onePixelPNG, Buffer.from('GAMMA-3333')]));

    // Share with title, text containing a longer URL, a prefix URL (must NOT be dropped), and a video + photos.
    await submitShareTargetForm(page, {
      title: 'Album title',
      text: 'Check https://example.com/albums/123',
      url: 'https://example.com/albums',
      files: [
        { name: 'first.png', type: 'image/png', bytes: file1Bytes },
        { name: 'second.mp4', type: 'video/mp4', bytes: file2Bytes },
        { name: 'third.png', type: 'image/png', bytes: file3Bytes },
      ],
    });

    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-copy')).toContainText('3 files (first.png, second.mp4, third.png)');
    await expect(page.locator('#share-target-copy')).toContainText('Album title');
    await expect(page.locator('#share-target-attach')).toBeVisible();
    expect(new URL(page.url()).searchParams.has('share')).toBe(false);

    // Record remains stored in IndexedDB before Attach/Cancel and survives reload.
    expect((await readAllShareIDs(page)).length).toBe(1);
    await page.reload();
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-copy')).toContainText('3 files (first.png, second.mp4, third.png)');
    expect((await readAllShareIDs(page)).length).toBe(1);

    // A second tab sees the same pending share.
    const page2 = await context.newPage();
    await page2.goto('/');
    await expect(page2.locator('#share-target-banner')).toBeVisible();
    await expect(page2.locator('#share-target-copy')).toContainText('first.png');

    // Open target conversation and pre-fill compose text to verify append behavior.
    await openConversation(page, 'Jordan Rivera', 'WhatsApp');
    await page.locator('#compose-input').fill('Existing line');
    await expect(page.locator('#share-target-attach')).toBeEnabled();
    await page.locator('#share-target-attach').click();

    await expect(page.locator('#share-target-banner')).toBeHidden();
    await expect(page.locator('#attach-preview')).toHaveClass(/active/);
    await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(3);
    await expect(page.locator('#attach-name')).toHaveText('3 attachments');
    await expect(page.locator('#compose-input')).toHaveValue(
      'Existing line\nAlbum title\nCheck https://example.com/albums/123\nhttps://example.com/albums',
    );

    // Verify exact order of preview tiles and that sending uploads all 3 files in order with exact bytes.
    const previewLabels = await page.locator('#attach-preview-list .attach-preview-item .attach-item-remove')
      .evaluateAll(els => els.map(el => el.getAttribute('aria-label')));
    expect(previewLabels).toEqual([
      'Remove first.png',
      'Remove second.mp4',
      'Remove third.png',
    ]);

    const uploadedFiles = [];
    await page.route('**/api/v1/outbox/media', async (route) => {
      const req = route.request();
      const buf = req.postDataBuffer();
      const contentType = req.headers()['content-type'] || '';
      const form = await new Response(buf, { headers: { 'content-type': contentType } }).formData();
      const file = form.get('file');
      uploadedFiles.push({
        name: file.name,
        bytes: Array.from(new Uint8Array(await file.arrayBuffer())),
      });
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'queued', message_id: `mock-media-${uploadedFiles.length}` }),
      });
    });

    await page.locator('#send-btn').click();
    await expect.poll(() => uploadedFiles.length).toBe(3);
    expect(uploadedFiles).toEqual([
      { name: 'first.png', bytes: file1Bytes },
      { name: 'second.mp4', bytes: file2Bytes },
      { name: 'third.png', bytes: file3Bytes },
    ]);
    await page.unroute('**/api/v1/outbox/media');

    // Stored record is gone after Attach and stays gone after reload.
    expect(await readAllShareIDs(page)).toEqual([]);
    await page.reload();
    await expect(page.locator('#share-target-banner')).toBeHidden();

    // Tab 2 clicking Attach after Tab 1 took it must NOT attach a duplicate, and Tab 1's copy stays.
    await openConversation(page2, 'Jordan Rivera', 'WhatsApp');
    await page2.locator('#share-target-attach').click();
    await expect(page2.locator('#share-target-banner')).toBeVisible();
    await expect(page2.locator('#share-target-banner')).toHaveClass(/is-error/);
    await expect(page2.locator('#share-target-copy')).toContainText('no longer available');
    await expect(page2.locator('#attach-preview')).not.toHaveClass(/active/);
    await expect(page2.locator('#compose-input')).toHaveValue('');
    await page2.close();

    // Share with title === url and no text must deduplicate the URL line, and Cancel deletes it.
    await submitShareTargetForm(page, {
      title: 'https://example.com/only',
      text: '',
      url: 'https://example.com/only',
    });
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-copy')).toContainText('https://example.com/only');
    const saved = await readAllShareRecordsSummary(page);
    expect(saved).toHaveLength(1);
    expect(saved[0].text).toBe('https://example.com/only');

    await page.locator('#share-target-cancel').click();
    await expect(page.locator('#share-target-banner')).toBeHidden();
    expect(await readAllShareIDs(page)).toEqual([]);
    await page.reload();
    await expect(page.locator('#share-target-banner')).toBeHidden();
  } finally {
    await context.close();
  }
});

test('rejects non-media MIME types, excessive file counts, oversized text, and oversized Content-Length', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');
  const context = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await context.newPage();
    await waitForServiceWorkerControl(page);

    // 1. Non-image/video MIME type is rejected with share_error banner.
    await submitShareTargetForm(page, {
      files: [{ name: 'doc.pdf', type: 'application/pdf' }],
    });
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).toHaveClass(/is-error/);
    await expect(page.locator('#share-target-copy')).toContainText('Could not load shared attachment');
    await page.locator('#share-target-cancel').click();
    await expect(page.locator('#share-target-banner')).toBeHidden();

    // 2. More than 20 files per share is rejected.
    const tooManyFiles = Array.from({ length: 21 }, (_, idx) => ({
      name: `photo-${idx + 1}.png`,
      type: 'image/png',
    }));
    await submitShareTargetForm(page, { files: tooManyFiles });
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).toHaveClass(/is-error/);
    await page.locator('#share-target-cancel').click();

    // 3. Oversized text (>65536 chars) is rejected.
    await submitShareTargetForm(page, {
      text: 'x'.repeat(70000),
    });
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).toHaveClass(/is-error/);
    await page.locator('#share-target-cancel').click();

    // 4. Oversized POST body (>100 MiB) is rejected with share_error=1 before formData().
    const oversizedRedirectURL = await page.evaluate(async () => {
      const formData = new FormData();
      formData.append('media', new Blob([new Uint8Array(101 * 1024 * 1024)], { type: 'image/png' }), 'huge.png');
      const resp = await fetch('/share-target', {
        method: 'POST',
        body: formData,
      });
      return resp.url;
    });
    expect(new URL(oversizedRedirectURL).searchParams.get('share_error')).toBe('1');
  } finally {
    await context.close();
  }
});

test('never evicts unexpired shares when full, prunes expired shares on startup and Attach, and rejects malformed or missing records', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');
  const context = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await context.newPage();
    await waitForServiceWorkerControl(page);

    // 1. Seed 1 expired share and 10 valid shares in IndexedDB.
    await page.evaluate(async () => {
      const db = await new Promise((resolve, reject) => {
        const req = indexedDB.open('openmessage-share-target', 1);
        req.onupgradeneeded = () => {
          if (!req.result.objectStoreNames.contains('shares')) {
            req.result.createObjectStore('shares', { keyPath: 'id' });
          }
        };
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
      await new Promise((resolve, reject) => {
        const tx = db.transaction('shares', 'readwrite');
        const store = tx.objectStore('shares');
        store.clear();
        const now = Date.now();
        store.put({
          id: 'expired-share',
          files: [],
          text: 'stale text',
          createdAt: now - (2 * 60 * 60 * 1000),
        });
        for (let i = 0; i < 10; i++) {
          store.put({
            id: `valid-${i}`,
            files: [],
            text: `share ${i}`,
            createdAt: now - (10 - i) * 1000,
          });
        }
        tx.oncomplete = resolve;
        tx.onerror = () => reject(tx.error);
      });
      db.close();
    });

    // Submitting an 11th share prunes expired-share, keeps ALL 10 unexpired shares, and shows storage-full message.
    await submitShareTargetForm(page, { text: 'eleventh share' });
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).toHaveClass(/is-error/);
    await expect(page.locator('#share-target-copy')).toContainText('storage is full');

    const storedIDs = await readAllShareIDs(page);
    expect(storedIDs).not.toContain('expired-share');
    expect(storedIDs).toHaveLength(10);
    expect(storedIDs).toContain('valid-0');
    expect(storedIDs).toContain('valid-9');

    // Dismissing the storage-full error reveals the existing pending share so the user can act on it.
    await page.locator('#share-target-cancel').click();
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).not.toHaveClass(/is-error/);
    await expect(page.locator('#share-target-copy')).toContainText('share 9');

    // 2. Missing share ID shows a visible message.
    await page.goto('/?share=missing-share-id');
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).toHaveClass(/is-error/);
    await expect(page.locator('#share-target-copy')).toContainText('no longer available');

    // 3. Startup prunes expired records and rejects malformed records as a whole (neither valid file nor text leaks).
    await page.evaluate(async (pngBase64) => {
      const bytes = Uint8Array.from(atob(pngBase64), c => c.charCodeAt(0));
      const db = await new Promise((resolve, reject) => {
        const req = indexedDB.open('openmessage-share-target', 1);
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
      await new Promise((resolve, reject) => {
        const tx = db.transaction('shares', 'readwrite');
        const store = tx.objectStore('shares');
        store.clear();
        const now = Date.now();
        store.put({
          id: 'expired-startup',
          files: [],
          text: 'should be pruned on startup',
          createdAt: now - (2 * 60 * 60 * 1000),
        });
        store.put({
          id: 'malformed-record',
          files: [
            {
              name: 'ok.png',
              type: 'image/png',
              size: bytes.byteLength,
              lastModified: now,
              blob: new Blob([bytes], { type: 'image/png' }),
            },
            {
              name: 'bad.pdf',
              type: 'application/pdf',
              size: 4,
              lastModified: now,
              blob: new Blob(['abcd'], { type: 'application/pdf' }),
            },
          ],
          text: 'Valid text that must be rejected with whole record',
          createdAt: now,
        });
        tx.oncomplete = resolve;
        tx.onerror = () => reject(tx.error);
      });
      db.close();
    }, onePixelPNG.toString('base64'));

    await page.goto('/');
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).toHaveClass(/is-error/);
    await expect(page.locator('#share-target-copy')).toContainText('invalid');
    expect(await readAllShareIDs(page)).toEqual([]);

    // 4. Expiry is also checked when Attach is pressed.
    await submitShareTargetForm(page, { text: 'Soon to expire share' });
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).not.toHaveClass(/is-error/);
    await openConversation(page, 'Jordan Rivera', 'WhatsApp');

    // Backdate the stored record's createdAt past the 1-hour expiry window before clicking Attach.
    await page.evaluate(async () => {
      const db = await new Promise((resolve, reject) => {
        const req = indexedDB.open('openmessage-share-target', 1);
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
      await new Promise((resolve, reject) => {
        const tx = db.transaction('shares', 'readwrite');
        const store = tx.objectStore('shares');
        const req = store.getAll();
        req.onsuccess = () => {
          for (const rec of req.result || []) {
            rec.createdAt = Date.now() - (2 * 60 * 60 * 1000);
            store.put(rec);
          }
        };
        tx.oncomplete = resolve;
        tx.onerror = () => reject(tx.error);
      });
      db.close();
    });

    await page.locator('#share-target-attach').click();
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-banner')).toHaveClass(/is-error/);
    await expect(page.locator('#share-target-copy')).toContainText('expired');
    await expect(page.locator('#compose-input')).toHaveValue('');
    expect(await readAllShareIDs(page)).toEqual([]);
  } finally {
    await context.close();
  }
});

test('disables Attach here while editing, sending, or on an unsupported route, and stays visible inside mobile threads', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');

  // Desktop: unsupported route, active edit, and send-in-flight disable Attach here.
  const desktopCtx = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await desktopCtx.newPage();
    await waitForServiceWorkerControl(page);

    let whatsappReady = false;
    await page.route('**/api/status', async (route) => {
      const resp = await route.fetch();
      const json = await resp.json();
      json.whatsapp = { ...(json.whatsapp || {}), connected: whatsappReady, paired: whatsappReady };
      await route.fulfill({ response: resp, json });
    });

    await submitShareTargetForm(page, {
      text: 'Route and edit test payload',
      files: [{ name: 'clip.mp4', type: 'video/mp4' }],
    });
    await expect(page.locator('#share-target-banner')).toBeVisible();

    // Route cannot take files while WhatsApp is disconnected & unpaired, whereas SMS route can.
    await openConversation(page, 'Jordan Rivera', 'WhatsApp');
    await expect(page.locator('#share-target-attach')).toBeDisabled();
    await openConversation(page, 'Paged Thread');
    await expect(page.locator('#share-target-attach')).toBeEnabled();

    // Reconnect WhatsApp and reload (share survives reload) -> Attach becomes enabled on WhatsApp.
    whatsappReady = true;
    await page.reload();
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await openConversation(page, 'Jordan Rivera', 'WhatsApp');
    await expect(page.locator('#share-target-attach')).toBeEnabled();

    // Send a unique message and identify it uniquely by settled data-msg-id (not fixed text with .last()).
    const uniqueText = `Editable WA ${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
    await page.locator('#compose-input').fill(uniqueText);
    await page.locator('#send-btn').click();
    const editableMsg = page.locator('#messages-area .msg.sent[data-msg-id]:not([data-msg-id^="tmp_"]):not([data-msg-id^="pending-"])').filter({ hasText: uniqueText });
    await expect(editableMsg).toHaveCount(1);
    const msgID = await editableMsg.getAttribute('data-msg-id');
    const msgByID = page.locator(`#messages-area .msg.sent[data-msg-id="${msgID}"]`);
    await msgByID.hover();
    await expect(msgByID.locator('.action-edit')).toBeVisible();
    await msgByID.locator('.action-edit').click();
    await expect(page.locator('#edit-indicator')).toHaveClass(/show/);

    // While editing, Attach here is disabled.
    await expect(page.locator('#share-target-attach')).toBeDisabled();

    // Gate /api/edit and subsequent message poll so composeSendInFlight stays true after clearEdit().
    let releaseEdit;
    const editGate = new Promise((resolve) => {
      releaseEdit = resolve;
    });
    let releasePoll;
    const pollGate = new Promise((resolve) => {
      releasePoll = resolve;
    });
    let holdNextPoll = false;

    await page.route('**/api/edit', async (route) => {
      await editGate;
      holdNextPoll = true;
      await route.continue();
    });
    await page.route('**/api/conversations/**/messages**', async (route) => {
      if (holdNextPoll) {
        holdNextPoll = false;
        await pollGate;
      }
      await route.continue().catch(() => {});
    });

    await page.locator('#compose-input').fill(`${uniqueText} updated`);
    await page.locator('#send-btn').click();
    await expect(page.locator('#share-target-attach')).toBeDisabled();

    // /api/edit completes -> clearEdit runs while composeSendInFlight is still true for loadMessages().
    releaseEdit();
    await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
    await expect(page.locator('#share-target-attach')).toBeDisabled();

    // Release poll -> composeSendInFlight clears -> Attach here re-enables and works!
    releasePoll();
    await expect(page.locator('#share-target-attach')).toBeEnabled();
    await page.locator('#share-target-attach').click();
    await expect(page.locator('#share-target-banner')).toBeHidden();
    await expect(page.locator('#attach-preview')).toHaveClass(/active/);
    await expect(page.locator('#compose-input')).toHaveValue('Route and edit test payload');
  } finally {
    await desktopCtx.close();
  }

  // Mobile: banner is visible on landing (Attach disabled) and inside an open conversation (Attach enabled).
  const mobileCtx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const mobilePage = await mobileCtx.newPage();
    await waitForServiceWorkerControl(mobilePage);

    await submitShareTargetForm(mobilePage, {
      text: 'Mobile share text',
      files: [{ name: 'mobile.png', type: 'image/png' }],
    });

    await expect(mobilePage.locator('#share-target-banner')).toBeVisible();
    await expect(mobilePage.locator('#share-target-attach')).toBeDisabled();

    await openConversation(mobilePage, 'Jordan Rivera', 'WhatsApp');
    await expect(mobilePage.locator('body')).toHaveClass(/thread-open/);
    await expect(mobilePage.locator('#share-target-banner')).toBeVisible();
    await expect(mobilePage.locator('#share-target-attach')).toBeEnabled();

    await mobilePage.locator('#share-target-attach').click();
    await expect(mobilePage.locator('#share-target-banner')).toBeHidden();
    await expect(mobilePage.locator('#attach-preview')).toHaveClass(/active/);
    await expect(mobilePage.locator('#compose-input')).toHaveValue('Mobile share text');

    // Error URL on mobile landing still renders visibly and dismisses.
    await mobilePage.goto('/?share_error=1');
    await expect(mobilePage.locator('#share-target-banner')).toBeVisible();
    await expect(mobilePage.locator('#share-target-banner')).toHaveClass(/is-error/);
    await expect(mobilePage.locator('#share-target-copy')).toContainText('Could not load shared attachment');
    await mobilePage.locator('#share-target-cancel').click();
    await expect(mobilePage.locator('#share-target-banner')).toBeHidden();
  } finally {
    await mobileCtx.close();
  }
});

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
    const bytes = Uint8Array.from(atob(pngBase64), c => c.charCodeAt(0));
    const dt = new DataTransfer();
    for (const f of files) {
      const content = f.sizeBytes ? new Uint8Array(f.sizeBytes) : bytes;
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

test('receives multiple shared photos from PWA share_target via service worker and attaches them on thread selection', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');
  const context = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await context.newPage();
    await waitForServiceWorkerControl(page);

    await submitShareTargetForm(page, {
      text: 'From Google Photos',
      files: [
        { name: 'shared-1.png', type: 'image/png' },
        { name: 'shared-2.png', type: 'image/png' },
      ],
    });

    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-copy')).toContainText('2 photos + text ready');
    expect(new URL(page.url()).searchParams.has('share')).toBe(false);

    await openConversation(page, 'Jordan Rivera', 'WhatsApp');
    await expect(page.locator('#share-target-banner')).toBeHidden();
    await expect(page.locator('#attach-preview')).toHaveClass(/active/);
    await expect(page.locator('#attach-preview-list .attach-preview-item')).toHaveCount(2);
    await expect(page.locator('#attach-name')).toHaveText('2 photos');
    await expect(page.locator('#compose-input')).toHaveValue('From Google Photos');

    await page.reload();
    await expect(page.locator('#share-target-banner')).toBeHidden();
  } finally {
    await context.close();
  }
});

test('rejects non-media MIME types, excessive file counts, and oversized Content-Length', async ({ browser }) => {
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

    // 3. Oversized POST body (>100 MiB) is rejected with share_error=1 before formData().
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

test('caps stored shares in IndexedDB and prunes expired shares on read and write', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');
  const context = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await context.newPage();
    await waitForServiceWorkerControl(page);

    // Seed an expired share and 10 valid shares in IndexedDB.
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

    // Submitting a new share prunes expired-share and evicts oldest valid-0 so total <= 10.
    await submitShareTargetForm(page, { text: 'newest share' });
    await expect(page.locator('#share-target-banner')).toBeVisible();
    await expect(page.locator('#share-target-copy')).toContainText('Shared text ready');

    const storedIDs = await page.evaluate(async () => {
      const db = await new Promise((resolve, reject) => {
        const req = indexedDB.open('openmessage-share-target', 1);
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
    expect(storedIDs).not.toContain('expired-share');
    expect(storedIDs).not.toContain('valid-0');
    expect(storedIDs.length).toBeLessThanOrEqual(10);

    // Navigating with an expired share ID prunes it and does not show the banner.
    await page.evaluate(async () => {
      const db = await new Promise((resolve, reject) => {
        const req = indexedDB.open('openmessage-share-target', 1);
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
      await new Promise((resolve, reject) => {
        const tx = db.transaction('shares', 'readwrite');
        tx.objectStore('shares').put({
          id: 'expired-direct',
          files: [],
          text: 'expired direct',
          createdAt: Date.now() - (2 * 60 * 60 * 1000),
        });
        tx.oncomplete = resolve;
        tx.onerror = () => reject(tx.error);
      });
      db.close();
    });

    await page.goto('/?share=expired-direct');
    await expect(page.locator('#share-target-banner')).toBeHidden();
    const afterExpiredRead = await page.evaluate(async () => {
      const db = await new Promise((resolve, reject) => {
        const req = indexedDB.open('openmessage-share-target', 1);
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
      try {
        return await new Promise((resolve, reject) => {
          const tx = db.transaction('shares', 'readonly');
          const req = tx.objectStore('shares').get('expired-direct');
          req.onsuccess = () => resolve(req.result || null);
          req.onerror = () => reject(req.error);
        });
      } finally {
        db.close();
      }
    });
    expect(afterExpiredRead).toBeNull();
  } finally {
    await context.close();
  }
});

test('defers share attachment until platform status loads and does not overwrite active compose edit', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');
  const context = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await context.newPage();
    await waitForServiceWorkerControl(page);

    // Seed a valid share in IndexedDB, then delay /api/status so conversations load first.
    await page.evaluate(async (pngBase64) => {
      const bytes = Uint8Array.from(atob(pngBase64), c => c.charCodeAt(0));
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
        tx.objectStore('shares').put({
          id: 'delayed-status-share',
          files: [{
            name: 'delayed.png',
            type: 'image/png',
            size: bytes.byteLength,
            lastModified: Date.now(),
            blob: new Blob([bytes], { type: 'image/png' }),
          }],
          text: 'Delayed status text',
          createdAt: Date.now(),
        });
        tx.oncomplete = resolve;
        tx.onerror = () => reject(tx.error);
      });
      db.close();
    }, onePixelPNG.toString('base64'));

    let releaseStatus;
    let statusBlocked = true;
    const statusGate = new Promise((resolve) => {
      releaseStatus = resolve;
    });
    await page.route('**/api/status', async (route) => {
      if (statusBlocked) {
        await statusGate;
      }
      await route.continue().catch(() => {});
    });

    await page.goto('/?share=delayed-status-share');
    await openConversation(page, 'Jordan Rivera', 'WhatsApp');

    // Before /api/status resolves, share must NOT fail with route-unavailable feedback.
    await expect(page.locator('#thread-feedback')).not.toHaveClass(/active/);
    await expect(page.locator('#share-target-banner')).toBeVisible();

    // Once /api/status resolves, the pending share attaches automatically.
    statusBlocked = false;
    releaseStatus();
    await expect(page.locator('#share-target-banner')).toBeHidden();
    await expect(page.locator('#attach-preview')).toHaveClass(/active/);
    await expect(page.locator('#attach-name')).toHaveText('delayed.png');
    await expect(page.locator('#compose-input')).toHaveValue('Delayed status text');
  } finally {
    await context.close();
  }
});

test('does not overwrite active compose edit (editingMsg) on late share arrival and renders errors on mobile landing', async ({ browser }) => {
  const { authenticatedStorageState } = require('./control-token');

  // Desktop: verify editingMsg is never overwritten by a late share arrival and resumes on cancel.
  const desktopCtx = await browser.newContext({
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const page = await desktopCtx.newPage();
    await waitForServiceWorkerControl(page);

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
        tx.objectStore('shares').put({
          id: 'edit-guard-share',
          files: [],
          text: 'Should not overwrite edit',
          createdAt: Date.now(),
        });
        tx.oncomplete = resolve;
        tx.onerror = () => reject(tx.error);
      });
      db.close();
    });

    await page.addInitScript(() => {
      const origOpen = indexedDB.open.bind(indexedDB);
      window.__shareReadGate = new Promise((resolve) => {
        window.__releaseShareRead = resolve;
      });
      indexedDB.open = function (name, ...rest) {
        const req = origOpen(name, ...rest);
        if (name !== 'openmessage-share-target') return req;
        const proxy = {};
        let onsuccessHandler = null;
        let onupgradeneededHandler = null;
        let onerrorHandler = null;
        Object.defineProperty(proxy, 'onsuccess', {
          get() { return onsuccessHandler; },
          set(fn) { onsuccessHandler = fn; },
        });
        Object.defineProperty(proxy, 'onupgradeneeded', {
          get() { return onupgradeneededHandler; },
          set(fn) { onupgradeneededHandler = fn; },
        });
        Object.defineProperty(proxy, 'onerror', {
          get() { return onerrorHandler; },
          set(fn) { onerrorHandler = fn; },
        });
        Object.defineProperty(proxy, 'result', { get() { return req.result; } });
        Object.defineProperty(proxy, 'error', { get() { return req.error; } });
        req.onupgradeneeded = (ev) => {
          if (typeof onupgradeneededHandler === 'function') onupgradeneededHandler.call(proxy, ev);
        };
        req.onerror = (ev) => {
          if (typeof onerrorHandler === 'function') onerrorHandler.call(proxy, ev);
        };
        req.onsuccess = (ev) => {
          window.__shareReadGate.then(() => {
            if (typeof onsuccessHandler === 'function') onsuccessHandler.call(proxy, ev);
          });
        };
        return proxy;
      };
    });

    await page.goto('/?share=edit-guard-share');
    await openConversation(page, 'Jordan Rivera', 'WhatsApp');

    await page.locator('#compose-input').fill('Editable WA line');
    await page.locator('#send-btn').click();
    const editableMsg = page.locator('#messages-area .msg.sent').filter({ hasText: 'Editable WA line' }).last();
    await expect(editableMsg).toBeVisible();
    await editableMsg.hover();
    await editableMsg.locator('.action-edit').click();
    await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
    await page.locator('#compose-input').fill('Editing in progress');

    // Release IndexedDB read so late share arrival runs while editingMsg is active.
    await page.evaluate(() => window.__releaseShareRead());

    await expect(page.locator('#thread-feedback')).toContainText('Finish or cancel editing');
    await expect(page.locator('#compose-input')).toHaveValue('Editing in progress');
    await expect(page.locator('#share-target-banner')).toBeVisible();

    // Cancelling edit applies the waiting share without losing it.
    await page.locator('#edit-close').click();
    await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
    await expect(page.locator('#share-target-banner')).toBeHidden();
    await expect(page.locator('#compose-input')).toHaveValue('Should not overwrite edit');
  } finally {
    await desktopCtx.close();
  }

  // Mobile landing screen: verify ?share_error=1 renders visibly in #share-target-banner.
  const mobileCtx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    serviceWorkers: 'allow',
    storageState: authenticatedStorageState,
  });
  try {
    const mobilePage = await mobileCtx.newPage();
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

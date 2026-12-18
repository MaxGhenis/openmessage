const CACHE_NAME = 'openmessage-static-v3';
const SHARE_TARGET_DB_NAME = 'openmessage-share-target';
const SHARE_TARGET_DB_STORE = 'shares';
const SHARE_TARGET_MAX_AGE_MS = 60 * 60 * 1000;
const STATIC_ASSETS = [
  '/',
  '/manifest.webmanifest',
  '/favicon.svg',
  '/platform-signal.svg',
  '/platform-whatsapp.svg',
  '/pwa-icon-192.png?v=2',
  '/pwa-icon-512.png?v=2',
  '/pwa-icon-maskable-512.png?v=2',
];

function openShareTargetDB() {
  return new Promise((resolve, reject) => {
    const req = indexedDB.open(SHARE_TARGET_DB_NAME, 1);
    req.onupgradeneeded = () => {
      if (!req.result.objectStoreNames.contains(SHARE_TARGET_DB_STORE)) {
        req.result.createObjectStore(SHARE_TARGET_DB_STORE, { keyPath: 'id' });
      }
    };
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error || new Error('open share target storage'));
  });
}

function shareTargetID() {
  if (self.crypto && typeof self.crypto.randomUUID === 'function') {
    return self.crypto.randomUUID();
  }
  return `share_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 10)}`;
}

async function storeSharedPayload(record) {
  const db = await openShareTargetDB();
  try {
    await new Promise((resolve, reject) => {
      const tx = db.transaction(SHARE_TARGET_DB_STORE, 'readwrite');
      const store = tx.objectStore(SHARE_TARGET_DB_STORE);
      const now = Date.now();
      const cursorReq = store.openCursor();
      cursorReq.onsuccess = () => {
        const cursor = cursorReq.result;
        if (!cursor) return;
        const val = cursor.value;
        if (!val || now - Number(val.createdAt || 0) > SHARE_TARGET_MAX_AGE_MS) {
          cursor.delete();
        }
        cursor.continue();
      };
      store.put(record);
      tx.oncomplete = () => resolve();
      tx.onabort = () => reject(tx.error || new Error('share target storage aborted'));
      tx.onerror = () => reject(tx.error || new Error('share target storage failed'));
    });
  } finally {
    db.close();
  }
}

async function handleShareTarget(request) {
  try {
    const formData = await request.formData();
    const title = String(formData.get('title') || '').trim();
    const text = String(formData.get('text') || '').trim();
    const sharedURL = String(formData.get('url') || '').trim();
    const textParts = [];
    if (title && (!text || !text.includes(title))) textParts.push(title);
    if (text) textParts.push(text);
    if (sharedURL && (!text || !text.includes(sharedURL))) textParts.push(sharedURL);
    const combinedText = textParts.join('\n').trim();

    const files = formData
      .getAll('media')
      .filter((entry) => entry && typeof entry.arrayBuffer === 'function' && (entry.size > 0 || entry.name))
      .map((file, index) => ({
        name: String(file.name || '').trim() || `shared-${index + 1}`,
        type: String(file.type || '').trim() || 'application/octet-stream',
        lastModified: Number(file.lastModified || Date.now()),
        blob: file,
      }));

    if (!files.length && !combinedText) {
      return Response.redirect('/', 303);
    }

    const id = shareTargetID();
    await storeSharedPayload({
      id,
      files,
      text: combinedText,
      createdAt: Date.now(),
    });
    return Response.redirect(`/?share=${encodeURIComponent(id)}`, 303);
  } catch (err) {
    console.error('Failed to process share target payload:', err);
    return Response.redirect('/?share_error=1', 303);
  }
}

self.addEventListener('install', (event) => {
  event.waitUntil(
    caches.open(CACHE_NAME)
      // A failed download fails the install, so the working worker and its
      // cache stay until the next try. Activation deletes the old cache.
      .then((cache) => cache.addAll(STATIC_ASSETS))
      .then(() => self.skipWaiting())
  );
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys()
      .then((keys) => Promise.all(keys.filter((key) => key !== CACHE_NAME).map((key) => caches.delete(key))))
      .then(() => self.clients.claim())
  );
});

self.addEventListener('fetch', (event) => {
  const request = event.request;
  const url = new URL(request.url);
  if (url.origin !== self.location.origin) return;

  if (request.method === 'POST' && url.pathname === '/share-target') {
    event.respondWith(handleShareTarget(request));
    return;
  }

  if (request.method !== 'GET') return;
  if (url.pathname.startsWith('/api/')) return;
  if (url.pathname === '/share-target') {
    event.respondWith(Response.redirect('/', 303));
    return;
  }

  if (request.mode === 'navigate') {
    event.respondWith(
      fetch(request)
        .then((response) => {
          const copy = response.clone();
          caches.open(CACHE_NAME).then((cache) => cache.put('/', copy)).catch(() => undefined);
          return response;
        })
        .catch(() => caches.match('/'))
    );
    return;
  }

  event.respondWith(
    caches.match(request).then((cached) => cached || fetch(request).then((response) => {
      if (response.ok && STATIC_ASSETS.includes(url.pathname + url.search)) {
        const copy = response.clone();
        caches.open(CACHE_NAME).then((cache) => cache.put(request, copy)).catch(() => undefined);
      }
      return response;
    }))
  );
});

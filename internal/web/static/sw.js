const CACHE_NAME = 'openmessage-static-v3';
const SHARE_TARGET_DB_NAME = 'openmessage-share-target';
const SHARE_TARGET_DB_STORE = 'shares';
const SHARE_TARGET_MAX_AGE_MS = 60 * 60 * 1000;
const SHARE_TARGET_MAX_POST_BYTES = 100 * 1024 * 1024;
const SHARE_TARGET_MAX_FILES = 20;
const SHARE_TARGET_MAX_TEXT_CHARS = 65536;
const SHARE_TARGET_MAX_STORED_SHARES = 10;
const SHARE_TARGET_MAX_STORED_BYTES = 100 * 1024 * 1024;
const STATIC_ASSETS = [
  '/',
  '/manifest.webmanifest',
  '/emoji-data.js?v=b50c9a2d',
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

function isAcceptedShareMediaType(mimeType) {
  const normalized = String(mimeType || '').trim().toLowerCase();
  return normalized.startsWith('image/') || normalized.startsWith('video/');
}

class ShareTargetError extends Error {
  constructor(code, message) {
    super(message);
    this.name = 'ShareTargetError';
    this.code = code;
  }
}

function isShareRecordExpired(record, now = Date.now()) {
  const createdAt = Number(record && record.createdAt);
  return !Number.isFinite(createdAt) || createdAt <= 0 || (now - createdAt > SHARE_TARGET_MAX_AGE_MS);
}

function normalizeShareLines(value) {
  return String(value || '')
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
}

function extractShareTokens(value) {
  return String(value || '')
    .trim()
    .split(/\s+/)
    .filter(Boolean);
}

function combineShareTargetText(rawTitle, rawText, rawURL) {
  const title = String(rawTitle || '').trim();
  const text = String(rawText || '').trim();
  const sharedURL = String(rawURL || '').trim();
  const parts = [];
  if (title) {
    const textLines = new Set(normalizeShareLines(text));
    const titleLines = normalizeShareLines(title);
    if (!text || titleLines.some((line) => !textLines.has(line))) {
      parts.push(title);
    }
  }
  if (text) {
    parts.push(text);
  }
  if (sharedURL) {
    const combinedSoFar = parts.join('\n');
    const existingLines = new Set(normalizeShareLines(combinedSoFar));
    const existingTokens = new Set(extractShareTokens(combinedSoFar));
    if (!existingLines.has(sharedURL) && !existingTokens.has(sharedURL)) {
      parts.push(sharedURL);
    }
  }
  return parts.join('\n').trim();
}

function shareRecordBytes(record) {
  if (!record) return 0;
  let bytes = typeof record.text === 'string' ? record.text.length * 2 : 0;
  if (Array.isArray(record.files)) {
    for (const file of record.files) {
      if (!file) continue;
      bytes += Number(file.size || (file.blob && file.blob.size) || 0);
    }
  }
  return bytes;
}

async function pruneExpiredSharePayloads() {
  if (typeof indexedDB === 'undefined') return;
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
        if (!val || isShareRecordExpired(val, now)) {
          cursor.delete();
        }
        cursor.continue();
      };
      tx.oncomplete = () => resolve();
      tx.onabort = () => reject(tx.error || new Error('prune share target storage aborted'));
      tx.onerror = () => reject(tx.error || new Error('prune share target storage failed'));
    });
  } finally {
    db.close();
  }
}

async function readCappedRequestFormData(request, maxBytes) {
  const contentLengthHeader = request.headers.get('content-length');
  if (contentLengthHeader !== null) {
    const contentLength = Number(contentLengthHeader);
    if (!Number.isFinite(contentLength) || contentLength < 0 || contentLength > maxBytes) {
      throw new Error('Share target payload exceeds byte limit');
    }
  }
  if (!request.body) {
    return new Response(null, { headers: request.headers }).formData();
  }
  const reader = request.body.getReader();
  const chunks = [];
  let totalBytes = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      if (value && value.byteLength) {
        totalBytes += value.byteLength;
        if (totalBytes > maxBytes) {
          await reader.cancel().catch(() => {});
          throw new Error('Share target payload exceeds byte limit');
        }
        chunks.push(value);
      }
    }
  } finally {
    reader.releaseLock();
  }
  return new Response(new Blob(chunks), {
    headers: { 'content-type': request.headers.get('content-type') || '' },
  }).formData();
}

async function storeSharedPayload(record) {
  const incomingBytes = shareRecordBytes(record);
  if (incomingBytes > SHARE_TARGET_MAX_STORED_BYTES) {
    throw new ShareTargetError('1', 'Share target payload exceeds storage limit');
  }
  const db = await openShareTargetDB();
  try {
    await new Promise((resolve, reject) => {
      const tx = db.transaction(SHARE_TARGET_DB_STORE, 'readwrite');
      const store = tx.objectStore(SHARE_TARGET_DB_STORE);
      const now = Date.now();
      const existing = [];
      let pendingError = null;
      const cursorReq = store.openCursor();
      cursorReq.onsuccess = () => {
        const cursor = cursorReq.result;
        if (!cursor) {
          const totalBytes = existing.reduce((sum, item) => sum + item.bytes, 0);
          if (
            existing.length >= SHARE_TARGET_MAX_STORED_SHARES ||
            totalBytes + incomingBytes > SHARE_TARGET_MAX_STORED_BYTES
          ) {
            pendingError = new ShareTargetError('storage_full', 'Share target storage is full');
            tx.abort();
            return;
          }
          store.put(record);
          return;
        }
        const val = cursor.value;
        if (!val || isShareRecordExpired(val, now)) {
          cursor.delete();
        } else {
          existing.push({
            id: cursor.primaryKey,
            bytes: shareRecordBytes(val),
          });
        }
        cursor.continue();
      };
      tx.oncomplete = () => resolve();
      tx.onabort = () => reject(pendingError || tx.error || new Error('share target storage aborted'));
      tx.onerror = () => reject(pendingError || tx.error || new Error('share target storage failed'));
    });
  } finally {
    db.close();
  }
}

async function handleShareTarget(request) {
  try {
    const formData = await readCappedRequestFormData(request, SHARE_TARGET_MAX_POST_BYTES);
    const title = String(formData.get('title') || '').trim();
    const text = String(formData.get('text') || '').trim();
    const sharedURL = String(formData.get('url') || '').trim();
    if (
      title.length > SHARE_TARGET_MAX_TEXT_CHARS ||
      text.length > SHARE_TARGET_MAX_TEXT_CHARS ||
      sharedURL.length > SHARE_TARGET_MAX_TEXT_CHARS
    ) {
      return Response.redirect('/?share_error=1', 303);
    }
    const combinedText = combineShareTargetText(title, text, sharedURL);
    if (combinedText.length > SHARE_TARGET_MAX_TEXT_CHARS) {
      return Response.redirect('/?share_error=1', 303);
    }

    const rawFiles = formData
      .getAll('media')
      .filter((entry) => entry && typeof entry.arrayBuffer === 'function' && (entry.size > 0 || entry.name));

    if (rawFiles.length > SHARE_TARGET_MAX_FILES) {
      return Response.redirect('/?share_error=1', 303);
    }
    if (rawFiles.some((file) => !isAcceptedShareMediaType(file.type))) {
      return Response.redirect('/?share_error=1', 303);
    }

    const files = rawFiles.map((file, index) => ({
      name: String(file.name || '').trim() || `shared-${index + 1}`,
      type: String(file.type || '').trim().toLowerCase(),
      size: Number(file.size || 0),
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
    const errorCode = err instanceof ShareTargetError && err.code === 'storage_full' ? 'storage_full' : '1';
    return Response.redirect(`/?share_error=${errorCode}`, 303);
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
    Promise.all([
      caches.keys()
        .then((keys) => Promise.all(keys.filter((key) => key !== CACHE_NAME).map((key) => caches.delete(key)))),
      pruneExpiredSharePayloads().catch((err) => console.error('Failed to prune expired shares:', err)),
    ]).then(() => self.clients.claim())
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

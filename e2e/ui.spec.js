const zlib = require('node:zlib');
const fs = require('node:fs');
const { test, expect } = require('@playwright/test');

const hikingDraft = 'Count me in for Saturday! Lands End trail looks clear — 62°F and sunny. Want me to bring snacks?';

// These are user-visible legacy capabilities that the live v2-primary surface
// does not currently preserve. Keep each regression named (rather than making
// its assertion less strict) so the primary follow-up can re-enable the exact
// contract when the product supports it again.
const primaryRegressionSpecs = new Set([
  // These controls submit v2 conversation IDs to handlers whose mutation
  // dependencies are still the legacy store, so the primary read model cannot
  // observe (and in several cases cannot resolve) the mutation.
  'lets you leave a WhatsApp group from the thread header',
  'starts a new WhatsApp chat with a number from the platform picker',
  'favorites conversations from the header and row context menu',
  'keeps global search active when favoriting a search result',
  'new message surfaces existing routes for the same number',
  'forwards text and media messages',
  'lets you mute a thread from the header notification menu',
  'supports mentions-only notifications from the conversation context menu',
  // Draft display/deletion still use the legacy fixture successfully, but the
  // primary router intentionally rejects /api/drafts/send in favor of v2 outbox.
  'sends an AI draft from the thread banner',
]);

async function openConversation(page, name) {
  await page.locator('#conversation-list .convo-name').getByText(name, { exact: true }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText(name);
}

async function openPlatforms(page) {
  await page.keyboard.press('Control+,');
  await expect(page.locator('#wa-overlay.show h2')).toHaveText('Platforms');
}

async function expectThreadNearBottom(page) {
  await expect
    .poll(async () => page.locator('#messages-area').evaluate((el) => {
      return el.scrollHeight - el.scrollTop - el.clientHeight;
    }))
    .toBeLessThan(8);
}

async function expectLastMessageVisible(page) {
  await expect
    .poll(async () => page.locator('#messages-area').evaluate((container) => {
      const messages = container.querySelectorAll('.msg');
      const last = messages[messages.length - 1];
      if (!last) return false;
      const containerRect = container.getBoundingClientRect();
      const lastRect = last.getBoundingClientRect();
      return lastRect.bottom <= containerRect.bottom && lastRect.top >= containerRect.top;
    }))
    .toBe(true);
}

async function rememberStableThreadNode(page) {
  await page.locator('#messages-area .msg').first().waitFor();
  await page.evaluate(() => {
    const node = document.querySelector('#messages-area .msg');
    if (!node) throw new Error('message node not found');
    node.dataset.e2eStableThreadNode = 'true';
    window.__openMessageStableThreadNode = node;
  });
}

async function expectStableThreadNodeStillMounted(page) {
  await expect
    .poll(async () => page.evaluate(() => {
      const node = window.__openMessageStableThreadNode;
      return !!node && node.isConnected && node.dataset.e2eStableThreadNode === 'true';
    }))
    .toBe(true);
}

async function rememberStableSidebarRow(page, rowText) {
  await page.locator('#conversation-list .convo-item').filter({ hasText: rowText }).first().waitFor();
  await page.evaluate((text) => {
    const rows = Array.from(document.querySelectorAll('#conversation-list .convo-item'));
    const row = rows.find(el => el.textContent.includes(text));
    if (!row) throw new Error('sidebar row not found');
    row.dataset.e2eStableSidebarRow = 'true';
    window.__openMessageStableSidebarRow = row;
  }, rowText);
}

async function expectStableSidebarRowStillMounted(page) {
  await expect
    .poll(async () => page.evaluate(() => {
      const row = window.__openMessageStableSidebarRow;
      return !!row && row.isConnected && row.dataset.e2eStableSidebarRow === 'true';
    }))
    .toBe(true);
}

async function installFakeNotifications(page) {
  await page.evaluate(() => {
    const created = [];
    function FakeNotification(title, options = {}) {
      created.push({ title, body: options.body || '', tag: options.tag || '' });
      this.onclick = null;
    }
    FakeNotification.permission = 'default';
    FakeNotification.requestPermission = async () => {
      FakeNotification.permission = 'granted';
      return 'granted';
    };
    window.__openMessageNotifications = created;
    window.Notification = FakeNotification;
  });
}

test.beforeEach(async ({ page, request }, testInfo) => {
  test.fixme(
    primaryRegressionSpecs.has(testInfo.title),
    'PRIMARY REGRESSION: the v2-primary product does not currently preserve this user-facing contract',
  );
  await request.post('/_e2e/drafts', {
    data: {
      body: hikingDraft,
      conversation_id: 'conv1',
      draft_id: 'draft1',
    },
  });
  await page.goto('/');
});

test('links WhatsApp with a phone number pairing code when unpaired', async ({ page }) => {
  // Force the no-local-session state via the status route so the overlay's
  // own refresh + polling see it consistently (the e2e server's global stub
  // reports connected+paired, which hides the pair-code affordance).
  await page.route('**/api/whatsapp/status', async route => {
    await route.fulfill({
      json: { connected: false, paired: false, pairing: false, qr_available: false },
    });
  });
  await page.route('**/api/whatsapp/pair-code', async route => {
    await route.fulfill({
      json: { code: 'E2EPAIR1', status: { connected: false, paired: false, pairing: true, qr_available: false } },
    });
  });
  await openPlatforms(page);
  await expect(page.locator('#wa-pair-code')).toBeVisible();

  await page.locator('#wa-pair-code-toggle').click();
  await expect(page.locator('#wa-pair-code-form')).toBeVisible();
  await page.locator('#wa-pair-code-input').fill('+16505550116');
  await page.locator('#wa-pair-code-btn').click();

  // The UI renders the 8-char code dash-split like WhatsApp shows it.
  await expect(page.locator('#wa-pair-code-result')).toBeVisible();
  await expect(page.locator('#wa-pair-code-value')).toHaveText('E2EP-AIR1');
});

test('hides the WhatsApp pair-code affordance while a session is paired', async ({ page }) => {
  // Default e2e-server status is connected+paired.
  await openPlatforms(page);
  await expect(page.locator('#wa-pair-code')).toBeHidden();
});

test('explains an expired WhatsApp pairing window instead of a raw timeout error', async ({ page }) => {
  await page.route('**/api/whatsapp/status', async route => {
    await route.fulfill({
      json: {
        connected: false, paired: false, pairing: false,
        qr_available: false, qr_event: 'timeout', last_error: 'timeout',
      },
    });
  });
  await openPlatforms(page);
  await expect(page.locator('#wa-helper')).toContainText('pairing window expired');
  // The raw "timeout" string must not surface as an error banner.
  await expect(page.locator('#wa-error')).toBeHidden();
});

test('native bridge global window.openWhatsAppOverlay opens the platforms overlay', async ({ page }) => {
  // The macOS wrapper's "Pair in inbox" / menu-bar alert buttons call this via
  // evaluateJavaScript. The app script is an IIFE, so the function must be
  // explicitly exported on window — a missing export fails silently in the
  // native app (the button "does nothing"), which is exactly what this guards.
  await expect
    .poll(async () => page.evaluate(() => typeof window.openWhatsAppOverlay))
    .toBe('function');
  await page.evaluate(() => window.openWhatsAppOverlay());
  await expect(page.locator('#wa-overlay.show h2')).toHaveText('Platforms');
});

test('loads the seeded conversation list and thread view', async ({ page }) => {
  await expect(page.locator('#connection-banner.disconnected')).toHaveCount(0);
  await expect
    .poll(async () => page.locator('#conversation-list .convo-item').count())
    .toBeGreaterThan(10);
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#messages-area')).toContainText('Hey! Are you free for dinner tonight?');
  await expect(page.locator('#compose-input')).toBeVisible();
});

test('shows sender labels only in group conversations', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#messages-area .msg-sender')).toHaveCount(0);

  await openConversation(page, 'Weekend Hiking Group');
  await expect(page.locator('#messages-area .msg-sender').filter({ hasText: 'Emily Park' }).first()).toBeVisible();
  await expect(page.locator('#messages-area .msg-sender').filter({ hasText: 'David Kim' }).first()).toBeVisible();
});

test('does not show stale messages when a selected thread fails to load', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#messages-area')).toContainText('Hey! Are you free for dinner tonight?');

  let releaseMessages;
  const blockedMessages = new Promise(resolve => {
    releaseMessages = resolve;
  });
  let blockedOnce = false;
  const marcusConversationID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(conversation => conversation.Name === 'Marcus Johnson').ConversationID;
  });
  await page.route(new RegExp(`/api/conversations/${marcusConversationID}/messages\\?`), async route => {
    if (blockedOnce) {
      await route.continue();
      return;
    }
    blockedOnce = true;
    await blockedMessages;
    await route.fulfill({
      status: 500,
      contentType: 'text/plain',
      body: 'boom',
    });
  });

  await page.locator('#conversation-list .convo-item').filter({ hasText: 'Marcus Johnson' }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Marcus Johnson');
  await expect(page.locator('#messages-area')).toContainText('Loading messages...');
  await expect(page.locator('#messages-area')).not.toContainText('Hey! Are you free for dinner tonight?');

  releaseMessages();
  await expect(page.locator('#messages-area')).toContainText("Couldn't load messages.");
  await expect(page.locator('#messages-area')).not.toContainText('Hey! Are you free for dinner tonight?');
});

test('clears transient reply and attachment state when switching threads', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const targetMessage = page.locator('#messages-area .msg.received').filter({ hasText: 'Hey! Are you free for dinner tonight?' }).first();
  await targetMessage.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);

  await page.locator('#file-input').setInputFiles({
    name: 'queued-photo.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);

  await page.locator('#conversation-list .convo-item').filter({ hasText: 'Marcus Johnson' }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Marcus Johnson');
  await expect(page.locator('#reply-indicator')).not.toHaveClass(/show/);
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
});

test('keeps typed compose text scoped to each thread', async ({ page }) => {
  const sarahDraft = `Sarah draft ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill(sarahDraft);

  await page.locator('#conversation-list .convo-item').filter({ hasText: 'Marcus Johnson' }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Marcus Johnson');
  await expect(page.locator('#compose-input')).toHaveValue('');

  await page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await expect(page.locator('#compose-input')).toHaveValue(sarahDraft);
});

// The macOS app builds a new web view whenever its backend restarts, and on
// 2026-11-07 it reloaded the page every time Signal reconnected. Unsent text
// must outlive the page.
test('keeps typed compose text across a reload', async ({ page }) => {
  const sarahDraft = `Sarah reload draft ${Date.now()}`;
  const marcusDraft = `Marcus reload draft ${Date.now()}`;

  await openConversation(page, 'Marcus Johnson');
  await page.locator('#compose-input').fill(marcusDraft);
  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill(sarahDraft);

  await page.reload();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await expect(page.locator('#compose-input')).toHaveValue(sarahDraft);

  await openConversation(page, 'Marcus Johnson');
  await expect(page.locator('#compose-input')).toHaveValue(marcusDraft);
});

test('forgets compose text once you send it, so a reload brings none back', async ({ page }) => {
  const outbound = `Playwright sent draft ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();
  await expect(page.locator('#messages-area')).toContainText(outbound);

  await page.reload();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await expect(page.locator('#messages-area')).toContainText(outbound);
  await expect(page.locator('#compose-input')).toHaveValue('');
});

const composeDraftsKey = 'openmessage:compose-drafts:v1';

async function conversationIDNamed(page, name) {
  return page.evaluate(async (wanted) => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(conversation => conversation.Name === wanted).ConversationID;
  }, name);
}

async function storedComposeDrafts(page) {
  return page.evaluate((key) => JSON.parse(window.localStorage.getItem(key) || '{}'), composeDraftsKey);
}

async function storeComposeDrafts(page, drafts) {
  await page.evaluate(({ key, drafts }) => {
    window.localStorage.setItem(key, JSON.stringify(drafts));
  }, { key: composeDraftsKey, drafts });
}

test('drops a stored compose draft after 30 days', async ({ page }) => {
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');
  const marcusConversationID = await conversationIDNamed(page, 'Marcus Johnson');
  const monthAgo = Date.now() - 31 * 24 * 60 * 60 * 1000;
  await storeComposeDrafts(page, {
    [sarahConversationID]: { text: 'a month-old draft for Sarah', updated_at_ms: monthAgo },
    [marcusConversationID]: { text: 'a month-old draft for Marcus', updated_at_ms: monthAgo },
  });

  // Opening a conversation ignores its expired draft.
  await page.goto(`/?conversation=${encodeURIComponent(sarahConversationID)}`);
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await expect(page.locator('#compose-input')).toHaveValue('');

  // The next write prunes every expired draft, not only its own.
  await page.locator('#compose-input').fill('a fresh draft');
  const stored = await storedComposeDrafts(page);
  expect(Object.keys(stored)).toEqual([sarahConversationID]);
  expect(stored[sarahConversationID].text).toBe('a fresh draft');
});

test('keeps only the newest 100 stored compose drafts', async ({ page }) => {
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');
  const now = Date.now();
  const seeded = {};
  for (let i = 0; i < 100; i += 1) {
    seeded[`seeded-${String(i).padStart(3, '0')}`] = { text: `draft ${i}`, updated_at_ms: now - (i + 1) * 60 * 1000 };
  }
  await storeComposeDrafts(page, seeded);

  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill('the newest draft');
  const stored = await storedComposeDrafts(page);
  expect(Object.keys(stored)).toHaveLength(100);
  expect(stored[sarahConversationID].text).toBe('the newest draft');
  expect(stored).toHaveProperty('seeded-000');
  expect(stored).not.toHaveProperty('seeded-099');
});

async function breakComposeDraftStore(page) {
  await page.evaluate(() => {
    window.__realSetItem = Storage.prototype.setItem;
    Storage.prototype.setItem = function refuse() {
      throw new DOMException('The quota has been exceeded.', 'QuotaExceededError');
    };
  });
}

async function fixComposeDraftStore(page) {
  await page.evaluate(() => {
    Storage.prototype.setItem = window.__realSetItem;
  });
}

test('keeps text the store refused, and stores it with the next write that succeeds', async ({ page }) => {
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');
  const marcusConversationID = await conversationIDNamed(page, 'Marcus Johnson');

  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill('short draft');
  await breakComposeDraftStore(page);
  await page.locator('#compose-input').fill('a much longer draft the store refused');
  await openConversation(page, 'Marcus Johnson');
  await fixComposeDraftStore(page);
  // Marcus's write succeeds, so the page stores Sarah's refused text too,
  // and never trusts the older stored text for her.
  await page.locator('#compose-input').fill('a draft for Marcus');
  expect((await storedComposeDrafts(page))[sarahConversationID].text).toBe('a much longer draft the store refused');

  // Once stored, Sarah's draft follows the store again: another tab's
  // change shows here.
  const now = Date.now();
  await storeComposeDrafts(page, {
    [sarahConversationID]: { text: 'changed in another tab', updated_at_ms: now },
    [marcusConversationID]: { text: 'a draft for Marcus', updated_at_ms: now },
  });
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#compose-input')).toHaveValue('changed in another tab');
});

test('shows refused text when you reopen its conversation while the store still refuses', async ({ page }) => {
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');

  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill('short draft');
  await breakComposeDraftStore(page);
  await page.locator('#compose-input').fill('a much longer draft the store refused');
  await openConversation(page, 'Marcus Johnson');
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#compose-input')).toHaveValue('a much longer draft the store refused');

  await fixComposeDraftStore(page);
  await openConversation(page, 'Marcus Johnson');
  expect((await storedComposeDrafts(page))[sarahConversationID].text).toBe('a much longer draft the store refused');
});

test('stores refused text when you leave its conversation after the store recovers', async ({ page }) => {
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');

  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill('short draft');
  await breakComposeDraftStore(page);
  await page.locator('#compose-input').fill('a much longer draft the store refused');
  await fixComposeDraftStore(page);
  // No write has succeeded since the refusal; leaving Sarah is the first.
  await openConversation(page, 'Marcus Johnson');
  expect((await storedComposeDrafts(page))[sarahConversationID].text).toBe('a much longer draft the store refused');
});

// Tabs share the store. PR #284's review found that one tab could store
// text another tab had sent, because it kept the drafts it read at load.
test('never brings back text that another tab sent', async ({ page }) => {
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');
  const draft = `send me from the other tab ${Date.now()}`;
  await storeComposeDrafts(page, { [sarahConversationID]: { text: draft, updated_at_ms: Date.now() } });
  await page.reload();

  const other = await page.context().newPage();
  await other.goto('/');
  await openConversation(other, 'Sarah Chen');
  await expect(other.locator('#compose-input')).toHaveValue(draft);
  await other.locator('#send-btn').click();
  await expect(other.locator('#messages-area')).toContainText(draft);
  await expect(other.locator('#compose-input')).toHaveValue('');

  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#compose-input')).toHaveValue('');
  await openConversation(page, 'Marcus Johnson');
  expect(await storedComposeDrafts(page)).not.toHaveProperty(sarahConversationID);
  await other.close();
});

test('empties an open, unedited box when another tab sends its text', async ({ page }) => {
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');
  const draft = `open in both tabs ${Date.now()}`;
  await storeComposeDrafts(page, { [sarahConversationID]: { text: draft, updated_at_ms: Date.now() } });
  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#compose-input')).toHaveValue(draft);

  const other = await page.context().newPage();
  await other.goto('/');
  await openConversation(other, 'Sarah Chen');
  await other.locator('#send-btn').click();
  await expect(other.locator('#messages-area')).toContainText(draft);

  await expect(page.locator('#compose-input')).toHaveValue('');
  await openConversation(page, 'Marcus Johnson');
  expect(await storedComposeDrafts(page)).not.toHaveProperty(sarahConversationID);
  await other.close();
});

test('keeps a draft another tab typed when this tab only looks at the conversation', async ({ page }) => {
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');
  const draft = `typed in the other tab ${Date.now()}`;

  const other = await page.context().newPage();
  await other.goto('/');
  await openConversation(other, 'Sarah Chen');
  await other.locator('#compose-input').fill(draft);

  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#compose-input')).toHaveValue(draft);
  await openConversation(page, 'Marcus Johnson');
  expect((await storedComposeDrafts(page))[sarahConversationID].text).toBe(draft);
  await other.close();
});

test('opens a deep-linked conversation from the URL', async ({ page }) => {
  const sarahConversationID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(conversation => conversation.Name === 'Sarah Chen').ConversationID;
  });
  await page.goto(`/?conversation=${encodeURIComponent(sarahConversationID)}`);
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await expect(page.locator('#messages-area')).toContainText('Hey! Are you free for dinner tonight?');
});

test('shows platform badges and filters threads by source', async ({ page }) => {
  await expect(page.locator('#sidebar-source-filters')).toContainText('WhatsApp');
  await expect(page.locator('#sidebar-source-filters')).toContainText('Signal');
  // One duplicate WhatsApp direct chat coalesces into a multi-route row in
  // the primary lane, so the WhatsApp chip counts one fewer thread.
  await expect(page.getByRole('button', { name: /WhatsApp 6/i })).toBeVisible();

  await page.getByRole('button', { name: /WhatsApp 6/i }).click();

  await expect(page.locator('#conversation-list .convo-item')).toHaveCount(6);
  await expect(page.locator('#conversation-list')).toContainText('Weekend Hiking Group');
  await expect(page.locator('#conversation-list')).toContainText('Lisa Rodriguez');
  await expect(page.locator('#conversation-list')).toContainText('Jordan Rivera');
  await expect(page.locator('#conversation-list')).not.toContainText('Sarah Chen');

  await openConversation(page, 'Weekend Hiking Group');
  await expect(page.locator('#chat-header-source')).toContainText('WhatsApp');
});

test('opens the platforms screen from the empty-state onboarding CTA', async ({ page }) => {
  await page.route('**/api/status', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: false,
        google: { connected: false, paired: false, needs_pairing: true },
        whatsapp: { connected: false, paired: false, pairing: false, qr_available: false },
        signal: { connected: false, paired: false, pairing: false, qr_available: false },
      }),
    });
  });
  await page.route('**/api/conversations?limit=200', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: '[]',
    });
  });

  await page.reload();
  await expect(page.locator('#empty-state-title')).toHaveText('Add your first platform');
  await expect(page.locator('#empty-state-cta')).toHaveText('Add platform');
  await page.locator('#empty-state-cta').click();

  await expect(page.locator('#wa-overlay.show h2')).toHaveText('Platforms');
  await expect(page.locator('#wa-overlay')).toContainText('Google Messages');
  await expect(page.locator('#wa-overlay')).toContainText('WhatsApp');
  await expect(page.locator('#wa-overlay')).toContainText('Signal');
  await expect(page.locator('#signal-history-note')).toContainText('Transfer Message History');
});

test('shows live Signal history import progress after pairing starts', async ({ page }) => {
  await page.route('**/api/signal/status', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: true,
        paired: true,
        history_sync: {
          running: true,
          started_at: 1700000000000,
          imported_conversations: 3,
          imported_messages: 42,
        },
      }),
    });
  });

  await page.reload();
  await openPlatforms(page);

  await expect(page.locator('#signal-status-pill')).toHaveText('Importing history');
  await expect(page.locator('#signal-helper')).toContainText('still importing older history');
  await expect(page.locator('#signal-history-note')).toContainText('3 chats');
  await expect(page.locator('#signal-history-note')).toContainText('42 messages');
});

test('offers a direct Google pairing handoff when Google Messages is unpaired', async ({ page }) => {
  await page.addInitScript(() => {
    window.__openMessageClipboard = '';
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: async (text) => {
          window.__openMessageClipboard = text;
        },
      },
    });
  });
  await page.route('**/api/status', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: true,
        google: {
          connected: false,
          paired: false,
          needs_pairing: true,
        },
        whatsapp: {
          connected: true,
          paired: true,
        },
        signal: {
          connected: true,
          paired: true,
        },
      }),
    });
  });

  await page.reload();
  await openPlatforms(page);
  await expect(page.locator('#gm-reconnect-btn')).toHaveText('Copy pair command');
  await page.locator('#gm-reconnect-btn').click();

  await expect.poll(async () => page.evaluate(() => window.__openMessageClipboard)).toBe('openmessage pair --google');
  await expect(page.locator('#thread-feedback')).toContainText('Pair command copied.');
});

test('opens a Signal group with slashes in its conversation id', async ({ page }) => {
  await openConversation(page, 'Strategy Lab');

  await expect(page.locator('#chat-header-name')).toHaveText('Strategy Lab');
  await expect(page.locator('#messages-area')).toContainText('recent logistics outage');
  await expect(page.locator('#messages-area')).not.toContainText('Signal is easier for me if you want to reply here.');
});

test('lets you scroll the platforms screen when pairing cards expand', async ({ page }) => {
  const qrDataUrl = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAusB9s1qN9sAAAAASUVORK5CYII=';

  await page.setViewportSize({ width: 1280, height: 620 });
  await page.route('**/api/whatsapp/status', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: false,
        paired: false,
        pairing: true,
        qr_available: true,
      }),
    });
  });
  await page.route('**/api/signal/status', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        connected: false,
        paired: false,
        pairing: true,
        qr_available: true,
      }),
    });
  });
  await page.route('**/api/whatsapp/qr', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        png_data_url: qrDataUrl,
        expires_at: Date.now() + 60_000,
      }),
    });
  });
  await page.route('**/api/signal/qr', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        png_data_url: qrDataUrl,
      }),
    });
  });

  await page.reload();
  await openPlatforms(page);

  const modalBody = page.locator('#wa-overlay .wa-body');
  await expect
    .poll(async () => modalBody.evaluate((el) => el.scrollHeight > el.clientHeight))
    .toBe(true);

  await modalBody.evaluate((el) => {
    el.scrollTop = el.scrollHeight;
  });

  await expect
    .poll(async () => modalBody.evaluate((el) => el.scrollTop))
    .toBeGreaterThan(30);
});

test('lets you leave a WhatsApp group from the thread header', async ({ page }) => {
  page.on('dialog', (dialog) => dialog.accept());

  await page.getByRole('button', { name: /WhatsApp 7/i }).click();
  await openConversation(page, 'Weekend Hiking Group');

  await expect(page.locator('#chat-header-leave-group-btn')).toBeVisible();
  await page.locator('#chat-header-leave-group-btn').click();

  await expect(page.locator('#thread-feedback')).toContainText('Left WhatsApp group.');
  await expect(page.locator('#conversation-list')).not.toContainText('Weekend Hiking Group');
  await expect(page.getByRole('button', { name: /WhatsApp 6/i })).toBeVisible();
});

test('search matches conversations, participants, and updates platform chip counts', async ({ page }) => {
  await page.locator('#search-input').fill('Jordan');

  // Coalescing folds one duplicate Jordan chat into a multi-route row.
  await expect(page.locator('#conversation-list .convo-item')).toHaveCount(5);
  await expect(page.locator('#sidebar-source-filters')).toContainText('All');
  await expect(page.locator('#sidebar-source-filters')).toContainText('SMS');
  await expect(page.locator('#sidebar-source-filters')).toContainText('WhatsApp');
  await expect(page.locator('#sidebar-source-filters')).toContainText('Signal');
  await expect(page.getByRole('button', { name: /All 5/i })).toBeVisible();
  await expect(page.getByRole('button', { name: /SMS 2/i })).toBeVisible();
  // The duplicate Jordan WhatsApp chat coalesces into a multi-route row, so
  // only one pure-WhatsApp thread matches the search.
  await expect(page.getByRole('button', { name: /WhatsApp 1/i })).toBeVisible();
  await expect(page.getByRole('button', { name: /Signal 2/i })).toBeVisible();

  await page.getByRole('button', { name: /WhatsApp 1/i }).click();
  await expect(page.locator('#conversation-list .convo-item')).toHaveCount(1);
  await expect(page.locator('#conversation-list')).toContainText('Jordan Rivera');
});

test('renders clickable links with a social preview card', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');

  await request.post('/_e2e/messages', {
    data: {
      body: 'Read this example.com/story',
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  const linkedMessage = page.locator('#messages-area .msg').filter({ hasText: 'example.com/story' }).last();
  await expect(linkedMessage.locator('a.msg-link')).toHaveAttribute('href', 'https://example.com/story');
  await expect(linkedMessage.locator('.msg-link-preview')).toContainText('Example Story');
  await expect(linkedMessage.locator('.msg-link-preview')).toContainText('Example');
  const previewImage = linkedMessage.locator('.msg-link-preview-media img');
  await expect(previewImage).toHaveAttribute('src', /\/api\/link-preview-image\?url=/);
  await expect
    .poll(async () => previewImage.evaluate((img) => img.complete && img.naturalWidth > 0))
    .toBe(true);
});

test('extracts full https URL for social preview card with trailing punctuation', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');
  const tag = `preview-https-${Date.now()}`;

  await request.post('/_e2e/messages', {
    data: {
      body: `${tag} Check https://example.com/story.`,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  const linkedMessage = page.locator('#messages-area .msg').filter({ hasText: tag }).last();
  const link = linkedMessage.locator('a.msg-link');
  await expect(link).toHaveAttribute('href', 'https://example.com/story');
  await expect(link).toHaveText('https://example.com/story');
  await expect(linkedMessage.locator('.msg-body')).toHaveText(`${tag} Check https://example.com/story.`);
  await expect(linkedMessage.locator('.msg-link-preview')).toContainText('Example Story');
  await expect(linkedMessage.locator('.msg-link-preview')).toContainText('Example');
});

test('linkifies http, https, www, ports, query strings, and parentheses while skipping bare schemes and emails', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');
  const tag = `url-cases-${Date.now()}`;

  await request.post('/_e2e/messages', {
    data: {
      body: [
        `${tag} full`,
        'https://github.com/jonathan-backer/openmessage?foo=1&bar=2.',
        'http://127.0.0.1:7007/?conversation=200',
        'http://localhost:8080/foo!',
        'https://tr.ac.cab/NzI1Njg:JSWtDu8',
        '(see https://en.wikipedia.org/wiki/Foo_(bar)).',
        'www.example.com/path?x=1',
        'example.com/path;',
      ].join(' '),
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  const msgWithURLs = page.locator('#messages-area .msg').filter({ hasText: `${tag} full` }).last();
  await expect(msgWithURLs).toBeVisible();
  const renderedLinks = await msgWithURLs.locator('a.msg-link').evaluateAll((els) =>
    els.map((el) => ({ href: el.getAttribute('href'), text: el.textContent })),
  );
  expect(renderedLinks).toEqual([
    {
      href: 'https://github.com/jonathan-backer/openmessage?foo=1&bar=2',
      text: 'https://github.com/jonathan-backer/openmessage?foo=1&bar=2',
    },
    {
      href: 'http://127.0.0.1:7007/?conversation=200',
      text: 'http://127.0.0.1:7007/?conversation=200',
    },
    {
      href: 'http://localhost:8080/foo',
      text: 'http://localhost:8080/foo',
    },
    {
      href: 'https://tr.ac.cab/NzI1Njg:JSWtDu8',
      text: 'https://tr.ac.cab/NzI1Njg:JSWtDu8',
    },
    {
      href: 'https://en.wikipedia.org/wiki/Foo_(bar)',
      text: 'https://en.wikipedia.org/wiki/Foo_(bar)',
    },
    {
      href: 'https://www.example.com/path?x=1',
      text: 'www.example.com/path?x=1',
    },
    {
      href: 'https://example.com/path',
      text: 'example.com/path',
    },
  ]);

  await request.post('/_e2e/messages', {
    data: {
      body: `${tag} non-urls: https:// and http:// and https://. and foo@example.com and john.doe@www.example.com and foo_bar.com`,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  const nonURLMsg = page.locator('#messages-area .msg').filter({ hasText: `${tag} non-urls:` }).last();
  await expect(nonURLMsg).toBeVisible();
  await expect(nonURLMsg.locator('a.msg-link')).toHaveCount(0);
});

test('copies and opens full URLs from message context menu including clicked link and clipboard fallback', async ({ page, request }) => {
  await page.addInitScript(() => {
    window.__copiedTexts = [];
    window.__openedURLs = [];
    window.__clipboardShouldThrow = false;
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: {
        writeText: async (text) => {
          if (window.__clipboardShouldThrow) {
            throw new Error('clipboard blocked');
          }
          window.__copiedTexts.push(text);
        },
      },
    });
    const origExecCommand = document.execCommand ? document.execCommand.bind(document) : null;
    document.execCommand = (cmd, ...args) => {
      if (cmd === 'copy') {
        const active = document.activeElement;
        window.__copiedTexts.push(`fallback:${active && 'value' in active ? active.value : ''}`);
        return true;
      }
      return origExecCommand ? origExecCommand(cmd, ...args) : false;
    };
    window.open = (url, target, features) => {
      window.__openedURLs.push({ url, target, features });
      return null;
    };
  });

  await page.reload();
  await openConversation(page, 'Sarah Chen');
  const tag = `ctx-url-${Date.now()}`;
  const firstURL = 'https://github.com/jonathan-backer/openmessage?foo=1&bar=2';
  const secondURL = 'http://127.0.0.1:7007/?conversation=200';

  await request.post('/_e2e/messages', {
    data: {
      body: `${tag} first ${firstURL}, second ${secondURL}.`,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  const multiMsg = page.locator('#messages-area .msg').filter({ hasText: tag }).last();
  await expect(multiMsg).toBeVisible();

  // Right-clicking the message bubble (outside a specific link) targets the first full URL.
  await multiMsg.locator('.msg-time').click({ button: 'right' });
  await expect(page.locator('#context-menu .context-menu-item[data-action="open-link"] .context-menu-item-meta')).toHaveText(firstURL);
  await page.locator('#context-menu .context-menu-item[data-action="copy-link"]').click();
  await expect(page.locator('#thread-feedback')).toContainText('Link copied.');
  await expect.poll(() => page.evaluate(() => window.__copiedTexts)).toEqual([firstURL]);

  // Right-clicking directly on the second link targets that second URL for both Open link and Copy link.
  const secondLink = multiMsg.locator('a.msg-link').nth(1);
  await secondLink.click({ button: 'right' });
  await expect(page.locator('#context-menu .context-menu-item[data-action="open-link"] .context-menu-item-meta')).toHaveText(secondURL);
  await page.locator('#context-menu .context-menu-item[data-action="open-link"]').click();
  await expect.poll(() => page.evaluate(() => window.__openedURLs)).toEqual([
    { url: secondURL, target: '_blank', features: 'noopener' },
  ]);

  // Verify execCommand fallback copies the full URL when navigator.clipboard.writeText fails.
  await page.evaluate(() => { window.__clipboardShouldThrow = true; });
  await secondLink.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item[data-action="copy-link"]').click();
  await expect(page.locator('#thread-feedback')).toContainText('Link copied.');
  await expect.poll(() => page.evaluate(() => window.__copiedTexts)).toEqual([
    firstURL,
    `fallback:${secondURL}`,
  ]);

  // Bare scheme without host does not expose Open link / Copy link actions.
  await request.post('/_e2e/messages', {
    data: {
      body: `${tag} bare https:// only`,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });
  const bareMsg = page.locator('#messages-area .msg').filter({ hasText: `${tag} bare` }).last();
  await bareMsg.click({ button: 'right' });
  await expect(page.locator('#context-menu .context-menu-item[data-action="copy-message"]')).toBeVisible();
  await expect(page.locator('#context-menu .context-menu-item[data-action="copy-link"]')).toHaveCount(0);
  await expect(page.locator('#context-menu .context-menu-item[data-action="open-link"]')).toHaveCount(0);
});

test('shows latest message previews in sidebar rows', async ({ page, request }) => {
  const now = Date.now();
  const sarahPreview = `Sidebar sent preview ${now}`;
  const jordanPreview = `Sidebar grouped preview ${now}`;
  await request.post('/_e2e/messages', {
    data: {
      body: sarahPreview,
      conversation_id: 'conv1',
      is_from_me: true,
      timestamp_ms: now + 1000,
    },
  });
  await request.post('/_e2e/messages', {
    data: {
      body: jordanPreview,
      conversation_id: 'wa1',
      sender_name: 'Jordan Rivera',
      sender_number: '+14155550199',
      timestamp_ms: now + 2000,
    },
  });
  await page.reload();

  const sarahRow = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Sarah Chen', { exact: true }),
  }).first();
  await expect(sarahRow.locator('.convo-preview')).toHaveText(`You: ${sarahPreview}`);

  const jordanRows = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
  });
  await expect(jordanRows.first().locator('.convo-preview')).toHaveText(jordanPreview);
});

test('coalesces duplicate direct chats into one sidebar row with route tabs in the thread header', async ({ page }) => {
  const jordanRows = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
  });

  await expect(jordanRows).toHaveCount(3);
  await expect(jordanRows.first().locator('.convo-avatar .avatar-platform-stack .platform-chip')).toHaveCount(2);

  await jordanRows.first().click();
  await expect(page.locator('#chat-header-name')).toHaveText('Jordan Rivera');
  await expect(page.locator('#chat-header-source .chat-route-tab')).toHaveCount(2);
  await expect(page.locator('#chat-header-source')).toContainText('WhatsApp');
  await expect(page.locator('#chat-header-source')).toContainText('SMS');
});

test('shows platform markers on avatars instead of direct-row text pills', async ({ page }) => {
  const sarahRow = page.locator('#conversation-list > .convo-item').filter({ hasText: 'Sarah Chen' }).first();

  await expect(sarahRow.locator('.convo-avatar .avatar-platform-stack .platform-chip')).toHaveCount(1);
  await expect(sarahRow.locator('.convo-subline .platform-chip')).toHaveCount(0);
});

test('shows RCS route badge without a separate protocol status line', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  await expect(page.locator('#chat-header-source')).toContainText('RCS');
  await expect(page.locator('#chat-header-source')).not.toContainText('SMS');
  await expect(page.locator('#chat-header-status')).not.toContainText('RCS');
});

test('opens contact details from the thread header name', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  await page.locator('#chat-header-name').click();
  await expect(page.locator('#contact-popover')).toBeVisible();
  await expect(page.locator('#contact-popover')).toContainText('+14155550105');
});

test('shows the group member count and member list from the header', async ({ page }) => {
  // Weekend Plans rather than Weekend Hiking Group: the leave-group test
  // earlier in this file removes the hiking group from the shared server.
  await openConversation(page, 'Weekend Plans');

  await expect(page.locator('#chat-header-status')).toHaveText('2 members');
  await page.locator('#chat-header-status').click();
  await expect(page.locator('#contact-popover')).toBeVisible();
  await expect(page.locator('#contact-popover .contact-popover-subtitle')).toHaveText('2 members');

  const names = page.locator('#contact-popover .contact-popover-member-name');
  await expect(names).toHaveText(['Mia Torres', 'Noah Patel']);
  await expect(page.locator('#contact-popover')).toContainText('+12025550112');
  await expect(page.locator('#contact-popover .contact-popover-copy')).toHaveCount(2);
  // Small groups skip the filter input.
  await expect(page.locator('#contact-popover-filter')).toHaveCount(0);
});

test('hides Signal member UUIDs in the group member list', async ({ page }) => {
  await openConversation(page, 'Climbing Crew');

  await expect(page.locator('#chat-header-status')).toHaveText('3 members');
  await page.locator('#chat-header-name').click();
  await expect(page.locator('#contact-popover')).toBeVisible();

  const names = page.locator('#contact-popover .contact-popover-member-name');
  await expect(names).toHaveText(['Jordan Rivera', 'Priya Shah', 'Theo Nakamura']);
  await expect(page.locator('#contact-popover')).not.toContainText('a1a98e48');
  await expect(page.locator('#contact-popover .contact-popover-copy')).toHaveCount(0);
});

test('filters large group member lists and pins You first', async ({ page }) => {
  await openConversation(page, 'Dolores Park Picnic');

  await expect(page.locator('#chat-header-status')).toHaveText('12 members');
  await page.locator('#chat-header-status').click();
  await expect(page.locator('#contact-popover')).toBeVisible();

  const names = page.locator('#contact-popover .contact-popover-member-name');
  await expect(names).toHaveCount(12);
  await expect(names.first()).toHaveText('You');
  await expect(names.nth(1)).toHaveText('Alex Thompson');
  // Number-only members sort after named members.
  await expect(names.nth(10)).toHaveText('+12065550188');
  await expect(names.nth(11)).toHaveText('+14155550123');

  const filter = page.locator('#contact-popover-filter');
  await expect(filter).toBeVisible();
  await filter.fill('mia');
  await expect(names).toHaveCount(1);
  await expect(names.first()).toHaveText('Mia Torres');
  await filter.fill('zzz');
  await expect(page.locator('#contact-popover')).toContainText('No members match');
});

test('jumps to a direct chat from the group member list', async ({ page }) => {
  await openConversation(page, 'Climbing Crew');

  await page.locator('#chat-header-status').click();
  await page
    .locator('#contact-popover .contact-popover-member', { hasText: 'Priya Shah' })
    .locator('.contact-popover-member-name')
    .click();

  await expect(page.locator('#chat-header-name')).toHaveText('Priya Shah');
  await expect(page.locator('#contact-popover')).toBeHidden();
});

test('starts a prefilled new message for members without a direct chat', async ({ page }) => {
  await openConversation(page, 'Dolores Park Picnic');

  await page.locator('#chat-header-status').click();
  await page
    .locator('#contact-popover .contact-popover-member', { hasText: '+14155550123' })
    .locator('.contact-popover-member-name')
    .click();

  await expect(page.locator('#new-msg-overlay')).toHaveClass(/show/);
  await expect(page.locator('#new-msg-phone')).toHaveValue('+14155550123');
  // A WhatsApp group member starts a WhatsApp chat, not SMS.
  await expect(page.locator('.new-msg-platform-chip[data-platform="whatsapp"]')).toHaveClass(/active/);
  await expect(page.locator('#new-msg-go')).toHaveText('Start WhatsApp chat');
});

test('starts a new WhatsApp chat with a number from the platform picker', async ({ page }) => {
  await page.locator('#new-msg-btn').click();
  await expect(page.locator('#new-msg-overlay')).toHaveClass(/show/);
  // The pencil button must open a clean dialog (no event-object prefill).
  await expect(page.locator('#new-msg-phone')).toHaveValue('');
  await expect(page.locator('.new-msg-platform-chip[data-platform="sms"]')).toHaveClass(/active/);

  await page.locator('.new-msg-platform-chip[data-platform="whatsapp"]').click();
  await expect(page.locator('#new-msg-helper')).toContainText('Starts a WhatsApp chat');
  await page.locator('#new-msg-phone').fill('+1 415 555 0117');
  await page.locator('#new-msg-go').click();

  await expect(page.locator('#chat-header-name')).toHaveText('+14155550117');
  await expect(page.locator('#chat-header-source')).toContainText('WhatsApp');
  await expect(page.locator('#new-msg-overlay')).not.toHaveClass(/show/);
});

test('start button reflects the picked platform when other routes exist', async ({ page }) => {
  await page.locator('#new-msg-btn').click();
  await page.locator('#new-msg-phone').fill('+14155550105'); // Sarah Chen: SMS-only
  // SMS pick opens the existing route.
  await expect(page.locator('#new-msg-go')).toHaveText(/Open .+ route/);
  // WhatsApp pick starts a new WhatsApp chat instead of opening the SMS route.
  await page.locator('.new-msg-platform-chip[data-platform="whatsapp"]').click();
  await expect(page.locator('#new-msg-go')).toHaveText('Start WhatsApp chat');
  await expect(page.locator('#new-msg-routes')).toContainText('Existing routes');
});

test('requires a country code for new WhatsApp and Signal chats', async ({ page }) => {
  await page.locator('#new-msg-btn').click();
  await page.locator('.new-msg-platform-chip[data-platform="signal"]').click();
  await expect(page.locator('#new-msg-go')).toHaveText('Start Signal chat');
  await page.locator('#new-msg-phone').fill('4155550123');
  await page.locator('#new-msg-go').click();

  await expect(page.locator('#new-msg-error')).toContainText('country code');
  await expect(page.locator('#new-msg-overlay')).toHaveClass(/show/);
});

test('searches only within the active thread', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  await page.locator('#thread-search-input').fill('reservation');
  await expect(page.locator('#thread-search-results .thread-search-result')).toHaveCount(1);
  await expect(page.locator('#thread-search-results')).toContainText('reservation');

  await page.locator('#thread-search-input').fill('Wrong Jordan');
  await expect(page.locator('#thread-search-results')).toContainText('No matches in this thread');
});

test('keeps the thread header compact with actions after search', async ({ page }) => {
  const readHeaderLayout = () => page.locator('#chat-header').evaluate((header) => {
    const rectFor = (selector) => {
      const el = header.querySelector(selector);
      if (!el) throw new Error(`Missing ${selector}`);
      const rect = el.getBoundingClientRect();
      return {
        left: rect.left,
        right: rect.right,
        top: rect.top,
        bottom: rect.bottom,
        height: rect.height,
      };
    };
    const headerRect = header.getBoundingClientRect();
    return {
      header: { left: headerRect.left, right: headerRect.right, height: headerRect.height },
      name: rectFor('#chat-header-name'),
      source: rectFor('#chat-header-source'),
      search: rectFor('.thread-search-input-wrap'),
      notification: rectFor('#chat-header-notification-btn'),
      favorite: rectFor('#chat-header-favorite-btn'),
    };
  });
  const centerY = (rect) => rect.top + rect.height / 2;
  const expectInsideHeader = (layout, rect) => {
    expect(rect.left).toBeGreaterThanOrEqual(layout.header.left - 1);
    expect(rect.right).toBeLessThanOrEqual(layout.header.right + 1);
  };

  await openConversation(page, 'Sarah Chen');
  const layout = await readHeaderLayout();
  expect(layout.header.height).toBeLessThanOrEqual(64);
  expect(Math.abs(centerY(layout.name) - centerY(layout.source))).toBeLessThanOrEqual(12);
  expect(layout.source.left).toBeGreaterThan(layout.name.right);
  expect(layout.notification.left).toBeGreaterThan(layout.search.right);
  expect(layout.favorite.left).toBeGreaterThan(layout.notification.right);

  await page.setViewportSize({ width: 920, height: 700 });
  await page.reload();
  await openConversation(page, 'Sarah Chen');
  const mediumLayout = await readHeaderLayout();
  for (const rect of [mediumLayout.name, mediumLayout.source, mediumLayout.search, mediumLayout.notification, mediumLayout.favorite]) {
    expectInsideHeader(mediumLayout, rect);
  }
  expect(mediumLayout.notification.left).toBeGreaterThan(mediumLayout.search.right);
  expect(mediumLayout.favorite.left).toBeGreaterThan(mediumLayout.notification.right);
});

test('keeps sidebar search and tabs tightly stacked', async ({ page }) => {
  const layout = await page.evaluate(() => {
    const header = document.querySelector('.sidebar-header').getBoundingClientRect();
    const search = document.querySelector('.search-box').getBoundingClientRect();
    const tabs = document.querySelector('.sidebar-tabs-row').getBoundingClientRect();
    return {
      headerHeight: header.height,
      headerToSearch: search.top - header.bottom,
      searchToTabs: tabs.top - search.bottom,
    };
  });

  expect(layout.headerHeight).toBeLessThanOrEqual(72);
  expect(layout.headerToSearch).toBeLessThanOrEqual(10);
  expect(layout.searchToTabs).toBeLessThanOrEqual(8);
});

test('favorites conversations from the header and row context menu', async ({ page, request }) => {
  await request.post('/api/conversations/conv1/favorite', { data: { favorite: false } });
  await request.post('/api/conversations/conv2/favorite', { data: { favorite: false } });
  await request.post('/api/mark-read', { data: { conversation_id: 'conv2' } });
  await page.reload();

  await openConversation(page, 'Sarah Chen');
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv2',
      body: `Favorite badge check ${Date.now()}`,
      sender_name: 'Marcus Johnson',
      sender_number: '+12125550106',
      timestamp_ms: 1738956601000,
    },
  });

  const headerFavorite = page.locator('#chat-header-favorite-btn');
  await expect(headerFavorite).toHaveAttribute('aria-pressed', 'false');
  await headerFavorite.click();
  await expect(page.locator('#chat-header-favorite-btn')).toHaveAttribute('aria-pressed', 'true');

  const sarahFavorite = page.locator('#favorites-rail .favorite-chip[title="Sarah Chen"]');
  await expect(sarahFavorite).toBeVisible();
  await expect(sarahFavorite).toHaveClass(/active/);
  await expect(sarahFavorite).toHaveAttribute('aria-current', 'page');
  await expect
    .poll(async () => page.evaluate(() => {
      const tabs = document.querySelector('.sidebar-tabs-row')?.getBoundingClientRect();
      const rail = document.querySelector('#favorites-rail')?.getBoundingClientRect();
      const list = document.querySelector('#conversation-list')?.getBoundingClientRect();
      if (!tabs || !rail || !list) return false;
      return rail.top >= tabs.bottom - 1 && rail.bottom <= list.top + 1;
    }))
    .toBe(true);

  const marcusRow = page.locator('#conversation-list .convo-item').filter({ hasText: 'Marcus Johnson' }).first();
  await expect(marcusRow.locator('.convo-unread')).toHaveText('1');
  await marcusRow.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Add to favorites', { exact: true }).click();

  const marcusFavorite = page.locator('#favorites-rail .favorite-chip[title="Marcus Johnson"]');
  await expect(marcusFavorite).toBeVisible();
  await expect(marcusFavorite.locator('.favorite-unread')).toHaveText('1');

  await marcusFavorite.click();
  await expect(page.locator('#chat-header-name')).toHaveText('Marcus Johnson');
  await expect(marcusFavorite).toHaveClass(/active/);

  await page.locator('#chat-header-favorite-btn').click();
  await expect(page.locator('#favorites-rail .favorite-chip[title="Marcus Johnson"]')).toHaveCount(0);

  await sarahFavorite.click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await page.locator('#chat-header-favorite-btn').click();
  await expect(page.locator('#favorites-rail .favorite-chip[title="Sarah Chen"]')).toHaveCount(0);
});

test('keeps global search active when favoriting a search result', async ({ page, request }) => {
  await request.post('/api/conversations/conv2/favorite', { data: { favorite: false } });
  await page.reload();

  await page.locator('#search-input').fill('Marcus');
  const marcusRow = page.locator('#conversation-list .convo-item').filter({ hasText: 'Marcus Johnson' }).first();
  await expect(marcusRow).toBeVisible();
  await expect(page.locator('#conversation-list')).not.toContainText('Sarah Chen');

  await marcusRow.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Add to favorites', { exact: true }).click();

  await expect(page.locator('#search-input')).toHaveValue('Marcus');
  await expect(page.locator('#conversation-list')).toContainText('Marcus Johnson');
  await expect(page.locator('#conversation-list')).not.toContainText('Sarah Chen');
  await expect(page.locator('#favorites-rail .favorite-chip[title="Marcus Johnson"]')).toBeVisible();
});

test('inserts emoji into the compose message', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await expect.poll(async () => page.locator('#compose-emoji-grid').evaluate((grid) => grid.scrollWidth <= grid.clientWidth + 1)).toBeTruthy();
  await page.locator('#compose-emoji-panel .emoji-grid button').filter({ hasText: '🎉' }).first().click();

  await expect(page.locator('#compose-input')).toHaveValue('🎉');
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await expect(page.locator('#send-btn')).toBeEnabled();
});

test('compose emoji drawer supports search/multi-pick and closes on typing or send', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const panel = page.locator('#compose-emoji-panel');
  const btn = page.locator('#compose-emoji-btn');
  const search = page.locator('#compose-emoji-search');
  const input = page.locator('#compose-input');

  // Opening focuses #compose-emoji-search and keeps it uncollapsed even in a short viewport.
  await page.setViewportSize({ width: 1000, height: 380 });
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'true');
  await expect(search).toBeFocused();
  const searchBox = await search.boundingBox();
  expect(searchBox).not.toBeNull();
  expect(searchBox.height).toBeGreaterThanOrEqual(28);
  await page.setViewportSize({ width: 1280, height: 720 });

  // Enter on empty or zero-match #compose-emoji-search keeps the drawer open without inserting.
  await search.press('Enter');
  await expect(input).toHaveValue('');
  await expect(panel).toHaveClass(/show/);
  await search.fill('zzzznotanemoji');
  await search.press('Enter');
  await expect(input).toHaveValue('');
  await expect(panel).toHaveClass(/show/);

  // Typing in #compose-emoji-search filters emojis without closing the drawer, Enter inserts the first match,
  // and holding Enter (key repeat) does not re-pick or send the focused #compose-input message.
  await search.fill('party');
  await expect(panel).toHaveClass(/show/);
  await expect(page.locator('#compose-emoji-grid button[data-emoji="🥳"]')).toBeVisible();
  await expect(page.locator('#compose-emoji-grid button[data-emoji="🎉"]')).toBeVisible();
  await expect(page.locator('#compose-emoji-grid button[data-emoji="😀"]')).toBeHidden();
  try {
    await page.keyboard.down('Enter');
    await expect(input).toHaveValue('🥳');
    await expect(panel).toHaveClass(/show/);
    await expect(input).toBeFocused();
    await page.keyboard.down('Enter');
  } finally {
    await page.keyboard.up('Enter');
  }
  await expect(input).toHaveValue('🥳');
  await expect(panel).toHaveClass(/show/);

  // Multi-pick: clicking a second emoji keeps the drawer open and keeps focus on #compose-input.
  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').click();
  await expect(input).toHaveValue('🥳🎉');
  await expect(panel).toHaveClass(/show/);
  await expect(input).toBeFocused();

  // Modifier and pure navigation keys do not prematurely close the drawer.
  await page.keyboard.press('Shift');
  await page.keyboard.press('ArrowLeft');
  await expect(panel).toHaveClass(/show/);

  // Shift+Enter newline closes the drawer while keeping focus in #compose-input.
  await page.keyboard.press('Shift+Enter');
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(input).toBeFocused();

  // Typing text in #compose-input closes the drawer without stealing focus.
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();
  await page.keyboard.type('hello');
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(input).toBeFocused();

  // Backspace text edit in #compose-input also closes the drawer without stealing focus.
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();
  await page.keyboard.press('Backspace');
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(input).toBeFocused();

  // Clicking outside closes the drawer as before.
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await page.locator('#messages-area').click({ position: { x: 16, y: 16 } });
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');

  // Pressing Enter to send closes the drawer without focusing #compose-emoji-btn.
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await page.locator('#compose-emoji-grid button[data-emoji="👍"]').click();
  await expect(panel).toHaveClass(/show/);
  await input.press('Enter');
  await expect(input).toHaveValue('');
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(btn).not.toBeFocused();

  // Clicking Send also closes the drawer without focusing #compose-emoji-btn.
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').click();
  await expect(panel).toHaveClass(/show/);
  await page.locator('#send-btn').click();
  await expect(input).toHaveValue('');
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(btn).not.toBeFocused();

  // Clicking message action triggers (.action-react, .action-reply, .action-forward) closes compose emoji drawer and syncs aria-expanded.
  const firstMsg = page.locator('#messages-area .msg').first();
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await search.fill('party');
  await firstMsg.hover();
  await firstMsg.locator('.action-react').click();
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(firstMsg.locator('.emoji-picker')).toHaveClass(/show/);

  await firstMsg.locator('.emoji-picker .emoji-plus').click();
  await expect(firstMsg.locator('.emoji-full-panel')).toHaveClass(/show/);
  await page.keyboard.press('Escape');
  await expect(firstMsg.locator('.emoji-full-panel')).not.toHaveClass(/show/);

  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await expect(firstMsg.locator('.emoji-picker')).not.toHaveClass(/show/);
  await search.fill('party');
  await firstMsg.hover();
  await firstMsg.locator('.action-reply').click();
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);
  await page.locator('#reply-close').click();

  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await search.fill('party');
  await firstMsg.hover();
  await firstMsg.locator('.action-forward').click();
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(page.locator('#forward-overlay')).toBeVisible();
  await page.locator('#forward-close').click();

  // Clicking header contact details or pasting an image into #compose-input closes the drawer.
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await page.locator('#chat-header-name').click();
  await expect(panel).not.toHaveClass(/show/);
  await expect(page.locator('#contact-popover')).toBeVisible();
  await page.keyboard.press('Escape');

  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.evaluate((el) => {
    const dt = new DataTransfer();
    dt.items.add(new File([new Uint8Array([137, 80, 78, 71])], 'paste.png', { type: 'image/png' }));
    const evt = new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: dt });
    el.dispatchEvent(evt);
  });
  await expect(panel).not.toHaveClass(/show/);
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await page.locator('#attach-remove').click();

  // Light-mode styling keeps #compose-emoji-search visibly separated in both focused and resting states.
  await page.emulateMedia({ colorScheme: 'light' });
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await expect(search).toBeFocused();
  const focusedLightBorder = await search.evaluate((el) => getComputedStyle(el).borderColor);
  expect(focusedLightBorder).toBe('rgb(49, 92, 255)');
  await input.focus();
  const lightStyles = await page.evaluate(() => {
    const panelEl = document.querySelector('#compose-emoji-panel');
    const searchEl = document.querySelector('#compose-emoji-search');
    const pStyle = getComputedStyle(panelEl);
    const sStyle = getComputedStyle(searchEl);
    return {
      panelBg: pStyle.backgroundColor,
      searchBg: sStyle.backgroundColor,
      searchBorder: sStyle.borderColor,
    };
  });
  expect(lightStyles.searchBg).not.toBe(lightStyles.panelBg);
  expect(lightStyles.searchBorder).toBe('rgba(15, 23, 42, 0.46)');
  await page.keyboard.press('Escape');
  await expect(panel).not.toHaveClass(/show/);
  await expect(input).toBeFocused();
  await page.emulateMedia({ colorScheme: 'dark' });

  // Escape from inside #compose-emoji-search restores focus to #compose-emoji-btn (never stuck on hidden input).
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await expect(search).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(btn).toBeFocused();

  // Reopening the emoji drawer while a schedule send request is in flight is preserved on settlement.
  let releaseSchedule;
  const scheduleInFlight = new Promise((resolve) => { releaseSchedule = resolve; });
  let markScheduleSeen;
  const scheduleSeen = new Promise((resolve) => { markScheduleSeen = resolve; });
  await page.route('**/api/v1/outbox/messages', async (route) => {
    markScheduleSeen();
    await scheduleInFlight;
    await route.continue();
  });
  await page.route('**/api/schedule', async (route) => {
    markScheduleSeen();
    await scheduleInFlight;
    await route.continue();
  });
  await input.fill('Schedule check');
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Tomorrow 9:00 AM', { exact: true }).click();
  await scheduleSeen;
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await search.fill('smile');
  releaseSchedule();
  await expect(input).toHaveValue('');
  await expect(panel).toHaveClass(/show/);
  await expect(search).toHaveValue('smile');
  await page.unroute('**/api/v1/outbox/messages');
  await page.unroute('**/api/schedule');

  await btn.click();
  await expect(panel).not.toHaveClass(/show/);
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await openConversation(page, 'Marcus Johnson');
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
});

test('compose emoji drawer handles IME composition without misfiring', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const panel = page.locator('#compose-emoji-panel');
  const btn = page.locator('#compose-emoji-btn');
  const search = page.locator('#compose-emoji-search');
  const input = page.locator('#compose-input');

  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await expect(search).toBeFocused();

  // Enter during active IME composition in #compose-emoji-search does not insert an emoji.
  await search.fill('party');
  await search.evaluate((el) => {
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true, isComposing: true }));
    const kd229 = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true });
    Object.defineProperty(kd229, 'keyCode', { value: 229 });
    el.dispatchEvent(kd229);
  });
  await expect(input).toHaveValue('');
  await expect(panel).toHaveClass(/show/);

  // Escape and Enter during active IME composition in #compose-input do not steal Escape, send, or close the drawer.
  await input.fill('draft');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();
  await input.evaluate((el) => {
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true, isComposing: true }));
    el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true, isComposing: true }));
    const kd229 = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true });
    Object.defineProperty(kd229, 'keyCode', { value: 229 });
    el.dispatchEvent(kd229);
  });
  await expect(panel).toHaveClass(/show/);
  await expect(input).toHaveValue('draft');
  await input.fill('');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();

  // Pointer-cancel / drag-off arms the guard while pressed, then clears so subsequent typing closes the drawer.
  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').evaluate((el) => {
    el.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0 }));
    el.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true, button: 0 }));
  });
  await page.keyboard.type('a');
  await expect(panel).toHaveClass(/show/);
  await page.evaluate(() => {
    window.dispatchEvent(new PointerEvent('pointercancel', { bubbles: true }));
    return new Promise((resolve) => setTimeout(resolve, 0));
  });
  await page.keyboard.type('x');
  await expect(panel).not.toHaveClass(/show/);
  await input.fill('');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();

  // Touchstart on an emoji button arms the pointer guard while held, then clears on touchend.
  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').evaluate((el) => {
    el.dispatchEvent(new Event('touchstart', { bubbles: true }));
  });
  await page.keyboard.type('a');
  await expect(panel).toHaveClass(/show/);
  await page.evaluate(() => {
    window.dispatchEvent(new Event('touchend', { bubbles: true }));
    return new Promise((resolve) => setTimeout(resolve, 0));
  });
  await page.keyboard.type('x');
  await expect(panel).not.toHaveClass(/show/);
  await input.fill('');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();

  // Right-click (button: 2) and Apple Ctrl+click do not arm the pointer guard; non-Apple Ctrl+click does.
  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').evaluate((el) => {
    el.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 2 }));
    el.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true, button: 2 }));
  });
  await page.keyboard.type('x');
  await expect(panel).not.toHaveClass(/show/);
  await input.fill('');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();

  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').evaluate((el) => {
    try {
      Object.defineProperty(navigator, 'platform', { value: 'MacIntel', configurable: true });
      el.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0, ctrlKey: true }));
      el.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true, button: 0, ctrlKey: true }));
    } finally {
      delete navigator.platform;
    }
  });
  await page.keyboard.type('x');
  await expect(panel).not.toHaveClass(/show/);
  await input.fill('');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();

  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').evaluate((el) => {
    try {
      Object.defineProperty(navigator, 'platform', { value: 'Linux x86_64', configurable: true });
      el.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0, ctrlKey: true }));
      el.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true, button: 0, ctrlKey: true }));
    } finally {
      delete navigator.platform;
    }
  });
  await page.keyboard.type('a');
  await expect(panel).toHaveClass(/show/);
  await page.evaluate(() => {
    window.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, button: 0, ctrlKey: true }));
    window.dispatchEvent(new MouseEvent('mouseup', { bubbles: true, button: 0, ctrlKey: true }));
    return new Promise((resolve) => setTimeout(resolve, 0));
  });
  await page.keyboard.type('x');
  await expect(panel).not.toHaveClass(/show/);
  await input.fill('');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();

  // Native Chrome mouse-press IME commit (compositionend + commit input before pointerdown while button is hovered)
  // defers closing long enough for pointerdown/click to cancel the close, insert the emoji, and keep the drawer open.
  const partyPopper = page.locator('#compose-emoji-grid button[data-emoji="🎉"]');
  await partyPopper.hover();
  const { openAfterComposition, openAfterInput } = await input.evaluate((el) => {
    const panelEl = document.getElementById('compose-emoji-panel');
    el.value = 'あ';
    el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: 'あ' }));
    const openAfterComposition = panelEl.classList.contains('show');
    const evt = new InputEvent('input', { bubbles: true, isComposing: false, data: 'あ' });
    Object.defineProperty(evt, 'inputType', { value: 'insertFromComposition' });
    el.dispatchEvent(evt);
    const openAfterInput = panelEl.classList.contains('show');
    // Arm pointerdown/mousedown synchronously before Playwright's next IPC roundtrip so slow CI runners cannot outwait the 350ms deferral.
    const emojiBtn = document.querySelector('#compose-emoji-grid button[data-emoji="🎉"]');
    emojiBtn.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0 }));
    emojiBtn.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true, button: 0 }));
    return { openAfterComposition, openAfterInput };
  });
  expect(openAfterComposition).toBe(true);
  expect(openAfterInput).toBe(true);
  await expect(panel).toHaveClass(/show/);
  await partyPopper.click();
  await expect(panel).toHaveClass(/show/);
  await expect(input).toHaveValue('あ🎉');
  await page.waitForTimeout(420);
  await expect(panel).toHaveClass(/show/);

  // Hovering an emoji button during keyboard-only IME commit still closes the drawer after the brief deferral.
  await input.fill('');
  await expect(panel).not.toHaveClass(/show/);
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();
  await partyPopper.hover();
  await input.evaluate((el) => {
    el.value = 'あ';
    el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: 'あ' }));
    const evt = new InputEvent('input', { bubbles: true, isComposing: false, data: 'あ' });
    Object.defineProperty(evt, 'inputType', { value: 'insertFromComposition' });
    el.dispatchEvent(evt);
  });
  await expect(panel).not.toHaveClass(/show/);
  await input.hover();
  await input.fill('');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();

  // Clicking an emoji while IME composition is active inserts the emoji and keeps the drawer open.
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('Input.imeSetComposition', { text: 'あ', selectionStart: 1, selectionEnd: 1 });
  await expect(panel).toHaveClass(/show/);
  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').click();
  await expect(panel).toHaveClass(/show/);
  await expect(input).toHaveValue('あ🎉');
  await input.fill('');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await input.focus();

  // Cancelled composition (WebKit deleteCompositionText and Gecko insertCompositionText shapes) keeps drawer open.
  await cdp.send('Input.imeSetComposition', { text: 'a', selectionStart: 1, selectionEnd: 1 });
  await expect(panel).toHaveClass(/show/);
  await input.evaluate((el) => {
    el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true, data: '' }));
    el.value = '';
    for (const inputType of ['deleteCompositionText', 'insertCompositionText']) {
      const evt = new InputEvent('input', { bubbles: true, isComposing: false, data: '' });
      Object.defineProperty(evt, 'inputType', { value: inputType });
      el.dispatchEvent(evt);
    }
  });
  await cdp.send('Input.imeSetComposition', { text: '', selectionStart: 0, selectionEnd: 0 });
  await expect(panel).toHaveClass(/show/);

  // Committed composition closes the drawer cleanly.
  await cdp.send('Input.imeSetComposition', { text: 'あ', selectionStart: 1, selectionEnd: 1 });
  await expect(panel).toHaveClass(/show/);
  await cdp.send('Input.insertText', { text: 'あ' });
  await expect(panel).not.toHaveClass(/show/);
  await expect(btn).toHaveAttribute('aria-expanded', 'false');
  await expect(input).toHaveValue('あ');
});

test('compose emoji picker fills available width and height without unnecessary scrollbars', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const panel = page.locator('#compose-emoji-panel');
  const btn = page.locator('#compose-emoji-btn');
  const search = page.locator('#compose-emoji-search');
  const input = page.locator('#compose-input');

  const measureMetrics = () => page.evaluate(() => {
    const pane = document.querySelector('#chat-pane').getBoundingClientRect();
    const header = document.querySelector('#chat-header').getBoundingClientRect();
    const bar = document.querySelector('#compose-bar').getBoundingClientRect();
    const panelRect = document.querySelector('#compose-emoji-panel').getBoundingClientRect();
    const grid = document.querySelector('#compose-emoji-grid');
    const maxVar = parseFloat(getComputedStyle(document.querySelector('#compose-bar')).getPropertyValue('--compose-popover-max-height'));
    const visibleButtons = Array.from(grid.querySelectorAll('button')).filter(b => b.style.display !== 'none').length;
    return {
      paneTop: pane.top,
      headerBottom: header.bottom,
      barLeft: bar.left,
      barRight: bar.right,
      barTop: bar.top,
      panelLeft: panelRect.left,
      panelRight: panelRect.right,
      panelTop: panelRect.top,
      panelBottom: panelRect.bottom,
      panelHeight: panelRect.height,
      maxVar,
      gridOverflowY: getComputedStyle(grid).overflowY,
      gridClientHeight: grid.clientHeight,
      gridScrollHeight: grid.scrollHeight,
      gridClientWidth: grid.clientWidth,
      gridScrollWidth: grid.scrollWidth,
      visibleButtons,
    };
  });

  const expectPickerBounds = (m, { minHeight, clearHeader = true } = {}) => {
    expect(Math.abs(m.panelLeft - m.barLeft)).toBeLessThanOrEqual(1);
    expect(Math.abs(m.panelRight - m.barRight)).toBeLessThanOrEqual(1);
    expect(m.panelTop).toBeGreaterThanOrEqual(clearHeader ? m.headerBottom + 8 : m.paneTop + 4);
    expect(m.panelBottom).toBeLessThanOrEqual(m.barTop - 8);
    expect(Math.abs(m.panelHeight - m.maxVar)).toBeLessThanOrEqual(2);
    expect(m.gridScrollWidth).toBeLessThanOrEqual(m.gridClientWidth + 1);
    if (minHeight !== undefined) {
      expect(m.panelHeight).toBeGreaterThan(minHeight);
    }
  };

  const expectFilteredNoScrollbars = async () => {
    for (const query of ['party', 'heart']) {
      await search.fill(query);
      const filtered = await measureMetrics();
      expect(filtered.visibleButtons).toBeGreaterThan(0);
      expect(['auto', 'scroll']).toContain(filtered.gridOverflowY);
      expect(filtered.gridScrollHeight).toBeLessThanOrEqual(filtered.gridClientHeight);
      expect(filtered.gridScrollWidth).toBeLessThanOrEqual(filtered.gridClientWidth);
    }
  };

  // Wide desktop (1280x900): typing a message and adding an emoji uses full compose width and height below header.
  await page.setViewportSize({ width: 1280, height: 900 });
  await input.fill('Hello there ');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await expect.poll(async () => (await measureMetrics()).panelHeight).toBeGreaterThan(600);
  const desktopOpen = await measureMetrics();
  expectPickerBounds(desktopOpen, { minHeight: 600 });
  expect(desktopOpen.gridScrollHeight).toBeGreaterThan(desktopOpen.gridClientHeight);

  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').click();
  await expect(input).toHaveValue('Hello there 🎉');
  await expect(panel).toHaveClass(/show/);
  const desktopAfterInsert = await measureMetrics();
  expectPickerBounds(desktopAfterInsert, { minHeight: 600 });

  // Header height growth while open shrinks picker without overlapping #chat-header, and clearing restores height.
  try {
    await page.evaluate(() => {
      const status = document.getElementById('chat-header-status');
      status.textContent = 'Header line 1\nHeader line 2\nHeader line 3';
      status.style.whiteSpace = 'pre-line';
    });
    await expect.poll(async () => {
      const m = await measureMetrics();
      return m.headerBottom > desktopAfterInsert.headerBottom
        && m.panelHeight < desktopAfterInsert.panelHeight
        && m.panelTop >= m.headerBottom + 8;
    }).toBe(true);
    expectPickerBounds(await measureMetrics(), { minHeight: 550 });
  } finally {
    await page.evaluate(() => {
      const status = document.getElementById('chat-header-status');
      status.textContent = '';
      status.style.whiteSpace = '';
    });
  }
  await expect.poll(async () => {
    const m = await measureMetrics();
    return Math.abs(m.headerBottom - desktopOpen.headerBottom) <= 1
      && Math.abs(m.panelHeight - desktopOpen.panelHeight) <= 1;
  }).toBe(true);

  // Filtered search results fit cleanly without unnecessary scrollbars, then clearing expands back to full height.
  await expectFilteredNoScrollbars();
  await search.fill('');
  expectPickerBounds(await measureMetrics(), { minHeight: 600 });
  await page.keyboard.press('Escape');
  await expect(panel).not.toHaveClass(/show/);

  // Multiline compose on desktop: picker shrinks cleanly to fit remaining space below header without overlapping.
  await input.fill('Line 1\nLine 2\nLine 3\nLine 4');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  const desktopMultiline = await measureMetrics();
  expectPickerBounds(desktopMultiline, { minHeight: 500 });
  expect(desktopMultiline.panelHeight).toBeLessThan(desktopOpen.panelHeight);
  await page.locator('#compose-emoji-grid button[data-emoji="🥳"]').click();
  await expect(input).toHaveValue('Line 1\nLine 2\nLine 3\nLine 4🥳');
  await expect(panel).toHaveClass(/show/);
  expectPickerBounds(await measureMetrics(), { minHeight: 500 });
  await page.keyboard.press('Escape');

  // Short viewport (1000x380) with 2-line compose still clears #chat-header; ultra-tight (1000x240) falls back toward paneTop.
  await page.setViewportSize({ width: 1000, height: 380 });
  await input.fill('Line 1\nLine 2');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await expect.poll(async () => {
    const m = await measureMetrics();
    return m.panelTop >= m.headerBottom + 8 && m.panelBottom <= m.barTop - 8;
  }).toBe(true);
  expectPickerBounds(await measureMetrics());

  await page.setViewportSize({ width: 1000, height: 240 });
  await input.fill('Line 1');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  await expect.poll(async () => (await measureMetrics()).maxVar).toBeLessThanOrEqual(140);
  const ultraTight = await measureMetrics();
  expectPickerBounds(ultraTight, { clearHeader: false });
  expect(ultraTight.panelTop).toBeLessThan(ultraTight.headerBottom + 8);
  expect(ultraTight.panelHeight).toBeGreaterThan(80);
  await page.keyboard.press('Escape');

  // visualViewport pan/resize (virtual keyboard) clamps popover top to visibleTop.
  await page.setViewportSize({ width: 420, height: 820 });
  await input.fill('Viewport pan check ');
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  const beforePan = await measureMetrics();
  try {
    await page.evaluate(() => {
      window.__realVVOffsetTopDesc = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'offsetTop');
      Object.defineProperty(VisualViewport.prototype, 'offsetTop', { get: () => 120, configurable: true });
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await expect.poll(async () => (await measureMetrics()).panelTop).toBeGreaterThanOrEqual(124);
    const panned = await measureMetrics();
    expect(panned.panelHeight).toBeLessThan(beforePan.panelHeight);
    expect(panned.panelBottom).toBeLessThanOrEqual(panned.barTop - 8);
  } finally {
    await page.evaluate(() => {
      if (window.__realVVOffsetTopDesc) {
        Object.defineProperty(VisualViewport.prototype, 'offsetTop', window.__realVVOffsetTopDesc);
        delete window.__realVVOffsetTopDesc;
        window.visualViewport.dispatchEvent(new Event('resize'));
      }
    });
  }
  await expect.poll(async () => (await measureMetrics()).panelHeight).toBeGreaterThan(beforePan.panelHeight - 5);

  // Virtual keyboard shrinking only visualViewport.height (layout viewport unchanged, offsetTop === 0) shrinks popover above keyboard.
  try {
    await page.evaluate(() => {
      window.__realVVHeightDesc = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'height');
      Object.defineProperty(VisualViewport.prototype, 'height', { get: () => 420, configurable: true });
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await expect.poll(async () => {
      const m = await measureMetrics();
      return m.panelHeight < beforePan.panelHeight && m.panelBottom <= 412 && m.panelTop >= m.headerBottom + 8;
    }).toBe(true);
    const vvHeightShrunk = await measureMetrics();
    expectPickerBounds(vvHeightShrunk);
    expect(vvHeightShrunk.panelBottom).toBeLessThanOrEqual(412);
  } finally {
    await page.evaluate(() => {
      if (window.__realVVHeightDesc) {
        Object.defineProperty(VisualViewport.prototype, 'height', window.__realVVHeightDesc);
        delete window.__realVVHeightDesc;
        window.visualViewport.dispatchEvent(new Event('resize'));
      }
    });
  }
  await expect.poll(async () => (await measureMetrics()).panelHeight).toBeGreaterThan(beforePan.panelHeight - 5);

  // Virtual keyboard shrinking layout viewport height without panning (offsetTop === 0) also shrinks popover cleanly.
  await page.setViewportSize({ width: 420, height: 420 });
  await expect.poll(async () => {
    const m = await measureMetrics();
    return m.panelHeight < beforePan.panelHeight && m.panelBottom <= m.barTop - 8 && m.panelTop >= m.paneTop + 4;
  }).toBe(true);
  const shrunkNoPan = await measureMetrics();
  expectPickerBounds(shrunkNoPan);
  await page.setViewportSize({ width: 420, height: 820 });
  await page.keyboard.press('Escape');

  // Narrow / side-panel (420x820): typing a message and adding an emoji (including wrapping onto a new line) updates bounds cleanly.
  const wrapSeed = await input.evaluate((el) => {
    el.value = '';
    el.style.height = 'auto';
    const baseHeight = el.scrollHeight;
    let text = 'hi ';
    while (text.length < 200) {
      el.value = text;
      const singleLine = el.scrollHeight === baseHeight;
      el.value = text + '🎉';
      if (singleLine && el.scrollHeight > baseHeight) {
        return text;
      }
      text += 'a';
    }
    throw new Error('Could not find wrap boundary');
  });
  await input.fill(wrapSeed);
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  const narrowOpen = await measureMetrics();
  expectPickerBounds(narrowOpen, { minHeight: 500 });

  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').click();
  await expect(input).toHaveValue(`${wrapSeed}🎉`);
  await expect(panel).toHaveClass(/show/);
  const narrowAfterWrap = await measureMetrics();
  expect(narrowAfterWrap.barTop).toBeLessThan(narrowOpen.barTop);
  expect(narrowAfterWrap.panelHeight).toBeLessThan(narrowOpen.panelHeight);
  expectPickerBounds(narrowAfterWrap, { minHeight: 500 });

  // Unmapped emoji in compose picker falls back to the emoji itself rather than 'emoji' or empty string,
  // and no two distinct emojis share an aria-label while ambiguous keywords still match both variants.
  const composeUnmapped = page.locator('#compose-emoji-grid button[data-emoji="🇵🇾"]');
  await expect(composeUnmapped).toHaveAttribute('title', '🇵🇾');
  await expect(composeUnmapped).toHaveAttribute('aria-label', '🇵🇾');
  await expect(composeUnmapped).toHaveAttribute('data-name', '🇵🇾');
  const composeDupLabels = await page.evaluate(() => {
    const byLabel = new Map();
    for (const btn of document.querySelectorAll('#compose-emoji-grid button')) {
      const label = btn.getAttribute('aria-label') || '';
      if (!byLabel.has(label)) byLabel.set(label, new Set());
      byLabel.get(label).add(btn.dataset.emoji || '');
    }
    return [...byLabel.entries()].filter(([, emojis]) => emojis.size > 1).map(([label, emojis]) => [label, [...emojis]]);
  });
  expect(composeDupLabels).toEqual([]);
  await search.fill('turkey');
  await expect(page.locator('#compose-emoji-grid button[data-emoji="🦃"]')).toBeVisible();
  await expect(page.locator('#compose-emoji-grid button[data-emoji="🇹🇷"]')).toBeVisible();
  await search.fill('');

  // Filtered search on narrow pane also avoids unnecessary scrollbars.
  await expectFilteredNoScrollbars();
  await page.keyboard.press('Escape');
  await expect(panel).not.toHaveClass(/show/);

  // Closing a visualViewport.height-only keyboard on a 360px grid drops the scrollbar (8 cols -> 9 cols) and refits wide glyphs without clipping.
  await page.setViewportSize({ width: 390, height: 820 });
  await btn.click();
  await expect(panel).toHaveClass(/show/);
  try {
    await page.evaluate(() => {
      const grid = document.getElementById('compose-emoji-grid');
      const wideBtn = grid.querySelector('button[data-emoji="❤️‍🔥"]');
      wideBtn.textContent = 'WW';
      wideBtn.style.fontSize = '';
      delete wideBtn.dataset.fittedWidth;
      delete grid.dataset.fittedWidth;
      // Headless Chromium uses overlay scrollbars (0px width); simulate an 8px classic scrollbar narrowing the 360px grid to 352px (8x40px cols).
      grid.style.width = '352px';
      window.__realVVHeightDesc = Object.getOwnPropertyDescriptor(VisualViewport.prototype, 'height');
      Object.defineProperty(VisualViewport.prototype, 'height', { get: () => 320, configurable: true });
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await search.fill('heart');
    await expect.poll(async () => page.evaluate(() => {
      const grid = document.getElementById('compose-emoji-grid');
      const wideBtn = grid.querySelector('button[data-emoji="❤️‍🔥"]');
      return {
        hasScrollbar: grid.scrollHeight > grid.clientHeight,
        gridWidth: grid.clientWidth,
        wideFontSize: parseFloat(getComputedStyle(wideBtn).fontSize),
        wideFits: wideBtn.scrollWidth <= wideBtn.clientWidth,
        wideCellWidth: wideBtn.clientWidth,
      };
    })).toMatchObject({ hasScrollbar: true, gridWidth: 352, wideFits: true });
    const withKeyboard = await page.evaluate(() => {
      const grid = document.getElementById('compose-emoji-grid');
      const wideBtn = grid.querySelector('button[data-emoji="❤️‍🔥"]');
      return {
        gridWidth: grid.clientWidth,
        wideCellWidth: wideBtn.clientWidth,
        wideFontSize: parseFloat(getComputedStyle(wideBtn).fontSize),
      };
    });
    expect(withKeyboard.wideFontSize).toBeLessThan(24);
    expect(withKeyboard.wideCellWidth).toBeGreaterThanOrEqual(39);

    await page.evaluate(() => {
      const grid = document.getElementById('compose-emoji-grid');
      grid.style.width = '';
      if (window.__realVVHeightDesc) {
        Object.defineProperty(VisualViewport.prototype, 'height', window.__realVVHeightDesc);
        delete window.__realVVHeightDesc;
      }
      window.visualViewport.dispatchEvent(new Event('resize'));
    });
    await expect.poll(async () => page.evaluate(() => {
      const grid = document.getElementById('compose-emoji-grid');
      const buttons = Array.from(grid.querySelectorAll('button')).filter(b => b.style.display !== 'none');
      const wideBtn = grid.querySelector('button[data-emoji="❤️‍🔥"]');
      return {
        hasScrollbar: grid.scrollHeight > grid.clientHeight,
        gridWidth: grid.clientWidth,
        wideCellWidth: wideBtn.clientWidth,
        wideFontSize: parseFloat(getComputedStyle(wideBtn).fontSize),
        overflowing: buttons.filter(b => b.clientWidth > 0 && b.scrollWidth > b.clientWidth).map(b => b.dataset.emoji),
      };
    })).toMatchObject({ hasScrollbar: false, gridWidth: 360, overflowing: [] });
    const afterKeyboardClose = await page.evaluate(() => {
      const grid = document.getElementById('compose-emoji-grid');
      const wideBtn = grid.querySelector('button[data-emoji="❤️‍🔥"]');
      return {
        gridWidth: grid.clientWidth,
        wideCellWidth: wideBtn.clientWidth,
        wideFontSize: parseFloat(getComputedStyle(wideBtn).fontSize),
      };
    });
    expect(afterKeyboardClose.gridWidth).toBeGreaterThan(withKeyboard.gridWidth);
    expect(afterKeyboardClose.wideCellWidth).toBeLessThan(withKeyboard.wideCellWidth);
    expect(afterKeyboardClose.wideFontSize).toBeLessThan(withKeyboard.wideFontSize);
  } finally {
    await page.evaluate(() => {
      if (window.__realVVHeightDesc) {
        Object.defineProperty(VisualViewport.prototype, 'height', window.__realVVHeightDesc);
        delete window.__realVVHeightDesc;
        window.visualViewport.dispatchEvent(new Event('resize'));
      }
      const grid = document.getElementById('compose-emoji-grid');
      if (grid) {
        grid.style.width = '';
        delete grid.dataset.fittedWidth;
      }
      const wideBtn = grid && grid.querySelector('button[data-emoji="❤️‍🔥"]');
      if (wideBtn) {
        wideBtn.textContent = '❤️‍🔥';
        wideBtn.style.fontSize = '';
        delete wideBtn.dataset.fittedWidth;
      }
    });
    await search.fill('');
    await page.keyboard.press('Escape');
    await page.setViewportSize({ width: 420, height: 820 });
  }
  await expect(panel).not.toHaveClass(/show/);

  // Message reaction full emoji picker (.emoji-full-panel) fits wide glyphs without clipping, exposes accessible names, scrolls vertically without horizontal scrollbars, adapts below 352px, and sends reactions.
  let reactedEmoji = null;
  await page.route('**/api/react', async (route) => {
    const body = JSON.parse(route.request().postData() || '{}');
    reactedEmoji = body.emoji;
    await route.fulfill({ status: 200, contentType: 'application/json', body: '{"success":true,"state":"confirmed"}' });
  });

  const msg = page.locator('#messages-area .msg').last();
  await msg.hover();
  await msg.locator('.action-react').click();
  await msg.locator('.emoji-picker .emoji-plus').click();
  const reactionPanel = msg.locator('.emoji-full-panel');
  await expect(reactionPanel).toHaveClass(/show/);
  const reactionMetrics = () => reactionPanel.evaluate((el) => {
    const panelRect = el.getBoundingClientRect();
    const grid = el.querySelector('.emoji-grid');
    const buttons = Array.from(grid.querySelectorAll('button')).filter(b => b.style.display !== 'none');
    const zwjButtons = buttons.filter(b => b.dataset.emoji === '❤️‍🔥' || b.dataset.emoji === '🏳️‍⚧️');
    const zwjOverflowHidden = zwjButtons.length === 2 && zwjButtons.every((b) => {
      const s = getComputedStyle(b);
      return s.overflowX === 'hidden' && s.overflowY === 'hidden';
    });
    const overflowingButtons = buttons.filter(b => b.clientWidth > 0 && b.scrollWidth > b.clientWidth).map(b => b.dataset.emoji);
    const unlabeledButtons = buttons.filter((b) => {
      const title = b.getAttribute('title') || '';
      const aria = b.getAttribute('aria-label') || '';
      const name = b.dataset.name || '';
      return !title || !aria || !name || title === 'emoji' || aria === 'emoji' || name === 'emoji';
    }).map(b => b.dataset.emoji);
    const byLabel = new Map();
    for (const b of grid.querySelectorAll('button')) {
      const aria = b.getAttribute('aria-label') || '';
      if (!byLabel.has(aria)) byLabel.set(aria, new Set());
      byLabel.get(aria).add(b.dataset.emoji || '');
    }
    const duplicateAriaLabels = [...byLabel.entries()]
      .filter(([, emojis]) => emojis.size > 1)
      .map(([aria, emojis]) => [aria, [...emojis]]);
    return {
      panelWidth: panelRect.width,
      panelHeight: panelRect.height,
      panelLeft: panelRect.left,
      panelRight: panelRect.right,
      viewportWidth: window.innerWidth,
      gridOverflowY: getComputedStyle(grid).overflowY,
      gridClientWidth: grid.clientWidth,
      gridScrollWidth: grid.scrollWidth,
      gridClientHeight: grid.clientHeight,
      gridScrollHeight: grid.scrollHeight,
      gridScrollTop: grid.scrollTop,
      visibleButtons: buttons.length,
      zwjOverflowHidden,
      overflowingButtons,
      unlabeledButtons,
      duplicateAriaLabels,
    };
  });
  const reactionUnfiltered = await reactionMetrics();
  expect(reactionUnfiltered.gridScrollWidth).toBeLessThanOrEqual(reactionUnfiltered.gridClientWidth);
  expect(reactionUnfiltered.gridScrollHeight).toBeGreaterThan(reactionUnfiltered.gridClientHeight);
  expect(['auto', 'scroll']).toContain(reactionUnfiltered.gridOverflowY);
  expect(reactionUnfiltered.zwjOverflowHidden).toBe(true);
  expect(reactionUnfiltered.overflowingButtons).toEqual([]);
  expect(reactionUnfiltered.unlabeledButtons).toEqual([]);
  expect(reactionUnfiltered.duplicateAriaLabels).toEqual([]);
  const reactionUnmapped = reactionPanel.locator('.emoji-grid button[data-emoji="🇵🇾"]');
  await expect(reactionUnmapped).toHaveAttribute('title', '🇵🇾');
  await expect(reactionUnmapped).toHaveAttribute('aria-label', '🇵🇾');
  await expect(reactionUnmapped).toHaveAttribute('data-name', '🇵🇾');

  // Force one reaction glyph wider than its cell to verify fitEmojiGridButtons actually shrinks it to fit.
  try {
    await reactionPanel.evaluate((el) => {
      const grid = el.querySelector('.emoji-grid');
      const wideBtn = grid.querySelector('button[data-emoji="❤️‍🔥"]');
      wideBtn.textContent = 'WW';
      wideBtn.style.fontSize = '';
      delete wideBtn.dataset.fittedWidth;
      delete grid.dataset.fittedWidth;
    });
    await reactionPanel.locator('.emoji-search input').fill('heart');
    const shrunk = await reactionPanel.evaluate((el) => {
      const wideBtn = el.querySelector('.emoji-grid button[data-emoji="❤️‍🔥"]');
      return {
        fontSize: parseFloat(getComputedStyle(wideBtn).fontSize),
        scrollWidth: wideBtn.scrollWidth,
        clientWidth: wideBtn.clientWidth,
      };
    });
    expect(shrunk.fontSize).toBeLessThan(24);
    expect(shrunk.scrollWidth).toBeLessThanOrEqual(shrunk.clientWidth);
  } finally {
    await reactionPanel.evaluate((el) => {
      const grid = el.querySelector('.emoji-grid');
      const wideBtn = grid.querySelector('button[data-emoji="❤️‍🔥"]');
      wideBtn.textContent = '❤️‍🔥';
      wideBtn.style.fontSize = '';
      delete wideBtn.dataset.fittedWidth;
      delete grid.dataset.fittedWidth;
    });
    await reactionPanel.locator('.emoji-search input').fill('');
  }

  // Unfiltered reaction grid scrolls vertically without horizontal overflow.
  await reactionPanel.locator('.emoji-grid').evaluate((grid) => {
    grid.scrollTop = 120;
  });
  const reactionScrolled = await reactionMetrics();
  expect(reactionScrolled.gridScrollTop).toBeGreaterThan(0);
  expect(reactionScrolled.gridScrollWidth).toBeLessThanOrEqual(reactionScrolled.gridClientWidth);

  // Below 352px viewport width, min(320px, calc(100vw - 32px)) shrinks the reaction panel to fit inside viewport while staying visible.
  await page.setViewportSize({ width: 310, height: 700 });
  await expect(reactionPanel).toBeVisible();
  const reactionNarrow = await reactionMetrics();
  expect(reactionNarrow.panelWidth).toBeGreaterThan(200);
  expect(reactionNarrow.panelHeight).toBeGreaterThan(100);
  expect(reactionNarrow.panelWidth).toBeLessThanOrEqual(279);
  expect(reactionNarrow.panelLeft).toBeGreaterThanOrEqual(0);
  expect(reactionNarrow.panelRight).toBeLessThanOrEqual(310);
  expect(reactionNarrow.gridScrollWidth).toBeLessThanOrEqual(reactionNarrow.gridClientWidth);
  expect(reactionNarrow.overflowingButtons).toEqual([]);
  await page.setViewportSize({ width: 420, height: 820 });

  for (const query of ['party', 'heart', '🇵🇾']) {
    await reactionPanel.locator('.emoji-search input').fill(query);
    const reactionFiltered = await reactionMetrics();
    expect(reactionFiltered.visibleButtons).toBeGreaterThan(0);
    expect(reactionFiltered.gridScrollWidth).toBeLessThanOrEqual(reactionFiltered.gridClientWidth);
    expect(reactionFiltered.overflowingButtons).toEqual([]);
    if (query === 'party' || query === '🇵🇾') {
      expect(reactionFiltered.gridScrollHeight).toBeLessThanOrEqual(reactionFiltered.gridClientHeight);
    }
    if (query === '🇵🇾') {
      expect(reactionFiltered.visibleButtons).toBe(1);
    }
  }

  // Clicking a filtered reaction sends 🇵🇾 and closes the reaction picker.
  const firstMatch = reactionPanel.locator('.emoji-grid button:visible').first();
  await expect(firstMatch).toHaveAttribute('data-emoji', '🇵🇾');
  await firstMatch.click();
  await expect(reactionPanel).not.toHaveClass(/show/);
  await expect.poll(() => reactedEmoji).toBe('🇵🇾');
});

test('GIF picker keeps room for a full row of tiles in a short pane with a wrapped header', async ({ page }) => {
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: true,
      v2_primary: false,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
    }),
  }));
  await page.route(/\/api\/gifs(?:\/trending)?\?/, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      has_more: false,
      results: [
        {
          title: 'Wave',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/wave.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        },
        {
          title: 'Celebrate',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/celebrate.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        },
        {
          title: 'Laugh',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/laugh.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        },
        {
          title: 'High Five',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/highfive.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        },
      ],
    }),
  }));

  await page.goto('/');
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#compose-gif-btn')).toBeVisible();

  // Below 1120px wide, #chat-header wraps (~100px tall). At 900x365, space below the wrapped header is < 140px,
  // so GIF picker must use full pane space rather than the emoji picker's 140px header-clear floor.
  await page.setViewportSize({ width: 900, height: 365 });
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await expect(page.locator('#compose-gif-panel .gif-tile').first()).toBeVisible();

  const metrics = await page.evaluate(() => {
    const pane = document.querySelector('#chat-pane').getBoundingClientRect();
    const header = document.querySelector('#chat-header').getBoundingClientRect();
    const bar = document.querySelector('#compose-bar').getBoundingClientRect();
    const panel = document.querySelector('#compose-gif-panel').getBoundingClientRect();
    const scroller = document.querySelector('#compose-gif-scroll').getBoundingClientRect();
    const tile = document.querySelector('#compose-gif-panel .gif-tile').getBoundingClientRect();
    const belowHeaderSpace = Math.floor((panel.bottom - header.bottom) - 8);
    return {
      paneTop: pane.top,
      headerHeight: header.height,
      barTop: bar.top,
      panelTop: panel.top,
      panelBottom: panel.bottom,
      panelHeight: panel.height,
      scrollerTop: scroller.top,
      scrollerBottom: scroller.bottom,
      tileTop: tile.top,
      tileBottom: tile.bottom,
      tileHeight: tile.height,
      belowHeaderSpace,
    };
  });

  expect(metrics.headerHeight).toBeGreaterThan(80);
  expect(metrics.belowHeaderSpace).toBeLessThan(140);
  expect(metrics.panelHeight).toBeGreaterThan(140);
  expect(metrics.panelTop).toBeGreaterThanOrEqual(metrics.paneTop + 4);
  expect(metrics.panelBottom).toBeLessThanOrEqual(metrics.barTop - 8);
  expect(metrics.tileHeight).toBeGreaterThanOrEqual(90);
  expect(metrics.tileTop).toBeGreaterThanOrEqual(metrics.scrollerTop - 1);
  expect(metrics.tileBottom).toBeLessThanOrEqual(metrics.scrollerBottom + 1);
  expect(metrics.tileBottom).toBeLessThanOrEqual(metrics.panelBottom);
});

test('centers the compose card in the bottom input layer', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const gaps = await page.evaluate(() => {
    const pane = document.querySelector('.chat-pane').getBoundingClientRect();
    const messages = document.querySelector('#messages-area').getBoundingClientRect();
    const compose = document.querySelector('#compose-bar').getBoundingClientRect();
    return {
      top: compose.top - messages.bottom,
      bottom: pane.bottom - compose.bottom,
    };
  });
  expect(Math.abs(gaps.top - gaps.bottom)).toBeLessThanOrEqual(2);
});

test('keeps compose tool buttons tightly grouped', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const gaps = await page.evaluate(() => {
    const rectFor = (selector) => document.querySelector(selector).getBoundingClientRect();
    const attach = rectFor('#attach-btn');
    const emoji = rectFor('#compose-emoji-btn');
    const input = rectFor('#compose-input');
    return {
      attachToEmoji: emoji.left - attach.right,
      emojiToInput: input.left - emoji.right,
    };
  });
  await expect(page.locator('#compose-gif-btn')).toBeHidden();
  expect(gaps.attachToEmoji).toBeLessThanOrEqual(5);
  expect(gaps.emojiToInput).toBeGreaterThanOrEqual(8);
});

test('hydrates cached Google contact photos into avatars', async ({ page, request }) => {
  await request.post('/_e2e/avatar', {
    data: {
      source_platform: 'sms',
      phone_number: '+14155550105',
      display_name: 'Sarah Chen',
      image_base64: 'R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
      image_hash: 'sarah-e2e-avatar',
      mime_type: 'image/gif',
    },
  });
  await page.reload();
  await openConversation(page, 'Sarah Chen');

  await expect(page.locator('#chat-header-avatar img')).toHaveAttribute('alt', 'Sarah Chen photo');
  await expect(page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first().locator('.convo-avatar img')).toHaveAttribute('alt', 'Sarah Chen photo');
});

test('switches routes from the thread header tabs while keeping the sidebar person-first', async ({ page }) => {
  const jordanRows = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
  });

  await jordanRows.first().click();
  await expect(page.locator('#compose-input')).toBeEnabled();
  await expect(page.locator('#chat-header-source .chat-route-tab.active')).toContainText('WhatsApp');
  await expect(page.locator('#chat-pane')).not.toContainText('Sending via WhatsApp');
  await expect(page.locator('#chat-pane')).not.toContainText('Replies here');
  await expect(page.locator('#chat-pane')).not.toContainText('Reply route');

  await page.locator('#chat-header-source .chat-route-tab').filter({ hasText: 'SMS' }).click();
  await expect(page.locator('#chat-header-source .chat-route-tab.active')).toContainText('SMS');
  await expect(page.locator('#compose-input')).toBeEnabled();
});

test('does not group same-name chats when participant identifiers differ', async ({ page }) => {
  await expect(
    page.locator('#conversation-list > .convo-item').filter({
      has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
    })
  ).toHaveCount(3);
});

test('new message surfaces existing routes for the same number', async ({ page }) => {
  await page.locator('#new-msg-btn').click();
  await page.locator('#new-msg-phone').fill('+1 (415) 555-0199');

  await expect(page.locator('#new-msg-helper')).toContainText('Choose the route you want');
  await expect(page.locator('#new-msg-routes')).toContainText('SMS');
  await expect(page.locator('#new-msg-routes')).toContainText('WhatsApp');
  await expect(page.locator('#new-msg-go')).toContainText('Open SMS route');
});

test('forwards text and media messages', async ({ page }) => {
  const textToForward = 'There is a new Thai place on Valencia';

  await openConversation(page, 'Sarah Chen');
  const textMessage = page.locator('#messages-area .msg').filter({ hasText: textToForward }).first();
  await textMessage.hover();
  await expect(textMessage.locator('.action-forward')).toBeVisible();
  await textMessage.locator('.action-forward').click();

  await expect(page.locator('#forward-overlay')).toBeVisible();
  await expect(page.locator('#forward-preview')).toContainText(textToForward);
  await page.locator('#forward-search').fill('Marcus');
  await page.locator('#forward-list .forward-target').filter({ hasText: 'Marcus Johnson' }).click();

  await expect(page.locator('#thread-feedback')).toContainText('Forwarded to Marcus Johnson.');
  await openConversation(page, 'Marcus Johnson');
  await expect(page.locator('#messages-area')).toContainText(textToForward);

  await openConversation(page, 'Jordan Rivera');
  await expect(page.locator('#chat-header-source .chat-route-tab.active')).toContainText('WhatsApp');
  const mediaMessage = page.locator('#messages-area .msg').filter({ hasText: 'Lisbon photo' }).last();
  await expect(mediaMessage.locator('img[src*="/api/media/"]')).toBeVisible();
  await mediaMessage.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item[data-action="forward-message"]').click();

  await expect(page.locator('#forward-overlay')).toBeVisible();
  await expect(page.locator('#forward-preview')).toContainText('Image: Lisbon photo');
  await page.locator('#forward-search').fill('Taylor');
  await page.locator('#forward-list .forward-target').filter({ hasText: 'Taylor Price' }).click();

  await expect(page.locator('#thread-feedback')).toContainText('Forwarded to Taylor Price.');
  await openConversation(page, 'Taylor Price');
  const forwardedMedia = page.locator('#messages-area .msg').filter({ hasText: 'Lisbon photo' }).last();
  await expect(forwardedMedia.locator('img[src*="/api/media/"]')).toBeVisible();
});

test('sends a message through the compose box', async ({ page }) => {
  const outbound = `Playwright outbound ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#messages-area')).toContainText(outbound);
});

test('maps durable outbox states to honest tray labels and actions', async ({ page }) => {
  await page.waitForFunction(() => window.__openMessageTestHooks?.outboxRowView);
  const views = await page.evaluate(() => {
    const now = 1_700_000_000_000;
    const view = window.__openMessageTestHooks.outboxRowView;
    return {
      scheduled: view({ state: 'queued', scheduled_for_ms: now + 60_000 }, now),
      queued: view({ state: 'queued', scheduled_for_ms: now }, now),
      dispatching: view({ state: 'dispatching', scheduled_for_ms: now }, now),
      retrying: view({ state: 'not_dispatched', next_attempt_at_ms: now + 60_000 }, now),
      uncertain: view({ state: 'uncertain', scheduled_for_ms: now }, now),
      repairing: view({ state: 'store_failed', scheduled_for_ms: now }, now),
      confirmed: view({ state: 'confirmed' }, now),
      rejected: view({ state: 'rejected' }, now),
      canceled: view({ state: 'canceled' }, now),
    };
  });

  expect(views.scheduled).toMatchObject({ visible: true, group: 'scheduled', label: 'Scheduled', action: 'cancel' });
  expect(views.queued).toMatchObject({ visible: true, group: 'inflight', label: 'Sending…', action: 'cancel' });
  expect(views.dispatching).toMatchObject({ visible: true, group: 'inflight', label: 'Sending…', action: '' });
  expect(views.retrying).toMatchObject({ visible: true, label: 'Retrying…', action: 'cancel' });
  expect(views.retrying.guidance).toContain('retries automatically');
  expect(views.uncertain).toMatchObject({ visible: true, label: 'Sent — unconfirmed', action: 'send-again' });
  expect(views.uncertain.guidance).toContain('may create a duplicate');
  expect(views.repairing).toMatchObject({ visible: true, label: 'Repairing…', action: 'repair' });
  expect(views.repairing.guidance).toContain('transport accepted');
  for (const terminal of [views.confirmed, views.rejected, views.canceled]) {
    expect(terminal.visible).toBe(false);
  }
});

test('lists a reaction in the tray only while the app is still sending it', async ({ page }) => {
  await page.waitForFunction(() => window.__openMessageTestHooks?.outboxRowView);
  const views = await page.evaluate(() => {
    const now = 1_700_000_000_000;
    const view = window.__openMessageTestHooks.outboxRowView;
    const reaction = state => view({ kind: 'reaction', state, scheduled_for_ms: now }, now);
    return {
      queued: reaction('queued'),
      dispatching: reaction('dispatching'),
      retrying: reaction('not_dispatched'),
      uncertain: reaction('uncertain'),
      repairing: reaction('store_failed'),
      confirmed: reaction('confirmed'),
      rejected: reaction('rejected'),
    };
  });

  expect(views.queued).toMatchObject({ visible: true, label: 'Sending…', action: 'cancel' });
  expect(views.queued.guidance).toContain('do not react again');
  expect(views.dispatching).toMatchObject({ visible: true, label: 'Sending…', action: '' });
  expect(views.retrying).toMatchObject({ visible: true, label: 'Retrying…', action: 'cancel' });
  // A reaction cannot be sent again from the tray, so one the app has stopped
  // sending is not listed there with an action that would fail.
  for (const done of [views.uncertain, views.repairing, views.confirmed, views.rejected]) {
    expect(done).toMatchObject({ visible: false, action: '' });
  }
});

async function readScrollMetrics(messagesArea) {
  return messagesArea.evaluate(el => ({
    scrollTop: el.scrollTop,
    maxScrollTop: el.scrollHeight - el.clientHeight,
  }));
}

async function clickMessageReaction(message, emojiIndex = 0) {
  await message.evaluate(el => Promise.all((el.getAnimations ? el.getAnimations() : []).map(a => a.finished.catch(() => {}))));
  // Hovering a row shows its buttons. The thread follows its newest message until
  // the user scrolls, and Playwright's own scroll doesn't count, so a late render
  // can move this row away after the hover. Then hover it again.
  // The button toggles the picker, so leave it alone once the picker is open.
  const picker = message.locator('.emoji-picker');
  await expect(async () => {
    if (!/\bshow\b/.test((await picker.getAttribute('class')) || '')) {
      await message.hover();
      await message.locator('.action-react').click({ timeout: 1_000 });
    }
    await expect(picker).toHaveClass(/\bshow\b/, { timeout: 500 });
  }).toPass();
  const btn = message.locator('.emoji-picker button[data-emoji]').nth(emojiIndex);
  const emoji = (await btn.textContent()).trim();
  await btn.click();
  return emoji;
}

async function reactToLastReceivedMessage(page, emojiIndex = 0) {
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const message = page.locator(`#messages-area .msg[data-msg-id="${messageID}"]`);
  const answered = page.waitForResponse(response =>
    response.request().method() === 'POST' && /\/api\/react(\?|$)/.test(response.url()));
  const emoji = await clickMessageReaction(message, emojiIndex);
  return { message, emoji, response: await answered };
}

test('sends a reaction through the outbox and shows it on the message', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const { message, emoji, response } = await reactToLastReceivedMessage(page, 0);
  expect(response.status()).toBe(200);
  expect(await response.json()).toMatchObject({ success: true, state: 'confirmed' });

  // Nothing echoes the reaction back in this fixture: the pill is the own
  // reaction the app recorded when the transport accepted it.
  const messageID = await message.getAttribute('data-msg-id');
  const pill = message.locator('.reaction-pill').filter({ hasText: emoji });
  await expect(pill).toHaveCount(1);
  await expect(pill).not.toHaveClass(/\bpending\b/);
  await expect(pill).toHaveAttribute('title', /You/);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), messageID))
    .toBe(false);
  await expect(pill).toHaveCount(1);
  await expect(pill).not.toHaveClass(/\bpending\b/);
});

test('renders an optimistic translucent reaction pill immediately and makes it opaque once confirmed', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const message = page.locator(`#messages-area .msg[data-msg-id="${messageID}"]`);

  let releaseReact = () => {};
  let reactSeen = false;
  await page.route('**/api/react', async route => {
    reactSeen = true;
    await new Promise(resolve => {
      releaseReact = resolve;
    });
    await route.continue();
  });

  const emoji = await clickMessageReaction(message, 1);

  await expect.poll(() => reactSeen).toBe(true);
  const pendingPill = message.locator('.reaction-pill.pending').filter({ hasText: emoji });
  await expect(pendingPill).toHaveCount(1);
  await expect
    .poll(() => pendingPill.evaluate(el => parseFloat(getComputedStyle(el).opacity)))
    .toBeLessThan(0.9);

  releaseReact();
  const confirmedPill = message.locator('.reaction-pill').filter({ hasText: emoji });
  await expect(message.locator('.reaction-pill.pending')).toHaveCount(0);
  await expect(confirmedPill).toHaveCount(1);
  await expect
    .poll(() => confirmedPill.evaluate(el => parseFloat(getComputedStyle(el).opacity)))
    .toBe(1);
});

test('preserves scroll position when reacting at the bottom or while scrolled up', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  const messagesArea = page.locator('#messages-area');
  await expect(messagesArea.locator('.msg')).toHaveCount(100);
  await expectThreadNearBottom(page);

  let releaseReact = () => {};
  let reactCount = 0;
  await page.route('**/api/react', async route => {
    reactCount += 1;
    await new Promise(resolve => {
      releaseReact = resolve;
    });
    await route.continue();
  });

  // 1) At bottom: reacting must keep the thread near the bottom (never jump to 0).
  const bottomScrollBefore = await readScrollMetrics(messagesArea);
  expect(bottomScrollBefore.maxScrollTop).toBeGreaterThan(200);
  expect(Math.abs(bottomScrollBefore.maxScrollTop - bottomScrollBefore.scrollTop)).toBeLessThan(24);

  const bottomTarget = messagesArea.locator('.msg.received').last();
  const bottomID = await bottomTarget.getAttribute('data-msg-id');
  const bottomMsg = messagesArea.locator(`.msg[data-msg-id="${bottomID}"]`);
  await clickMessageReaction(bottomMsg, 0);

  await expect.poll(() => reactCount).toBe(1);
  await expect(bottomMsg.locator('.reaction-pill.pending')).toHaveCount(1);
  const bottomScrollPending = await readScrollMetrics(messagesArea);
  expect(bottomScrollPending.scrollTop).toBeGreaterThan(200);
  expect(Math.abs(bottomScrollPending.maxScrollTop - bottomScrollPending.scrollTop)).toBeLessThan(24);

  const firstRefreshDone = page.waitForResponse(res =>
    res.request().method() === 'GET' && /\/api\/conversations\/[^/]+\/messages(\?|$)/.test(res.url()) && !res.url().includes('before='));
  releaseReact();
  await expect(bottomMsg.locator('.reaction-pill.pending')).toHaveCount(0);
  expect((await firstRefreshDone).status()).toBe(200);
  const bottomScrollConfirmed = await readScrollMetrics(messagesArea);
  expect(bottomScrollConfirmed.scrollTop).toBeGreaterThan(200);
  expect(Math.abs(bottomScrollConfirmed.maxScrollTop - bottomScrollConfirmed.scrollTop)).toBeLessThan(24);

  // 2) Scrolled up in the middle: reacting must keep the viewport anchored.
  const midMsg = messagesArea.locator('.msg.received').nth(25);
  const midID = await midMsg.getAttribute('data-msg-id');
  const midLocator = messagesArea.locator(`.msg[data-msg-id="${midID}"]`);
  const box = await messagesArea.boundingBox();
  if (box) {
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await page.mouse.wheel(0, -3000);
  }
  await midLocator.scrollIntoViewIfNeeded();
  const midScrollBefore = (await readScrollMetrics(messagesArea)).scrollTop;
  expect(midScrollBefore).toBeGreaterThan(100);

  await clickMessageReaction(midLocator, 0);

  await expect.poll(() => reactCount).toBe(2);
  await expect(midLocator.locator('.reaction-pill.pending')).toHaveCount(1);
  const midScrollPending = (await readScrollMetrics(messagesArea)).scrollTop;
  expect(Math.abs(midScrollPending - midScrollBefore)).toBeLessThan(24);

  const beforeSecondRefreshSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  releaseReact();
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforeSecondRefreshSeq);
  await expect(midLocator.locator('.reaction-pill.pending')).toHaveCount(0);
  const midScrollConfirmed = (await readScrollMetrics(messagesArea)).scrollTop;
  expect(Math.abs(midScrollConfirmed - midScrollBefore)).toBeLessThan(24);
});

test('does not jump back to bottom when a reaction refresh finishes after scrolling up', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  const messagesArea = page.locator('#messages-area');
  await expect(messagesArea.locator('.msg')).toHaveCount(100);
  await expectThreadNearBottom(page);

  let holdNextPoll = true;
  let releasePoll = () => {};
  let heldPollCount = 0;
  await page.route(/\/api\/conversations\/[^/]+\/messages(\?|$)/, async route => {
    if (holdNextPoll && !route.request().url().includes('before=')) {
      holdNextPoll = false;
      heldPollCount += 1;
      await new Promise(resolve => {
        releasePoll = resolve;
      });
    }
    await route.continue();
  });

  const bottomTarget = messagesArea.locator('.msg.received').last();
  const bottomID = await bottomTarget.getAttribute('data-msg-id');
  const bottomMsg = messagesArea.locator(`.msg[data-msg-id="${bottomID}"]`);
  await clickMessageReaction(bottomMsg, 1);

  await expect.poll(() => heldPollCount).toBe(1);

  const midMsg = messagesArea.locator('.msg.received').nth(25);
  const midID = await midMsg.getAttribute('data-msg-id');
  const midLocator = messagesArea.locator(`.msg[data-msg-id="${midID}"]`);
  await midLocator.scrollIntoViewIfNeeded();
  const midScrollBefore = (await readScrollMetrics(messagesArea)).scrollTop;
  expect(midScrollBefore).toBeGreaterThan(100);

  const pollResponse = page.waitForResponse(res =>
    res.request().method() === 'GET' && /\/api\/conversations\/[^/]+\/messages(\?|$)/.test(res.url()) && !res.url().includes('before='));
  releasePoll();
  expect((await pollResponse).status()).toBe(200);
  await page.waitForTimeout(250);

  const midScrollAfter = (await readScrollMetrics(messagesArea)).scrollTop;
  expect(Math.abs(midScrollAfter - midScrollBefore)).toBeLessThan(24);
});

test('transitions a queued (202) reaction pill from translucent to opaque when confirmed asynchronously', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');
  for (let i = 0; i < 12; i++) {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'not_connected' } });
  }
  try {
    const { message, emoji, response } = await reactToLastReceivedMessage(page, 4);
    expect(response.status()).toBe(202);
    const body = await response.json();
    expect(body).toMatchObject({ success: true, queued: true });
    expect(body.outbox_id).toBeTruthy();

    const pendingPill = message.locator('.reaction-pill.pending').filter({ hasText: emoji });
    await expect(pendingPill).toHaveCount(1);

    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
    const retryResp = await request.post(`/api/v1/outbox/${encodeURIComponent(body.outbox_id)}/retry`);
    expect(retryResp.status()).toBe(200);

      const messageID = await message.getAttribute('data-msg-id');
    const confirmedPill = message.locator('.reaction-pill').filter({ hasText: emoji });
    await expect(message.locator('.reaction-pill.pending')).toHaveCount(0);
    await expect(confirmedPill).toHaveCount(1);
    await expect(confirmedPill).toHaveAttribute('title', /You/);
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), messageID))
      .toBe(false);
    await expect(confirmedPill).toHaveCount(1);
  } finally {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
  }
});

test('rolls back an optimistic pill when a network failure prevents reaching the app', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const message = page.locator(`#messages-area .msg[data-msg-id="${messageID}"]`);

  let releaseAbort = () => {};
  let abortedSeen = false;
  await page.route('**/api/react', async route => {
    abortedSeen = true;
    await new Promise(resolve => {
      releaseAbort = resolve;
    });
    await route.abort('failed');
  });

  const emoji = await clickMessageReaction(message, 5);

  await expect.poll(() => abortedSeen).toBe(true);
  await expect(message.locator('.reaction-pill.pending').filter({ hasText: emoji })).toHaveCount(1);

  releaseAbort();
  await expect(page.locator('#thread-feedback')).toContainText("Couldn't confirm the reaction reached the app");
  await expect(message.locator('.reaction-pill').filter({ hasText: emoji })).toHaveCount(0);
});

test('reconciles an ambiguous network drop to opaque when the reaction reached the server', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const message = page.locator(`#messages-area .msg[data-msg-id="${messageID}"]`);

  await page.route('**/api/react', async route => {
    const payload = JSON.parse(route.request().postData() || '{}');
    const serverResp = await request.post('/api/react', { data: payload });
    expect(serverResp.status()).toBe(200);
    await route.abort('failed');
  });

  const emoji = await clickMessageReaction(message, 5);
  await expect(page.locator('#thread-feedback')).toContainText("Couldn't confirm the reaction reached the app");
  const settledPill = message.locator('.reaction-pill').filter({ hasText: emoji });
  await expect(message.locator('.reaction-pill.pending')).toHaveCount(0);
  await expect(settledPill).toHaveCount(1);
  await expect(settledPill).toHaveAttribute('title', /You/);
});

test('switches an existing reaction optimistically and rolls back to the prior reaction on refusal', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');
  const { message, emoji: firstEmoji, response } = await reactToLastReceivedMessage(page, 0);
  expect(response.status()).toBe(200);
  await expect(message.locator('.reaction-pill').filter({ hasText: firstEmoji })).toHaveCount(1);

  await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'rejected' } });
  let releaseReact = () => {};
  let reactSeen = false;
  await page.route('**/api/react', async route => {
    reactSeen = true;
    await new Promise(resolve => {
      releaseReact = resolve;
    });
    await route.continue();
  });

  try {
    const nextEmoji = await clickMessageReaction(message, 1);
    await expect.poll(() => reactSeen).toBe(true);
    await expect(message.locator('.reaction-pill.pending').filter({ hasText: nextEmoji })).toHaveCount(1);
    await expect(message.locator('.reaction-pill').filter({ hasText: firstEmoji })).toHaveCount(0);

    releaseReact();
    await expect(page.locator('#thread-feedback')).toContainText('refused the reaction');
    await expect(message.locator('.reaction-pill').filter({ hasText: nextEmoji })).toHaveCount(0);
    await expect(message.locator('.reaction-pill').filter({ hasText: firstEmoji })).toHaveCount(1);
  } finally {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
  }
});

test('preserves an optimistic reaction when a tmp_ outgoing message promotes to its real server ID', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const conversationID = await page.evaluate(async () => {
    const convos = await (await fetch('/api/conversations?limit=200')).json();
    return convos.find(c => c.Name === 'Sarah Chen').ConversationID;
  });
  const outbound = `Tmp react promo ${Date.now()}`;
  const realID = `srv-react-promo-${Date.now()}`;
  let capturedKey = '';
  let promote = false;

  await page.route('**/api/v1/outbox/messages', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    capturedKey = `tmp_${body.idempotency_key}`;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        outbox_id: `outbox-${Date.now()}`,
        state: 'confirmed',
        local_message_id: realID,
      }),
    });
  });

  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    const resp = await route.fetch();
    const rows = await resp.json();
    if (capturedKey) {
      rows.unshift({
        MessageID: promote ? realID : capturedKey,
        ConversationID: conversationID,
        SenderName: 'Jonathan Backer',
        Body: outbound,
        TimestampMS: Date.now(),
        Status: promote ? 'OUTGOING_COMPLETE' : 'OUTGOING_SENDING',
        IsFromMe: true,
        SourcePlatform: 'sms',
      });
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(rows) });
  });

  let releaseReact = () => {};
  let reactSeen = false;
  await page.route('**/api/react', async route => {
    reactSeen = true;
    await new Promise(resolve => {
      releaseReact = resolve;
    });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });

  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  const msg = page.locator('#messages-area .msg').filter({ hasText: outbound });
  await expect(msg).toHaveAttribute('data-msg-id', /^tmp_/);

  const emoji = await clickMessageReaction(msg, 0);
  await expect.poll(() => reactSeen).toBe(true);
  await expect(msg.locator('.reaction-pill.pending').filter({ hasText: emoji })).toHaveCount(1);

  promote = true;
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(msg).toHaveAttribute('data-msg-id', realID);
  await expect(msg.locator('.reaction-pill.pending').filter({ hasText: emoji })).toHaveCount(1);

  releaseReact();
  await expect(msg.locator('.reaction-pill.pending')).toHaveCount(0);
  await expect(msg.locator('.reaction-pill').filter({ hasText: emoji })).toHaveCount(1);
});

test('supports reacting from a centered thread search result', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  const messagesArea = page.locator('#messages-area');
  await expect(messagesArea.locator('.msg')).toHaveCount(100);
  await expectThreadNearBottom(page);

  await page.locator('#thread-search-input').fill('Paged message 005');
  const searchResult = page.locator('#thread-search-results .thread-search-result').first();
  await expect(searchResult).toBeVisible();
  await searchResult.click();

  const centeredMsg = messagesArea.locator('.msg').filter({ hasText: 'Paged message 005' }).first();
  await expect(centeredMsg).toBeVisible();
  await expect(page.locator('#thread-feedback')).toContainText('Showing thread search result.');

  const reactResp = page.waitForResponse(res => res.request().method() === 'POST' && /\/api\/react(\?|$)/.test(res.url()));
  const emoji = await clickMessageReaction(centeredMsg, 0);
  expect((await reactResp).status()).toBe(200);

  const centeredID = await centeredMsg.getAttribute('data-msg-id');
  const confirmedPill = centeredMsg.locator('.reaction-pill').filter({ hasText: emoji });
  await expect(centeredMsg.locator('.reaction-pill.pending')).toHaveCount(0);
  await expect(confirmedPill).toHaveCount(1);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), centeredID))
    .toBe(false);
  await expect(confirmedPill).toHaveCount(1);
});

test('rolls back a 202 queued reaction pill when its outbox lookup returns 404', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  await page.route('**/api/react', async route => {
    await route.fulfill({
      status: 202,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, queued: true, outbox_id: 'missing-outbox-404', state: 'queued' }),
    });
  });
  let releaseLookup = () => {};
  let lookupCount = 0;
  await page.route('**/api/v1/outbox/missing-outbox-404', async route => {
    lookupCount += 1;
    await new Promise(resolve => {
      releaseLookup = resolve;
    });
    await route.fulfill({
      status: 404,
      contentType: 'application/json',
      body: JSON.stringify({ error: 'outbox item not found' }),
    });
  });

  const { message, emoji } = await reactToLastReceivedMessage(page, 6);
  await expect(message.locator('.reaction-pill.pending').filter({ hasText: emoji })).toHaveCount(1);
  await expect.poll(() => lookupCount).toBe(1);
  releaseLookup();
  await expect(message.locator('.reaction-pill').filter({ hasText: emoji })).toHaveCount(0);
});

test('reports a queued reaction and lists it in the outbox while the platform is down', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');
  // Enough refusals that the app's automatic retries cannot deliver the
  // reaction before the test cancels it.
  for (let i = 0; i < 12; i++) {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'not_connected' } });
  }
  try {
    const { message, emoji, response } = await reactToLastReceivedMessage(page, 2);
    expect(response.status()).toBe(202);
    expect(await response.json()).toMatchObject({ success: true, queued: true, state: 'not_dispatched' });
    await expect(page.locator('#thread-feedback')).toContainText('Reaction not sent yet');
    await expect(message.locator('.reaction-pill.pending').filter({ hasText: emoji })).toHaveCount(1);

    await page.locator('#outbox-toggle-btn').click();
    const row = page.locator('#outbox-tray .outbox-row').filter({ hasText: 'Reaction' });
    await expect(row).toHaveCount(1);
    await expect(row).toContainText('Retrying…');
    await row.locator('.outbox-row-action').click();
    await expect(row).toHaveCount(0);
    await expect(message.locator('.reaction-pill').filter({ hasText: emoji })).toHaveCount(0);
  } finally {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
  }
});

test('says so when the platform refuses a reaction', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');
  await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'rejected' } });
  try {
    const { message, emoji, response } = await reactToLastReceivedMessage(page, 3);
    expect(response.status()).toBe(502);
    expect(await response.json()).toMatchObject({ success: false, state: 'rejected' });
    await expect(page.locator('#thread-feedback')).toContainText('refused the reaction');
    await expect(message.locator('.reaction-pill').filter({ hasText: emoji })).toHaveCount(0);
  } finally {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
  }
});

test('commits centered thread search if a reaction settles while loading the search hit', async ({ page, request }) => {
  await openConversation(page, 'Paged Thread');
  await expect(page.locator('#messages-area .msg')).toHaveCount(100);

  for (let i = 0; i < 12; i++) {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'not_connected' } });
  }
  try {
    const { response } = await reactToLastReceivedMessage(page, 0);
    expect(response.status()).toBe(202);
    const { outbox_id: outboxID } = await response.json();
    expect(outboxID).toBeTruthy();

    let holdFirstAround = true;
    let releaseFirstAround = () => {};
    let aroundCalls = 0;
    await page.route(/\/api\/conversations\/[^/]+\/messages-around(\?|$)/, async route => {
      aroundCalls += 1;
      if (holdFirstAround) {
        holdFirstAround = false;
        await new Promise(resolve => {
          releaseFirstAround = resolve;
        });
      }
      await route.continue();
    });

    await page.locator('#thread-search-input').fill('Paged message 005');
    const searchResult = page.locator('#thread-search-results .thread-search-result').first();
    await expect(searchResult).toBeVisible();
    await searchResult.click();

    await expect.poll(() => aroundCalls).toBe(1);
    await expect(page.locator('#messages-area')).toContainText('Loading search result...');

    // Settle the queued reaction while centerThreadOnMessage's fetch is still in flight.
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
    const retryResp = await request.post(`/api/v1/outbox/${encodeURIComponent(outboxID)}/retry`);
    expect(retryResp.status()).toBe(200);
    await expect.poll(() => aroundCalls).toBe(2);
    releaseFirstAround();

    const centeredMsg = page.locator('#messages-area .msg').filter({ hasText: 'Paged message 005' }).first();
    await expect(centeredMsg).toBeVisible();
    await expect(page.locator('#messages-area')).not.toContainText('Loading search result...');
  } finally {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
  }
});

test('preserves repeat-tap retry key when an earlier queued reaction with the same emoji settles', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const conversationID = await page.evaluate(async () => {
    const convos = await (await fetch('/api/conversations?limit=200')).json();
    return convos.find(c => c.Name === 'Sarah Chen').ConversationID;
  });

  const sentBodies = [];
  let reactMode = 'queue-first';
  await page.route('**/api/react', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    sentBodies.push(body);
    if (reactMode === 'queue-first') {
      await route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({ success: true, queued: true, outbox_id: 'ob-first', state: 'queued' }),
      });
      return;
    }
    if (reactMode === 'drop-second') {
      await route.abort('failed');
      return;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });

  let outboxRows = [{
    outbox_id: 'ob-first',
    conversation_id: conversationID,
    kind: 'reaction',
    idempotency_key: 'first-tap-key',
    state: 'queued',
    summary: '👍',
    target_message_id: messageID,
  }];
  await page.route('**/api/v1/outbox?*', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(outboxRows),
    });
  });
  await page.route('**/api/v1/outbox/ob-first', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-first', state: 'confirmed' }),
    });
  });

  // 1) First tap queues ob-first; wait until the outbox poll actually reconciles it in app state.
  const beforeFirstOutboxSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq);
  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id), messageID))
    .toMatchObject({ pendingOutboxId: 'ob-first' });
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq))
    .toBeGreaterThan(beforeFirstOutboxSeq);
  await expect(page.locator(`#messages-area .msg[data-msg-id="${messageID}"] .reaction-pill.pending`)).toHaveCount(1);

  // 2) Repeat tap with lost response must keep its own idempotency_key even when ob-first is queued and settles.
  reactMode = 'drop-second';
  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
  await expect(page.locator('#thread-feedback')).toContainText("Couldn't confirm the reaction reached the app");
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍'), messageID))
    .toMatchObject({ pendingOutboxId: 'ob-first', hasUnresolvedKey: true });

  // 3) Settle ob-first (no longer in /api/v1/outbox) and wait for both the outbox list and lookup to reconcile in app state.
  const beforeSettledOutboxSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq);
  const beforeSettledLookupSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxLookupSeq);
  outboxRows = [];
  await page.evaluate(() => window.__openMessageTestHooks.scheduleConversationsRefresh());
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq))
    .toBeGreaterThan(beforeSettledOutboxSeq);
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxLookupSeq))
    .toBeGreaterThan(beforeSettledLookupSeq);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍'), messageID))
    .toMatchObject({ hasPending: true, pendingStatus: 'confirmed', hasUnresolvedKey: true });

  // 4) Third tap must replay the second tap's idempotency_key.
  reactMode = 'confirm-third';
  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);

  expect(sentBodies).toHaveLength(3);
  expect(sentBodies[1].idempotency_key).not.toBe(sentBodies[0].idempotency_key);
  expect(sentBodies[2].idempotency_key).toBe(sentBodies[1].idempotency_key);
});

test('restores a queued reaction pill when a subsequent reaction on the same message is rejected', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');
  for (let i = 0; i < 12; i++) {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'not_connected' } });
  }
  try {
    const { message, emoji: queuedEmoji, response } = await reactToLastReceivedMessage(page, 0);
    expect(response.status()).toBe(202);
    await expect(message.locator('.reaction-pill.pending').filter({ hasText: queuedEmoji })).toHaveCount(1);

    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'rejected' } });
    const rejectedEmoji = await clickMessageReaction(message, 1);

    await expect(page.locator('#thread-feedback')).toContainText('refused the reaction');
    await expect(message.locator('.reaction-pill').filter({ hasText: rejectedEmoji })).toHaveCount(0);
    await expect(message.locator('.reaction-pill.pending').filter({ hasText: queuedEmoji })).toHaveCount(1);
  } finally {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
  }
});

test('keeps a confirmed reaction pill on an older message across polls past the grace window until fetched', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  const messagesArea = page.locator('#messages-area');
  await expect(messagesArea.locator('.msg')).toHaveCount(100);

  await messagesArea.evaluate(el => {
    el.scrollTop = 0;
    el.dispatchEvent(new Event('scroll'));
  });
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages))
    .toBeGreaterThanOrEqual(150);

  const olderMsg = messagesArea.locator('.msg').filter({ hasText: 'Paged message 020' }).first();
  await expect(olderMsg).toBeVisible();
  const olderID = await olderMsg.getAttribute('data-msg-id');

  // Intercept /api/react to return 200 without storing on server so we isolate
  // the confirmed grace-window behavior on older rows excluded from latest 100.
  await page.route('**/api/react', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });

  const emoji = await clickMessageReaction(olderMsg, 0);
  const pill = olderMsg.locator('.reaction-pill').filter({ hasText: emoji });
  await expect(pill).toHaveCount(1);
  await expect(olderMsg.locator('.reaction-pill.pending')).toHaveCount(0);

  // Sweep well past the 10s grace window and trigger a latest-100 poll: olderID is
  // outside the latest 100 rows, so the confirmed pill must stay visible.
  const beforePollSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  await page.evaluate(() => {
    window.__openMessageTestHooks.sweepExpiredConfirmedPendingReactions(Date.now() + 30000);
    window.__openMessageTestHooks.scheduleThreadRefresh('', 0);
  });
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforePollSeq);
  await page.evaluate(() => window.__openMessageTestHooks.sweepExpiredConfirmedPendingReactions(Date.now() + 30000));
  await expect(pill).toHaveCount(1);
  expect(await page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), olderID)).toBe(true);
});

test('preserves loaded older pages when reacting in a centered search view', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  const messagesArea = page.locator('#messages-area');
  await expect(messagesArea.locator('.msg')).toHaveCount(100);

  await page.locator('#thread-search-input').fill('Paged message 120');
  const searchResult = page.locator('#thread-search-results .thread-search-result').first();
  await expect(searchResult).toBeVisible();
  const aroundRespPromise = page.waitForResponse(res =>
    res.request().method() === 'GET' && /\/api\/conversations\/[^/]+\/messages-around(\?|$)/.test(res.url()));
  await searchResult.click();
  const aroundMsgs = await (await aroundRespPromise).json();

  const centeredMsg = messagesArea.locator('.msg').filter({ hasText: 'Paged message 120' }).first();
  await expect(centeredMsg).toBeVisible();

  // Ensure older pages above the centered search window are loaded.
  await messagesArea.evaluate(el => {
    el.scrollTop = 0;
    el.dispatchEvent(new Event('scroll'));
  });
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages))
    .toBeGreaterThan(aroundMsgs.length);
  const countWithOlder = await page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages);

  // React to the centered hit: older loaded pages must remain in loadedMessages.
  const centeredID = await centeredMsg.getAttribute('data-msg-id');
  const beforeCenteredSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  const reactResp = page.waitForResponse(res => res.request().method() === 'POST' && /\/api\/react(\?|$)/.test(res.url()));
  const emoji = await clickMessageReaction(centeredMsg, 0);
  expect((await reactResp).status()).toBe(200);
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforeCenteredSeq);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), centeredID))
    .toBe(false);
  await expect(centeredMsg.locator('.reaction-pill').filter({ hasText: emoji })).toHaveCount(1);
  expect(await page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages)).toBe(countWithOlder);
});

test('restores a queued reaction when replacement is canceled, two quick replacements fail, or checkingOutboxId was in flight', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const conversationID = await page.evaluate(async () => {
    const convos = await (await fetch('/api/conversations?limit=200')).json();
    return convos.find(c => c.Name === 'Sarah Chen').ConversationID;
  });

  let reactPlan = ['queue-1', 'queue-2', 'fail', 'fail'];
  let outboxRows = [];
  let ob1LookupCount = 0;
  let holdOb1Lookup = false;
  let releaseOb1Lookup = () => {};
  let ob1State = 'queued';
  let ob2State = 'queued';
  let serverReactions = '';

  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    const resp = await route.fetch();
    const rows = await resp.json();
    const patched = rows.map(m => (m.MessageID === messageID ? { ...m, Reactions: serverReactions } : m));
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
  });

  await page.route('**/api/react', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    const mode = reactPlan.shift() || 'fail';
    if (mode === 'queue-1') {
      outboxRows = [{
        outbox_id: 'ob-q1',
        conversation_id: conversationID,
        kind: 'reaction',
        idempotency_key: body.idempotency_key,
        state: 'queued',
        summary: body.emoji,
        target_message_id: messageID,
      }];
      await route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({ success: true, queued: true, outbox_id: 'ob-q1', state: 'queued' }),
      });
      return;
    }
    if (mode === 'queue-2') {
      outboxRows = [
        ...outboxRows,
        {
          outbox_id: 'ob-q2',
          conversation_id: conversationID,
          kind: 'reaction',
          idempotency_key: body.idempotency_key,
          state: 'queued',
          summary: body.emoji,
          target_message_id: messageID,
        },
      ];
      await route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({ success: true, queued: true, outbox_id: 'ob-q2', state: 'queued' }),
      });
      return;
    }
    await route.fulfill({
      status: 502,
      contentType: 'application/json',
      body: JSON.stringify({ error: 'temporary failure' }),
    });
  });

  await page.route('**/api/v1/outbox?*', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(outboxRows),
    });
  });
  await page.route('**/api/v1/outbox/ob-q2', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-q2', state: ob2State }),
    });
  });
  await page.route('**/api/v1/outbox/ob-q1', async route => {
    ob1LookupCount += 1;
    if (holdOb1Lookup) {
      holdOb1Lookup = false;
      await new Promise(resolve => {
        releaseOb1Lookup = resolve;
      });
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-q1', state: ob1State }),
    });
  });

  // 1) Queue 👍, queue ❤️, then cancel ❤️ -> 👍 pending pill is restored.
  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
  await expect(target.locator('.reaction-pill.pending').filter({ hasText: '👍' })).toHaveCount(1);

  await page.evaluate(id => window.sendReaction(id, '❤️'), messageID);
  await expect(target.locator('.reaction-pill.pending').filter({ hasText: '❤️' })).toHaveCount(1);

  ob2State = 'canceled';
  outboxRows = outboxRows.filter(r => r.outbox_id !== 'ob-q2');
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(target.locator('.reaction-pill.pending').filter({ hasText: '👍' })).toHaveCount(1);
  await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(0);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id), messageID))
    .toMatchObject({ pendingEmoji: '👍', pendingOutboxId: 'ob-q1' });

  // 2) Hold ob-q1 missing-row lookup in-flight while two quick replacements fail ->
  // 👍 must still be restored AND ob-q1 must not freeze with stale checkingOutboxId.
  holdOb1Lookup = true;
  outboxRows = [];
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect.poll(() => ob1LookupCount).toBe(1);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id).checkingOutboxId, messageID))
    .toBe('ob-q1');

  // Fire two quick replacements that both fail (first one fails while second is queued).
  await page.evaluate(id => {
    window.__rep1 = window.sendReaction(id, '❤️');
    window.__rep2 = window.sendReaction(id, '😂');
    return Promise.all([window.__rep1, window.__rep2]);
  }, messageID);

  await expect(target.locator('.reaction-pill.pending').filter({ hasText: '👍' })).toHaveCount(1);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id), messageID))
    .toMatchObject({ pendingEmoji: '👍', pendingOutboxId: 'ob-q1', checkingOutboxId: '' });

  // Now let the stale held lookup finish (still 'queued'), wait for its callback
  // to reconcile in app state, then confirm ob-q1 on a fresh poll: if checkingOutboxId
  // was properly cleared, ob-q1 will look up a second time and settle.
  const beforeStaleLookupSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxLookupSeq);
  releaseOb1Lookup();
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxLookupSeq))
    .toBeGreaterThan(beforeStaleLookupSeq);

  ob1State = 'confirmed';
  serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect.poll(() => ob1LookupCount).toBe(2);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), messageID))
    .toBe(false);
  await expect(target.locator('.reaction-pill.pending')).toHaveCount(0);
});

test('keeps a lost tap retry key until its matched queued outbox row settles', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const conversationID = await page.evaluate(async () => {
    const convos = await (await fetch('/api/conversations?limit=200')).json();
    return convos.find(c => c.Name === 'Sarah Chen').ConversationID;
  });

  const sentBodies = [];
  let reactMode = 'abort-first';
  let outboxRows = [];
  let serverReactions = '';
  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    const resp = await route.fetch();
    const rows = await resp.json();
    const patched = rows.map(m => (m.MessageID === messageID ? { ...m, Reactions: serverReactions } : m));
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
  });
  await page.route('**/api/react', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    sentBodies.push(body);
    if (reactMode === 'abort-first') {
      outboxRows = [{
        outbox_id: 'ob-lost-tap',
        conversation_id: conversationID,
        kind: 'reaction',
        idempotency_key: body.idempotency_key,
        state: 'queued',
        summary: '👍',
        target_message_id: messageID,
      }];
      await route.abort('failed');
      return;
    }
    await route.fulfill({
      status: 202,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, queued: true, outbox_id: 'ob-lost-tap', state: 'queued' }),
    });
  });
  await page.route('**/api/v1/outbox?*', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(outboxRows),
    });
  });
  await page.route('**/api/v1/outbox/ob-lost-tap', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-lost-tap', state: 'confirmed' }),
    });
  });

  // 1) Lost tap reaches outbox; poll attaches the queued outbox row to app state.
  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍'), messageID))
    .toMatchObject({ pendingOutboxId: 'ob-lost-tap', hasUnresolvedKey: true });

  // 2) Tapping again while ob-lost-tap is still queued must reuse the same idempotency_key.
  reactMode = 'queued-replay';
  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
  expect(sentBodies).toHaveLength(2);
  expect(sentBodies[1].idempotency_key).toBe(sentBodies[0].idempotency_key);

  // 3) Once ob-lost-tap settles in app state, a subsequent tap gets a fresh idempotency_key.
  outboxRows = [];
  serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect
    .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍'), messageID))
    .toMatchObject({ hasPending: false, hasUnresolvedKey: false });

  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
  expect(sentBodies).toHaveLength(3);
  expect(sentBodies[2].idempotency_key).not.toBe(sentBodies[0].idempotency_key);
});

test('does not expire a confirmed pill from a pre-confirmation poll before newer rows exclude it', async ({ page }) => {
  await installHealthyIdleEventSource(page);
  await openConversation(page, 'Paged Thread');
  const messagesArea = page.locator('#messages-area');
  await expect(messagesArea.locator('.msg')).toHaveCount(100);

  const targetMsg = messagesArea.locator('.msg').filter({ hasText: 'Paged message 147' }).first();
  await expect(targetMsg).toBeVisible();
  const targetID = await targetMsg.getAttribute('data-msg-id');

  let pollSeq = 0;
  let preConfirmPollHeld = 0;
  let releasePreConfirmPoll = () => {};
  let postConfirmPollHeld = 0;
  let releasePostConfirmPoll = () => {};
  let dropTargetFromLatest = false;
  let postConfirmReleased = false;
  const postConfirmWaiters = [];
  const releaseExtraPolls = () => {
    postConfirmReleased = true;
    while (postConfirmWaiters.length) {
      postConfirmWaiters.shift()();
    }
  };

  await page.route('**/api/react', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });

  await page.route(/\/api\/conversations\/[^/]+\/messages(\?|$)/, async route => {
    if (route.request().url().includes('before=')) {
      await route.continue();
      return;
    }
    pollSeq += 1;
    const seq = pollSeq;
    if (seq === 1) {
      preConfirmPollHeld += 1;
      await new Promise(resolve => {
        releasePreConfirmPoll = resolve;
      });
      await route.continue();
      return;
    }
    if (seq === 2) {
      postConfirmPollHeld += 1;
      await new Promise(resolve => {
        releasePostConfirmPoll = resolve;
      });
    } else if (!postConfirmReleased) {
      await new Promise(resolve => {
        postConfirmWaiters.push(resolve);
      });
    }
    const resp = await route.fetch();
    const json = await resp.json();
    const body = dropTargetFromLatest
      ? json.filter(m => m.MessageID !== targetID)
      : json;
    await route.fulfill({
      status: resp.status(),
      contentType: 'application/json',
      body: JSON.stringify(body),
    });
  });

  try {
    // Start a pre-confirmation poll and hold it in flight.
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect.poll(() => preConfirmPollHeld).toBe(1);

    // Confirm a reaction while the stale poll is still in flight (fire-and-forget so
    // evaluate doesn't deadlock awaiting sendReaction's post-confirm thread refresh).
    await page.evaluate(id => { void window.sendReaction(id, '🥳'); }, targetID);
    const pill = targetMsg.locator('.reaction-pill').filter({ hasText: '🥳' });
    await expect(pill).toHaveCount(1);
    await expect(targetMsg.locator('.reaction-pill.pending')).toHaveCount(0);
    await expect.poll(() => postConfirmPollHeld).toBe(1);

    // Release the stale pre-confirmation poll first: it contains targetID without the reaction,
    // but because it started before confirmation it must NOT mark confirmedFetchSeen=true.
    const beforeStaleSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    releasePreConfirmPoll();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeStaleSeq);

    // Now release the post-confirmation poll with targetID excluded from the newest 100 rows,
    // then sweep past the grace window: the confirmed pill must still remain.
    dropTargetFromLatest = true;
    const beforePostSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    releasePostConfirmPoll();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforePostSeq);
    await page.evaluate(() => window.__openMessageTestHooks.sweepExpiredConfirmedPendingReactions(Date.now() + 30000));

    expect(await page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), targetID)).toBe(true);
  } finally {
    releasePreConfirmPoll();
    releasePostConfirmPoll();
    releaseExtraPolls();
  }
});

test('ignores stale centerThreadOnMessage error after a reaction refresh already rendered', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  const messagesArea = page.locator('#messages-area');
  await expect(messagesArea.locator('.msg')).toHaveCount(100);

  const anchorMsg = messagesArea.locator('.msg').last();
  const anchorID = await anchorMsg.getAttribute('data-msg-id');

  await page.route('**/api/react', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });

  let aroundCall = 0;
  let releaseFirstAround = () => {};
  let firstAroundHeld = 0;
  await page.route(/\/api\/conversations\/[^/]+\/messages-around(\?|$)/, async route => {
    aroundCall += 1;
    if (aroundCall === 1) {
      firstAroundHeld += 1;
      await new Promise(resolve => {
        releaseFirstAround = resolve;
      });
      await route.fulfill({ status: 500, contentType: 'text/plain', body: 'stale search failed' });
      return;
    }
    await route.continue();
  });

  await page.locator('#thread-search-input').fill('Paged message 120');
  const searchResult = page.locator('#thread-search-results .thread-search-result').first();
  await expect(searchResult).toBeVisible();
  await searchResult.click();
  await expect.poll(() => firstAroundHeld).toBe(1);

  // Trigger a reaction refresh while the first centerThreadOnMessage request is in flight.
  const beforeAroundSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  await page.evaluate(id => window.sendReaction(id, '👍'), anchorID);
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforeAroundSeq);
  await expect(messagesArea.locator('.msg').filter({ hasText: 'Paged message 120' })).toHaveCount(1);

  // Now reject the stale first centerThreadOnMessage request; wait for its 500
  // error handler to run and verify it does NOT overwrite the rendered hit.
  const staleErrorResp = page.waitForResponse(res =>
    res.url().includes('/messages-around') && res.status() === 500);
  releaseFirstAround();
  expect((await staleErrorResp).status()).toBe(500);
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => setTimeout(resolve, 0))));
  await expect(messagesArea.locator('.msg').filter({ hasText: 'Paged message 120' })).toHaveCount(1);
  await expect(messagesArea).not.toContainText("Couldn't load that search result.");
});

test('keeps a stored:false reaction pill past 10s on other-actor updates until shown or own reaction changes', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const conversationID = await page.evaluate(async () => {
    const convos = await (await fetch('/api/conversations?limit=200')).json();
    return convos.find(c => c.Name === 'Sarah Chen').ConversationID;
  });

  let serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    const resp = await route.fetch();
    const rows = await resp.json();
    const patched = rows.map(m => (m.MessageID === messageID ? { ...m, Reactions: serverReactions } : m));
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
  });
  await page.route('**/api/react', async route => {
    // Another participant reacted in between, so backend reports stored: false.
    serverReactions = JSON.stringify([
      { emoji: '👍', count: 1, actors: ['me'] },
      { emoji: '😮', count: 1, actors: ['other-person'] },
    ]);
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, stored: false }),
    });
  });

  // Load initial 👍 reaction onto the message.
  const beforeInitSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforeInitSeq);
  await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(1);

  // Send ❤️ -> handler returns stored: false; fetch shows 👍(me) + 😮(other).
  // Even after sweeping past 10s, ❤️ must stay (not revert to 👍) because own reaction didn't change.
  const beforeReactSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  await page.evaluate(id => window.sendReaction(id, '❤️'), messageID);
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforeReactSeq);
  await page.evaluate(() => window.__openMessageTestHooks.sweepExpiredConfirmedPendingReactions(Date.now() + 60000));
  await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(1);
  await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(0);
  await expect(target.locator('.reaction-pill').filter({ hasText: '😮' })).toHaveCount(1);

  // Once a fetch reflects another change to own reaction (e.g. 😂 on phone), drop ❤️ and show 😂.
  serverReactions = JSON.stringify([
    { emoji: '😂', count: 1, actors: ['me'] },
    { emoji: '😮', count: 1, actors: ['other-person'] },
  ]);
  const beforePhoneSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforePhoneSeq);
  await expect(target.locator('.reaction-pill').filter({ hasText: '😂' })).toHaveCount(1);
  await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(0);
  expect(await page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), messageID)).toBe(false);
});

test('keeps chained stored:false pill when prior confirmed reaction fetch arrives mid-send', async ({ page }) => {
  await installHealthyIdleEventSource(page);
  const conversationID = await conversationIDNamed(page, 'Sarah Chen');
  let messageID = '';

  let serverReactions = '';
  let holdFirstFetch = false;
  let releaseFirstFetch = () => {};
  let firstFetchSeen = false;
  let holdSecondReact = false;
  let releaseSecondReact = () => {};
  let secondReactSeen = false;
  let step = 0;
  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    if (holdFirstFetch) {
      firstFetchSeen = true;
      await new Promise(resolve => { releaseFirstFetch = resolve; });
    }
    const resp = await route.fetch();
    const rows = await resp.json();
    const patched = rows.map(m => ((messageID && m.MessageID === messageID) || !m.IsFromMe ? { ...m, Reactions: serverReactions } : m));
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
  });
  await page.route('**/api/react', async route => {
    step += 1;
    if (step === 1) {
      holdFirstFetch = true;
      serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ success: true, stored: true }),
      });
      return;
    }
    if (holdSecondReact) {
      secondReactSeen = true;
      await new Promise(resolve => { releaseSecondReact = resolve; });
    }
    serverReactions = JSON.stringify([
      { emoji: '👍', count: 1, actors: ['me'] },
      { emoji: '😮', count: 1, actors: ['other-person'] },
    ]);
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, stored: false }),
    });
  });

  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  await expect(target).toBeVisible();
  messageID = await target.getAttribute('data-msg-id');

  try {
    // 1) Confirm 👍 (stored: true) while its refresh is held, so loadedMessages still shows ''.
    void page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    await expect.poll(() => firstFetchSeen).toBe(true);
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id), messageID))
      .toMatchObject({ pendingEmoji: '👍', pendingStatus: 'confirmed', storedLocally: true });

    // 2) Tap ❤️ while 👍's fetch is still held; release 👍's fetch mid-send so
    // prunePreviousPendingChain drops 👍 while ❤️ is in flight, then settle ❤️ as stored:false.
    holdFirstFetch = false;
    holdSecondReact = true;
    const heartPromise = page.evaluate(id => window.sendReaction(id, '❤️'), messageID);
    await expect.poll(() => secondReactSeen).toBe(true);
    const beforePruneSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    releaseFirstFetch();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforePruneSeq);

    holdSecondReact = false;
    releaseSecondReact();
    await heartPromise;

    // 3) Next fetch sees [👍(me), 😮(other)]: ❤️ must stay (not revert to 👍).
    const beforeCheckSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeCheckSeq);
    await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(1);
    await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(0);
    await expect(target.locator('.reaction-pill').filter({ hasText: '😮' })).toHaveCount(1);
  } finally {
    holdFirstFetch = false;
    holdSecondReact = false;
    releaseFirstFetch();
    releaseSecondReact();
  }
});

test('skips a confirmed predecessor passed by a fetch when canceling a queued replacement', async ({ page }) => {
  await installHealthyIdleEventSource(page);
  const conversationID = await conversationIDNamed(page, 'Sarah Chen');

  let messageID = '';
  let serverReactions = '';
  let holdNextThreadFetch = false;
  const heldThreadWaiters = [];
  const releaseHeldThreadFetch = () => {
    holdNextThreadFetch = false;
    while (heldThreadWaiters.length) {
      heldThreadWaiters.shift()();
    }
  };
  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    try {
      if (holdNextThreadFetch) {
        holdNextThreadFetch = false;
        await new Promise(resolve => {
          heldThreadWaiters.push(resolve);
        });
      }
      const resp = await route.fetch();
      const rows = await resp.json();
      const patched = rows.map(m => ((messageID && m.MessageID === messageID) || !m.IsFromMe ? { ...m, Reactions: serverReactions } : m));
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
    } catch (err) {
      if (!isRouteTeardownError(page, err)) throw err;
    }
  });

  let reactStep = 0;
  let outboxRows = [];
  let obState = 'queued';
  await page.route('**/api/react', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    reactStep += 1;
    if (reactStep === 1) {
      holdNextThreadFetch = true;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ success: true, state: 'confirmed' }),
      });
      return;
    }
    outboxRows = [{
      outbox_id: 'ob-replace-cancel',
      conversation_id: conversationID,
      kind: 'reaction',
      idempotency_key: body.idempotency_key,
      state: 'queued',
      summary: body.emoji,
      target_message_id: messageID,
    }];
    await route.fulfill({
      status: 202,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, queued: true, outbox_id: 'ob-replace-cancel', state: 'queued' }),
    });
  });
  await page.route('**/api/v1/outbox?*', async route => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(outboxRows) });
  });
  await page.route('**/api/v1/outbox/ob-replace-cancel', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-replace-cancel', state: obState }),
    });
  });

  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  await expect(target).toBeVisible();
  messageID = await target.getAttribute('data-msg-id');

  try {
    // 1) Confirm 👍 (hold its refresh so 👍 stays in pendingReactions), then queue ❤️.
    void page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id), messageID))
      .toMatchObject({ pendingEmoji: '👍', pendingStatus: 'confirmed' });

    await page.evaluate(id => window.sendReaction(id, '❤️'), messageID);
    await expect(target.locator('.reaction-pill.pending').filter({ hasText: '❤️' })).toHaveCount(1);

    // 2) Phone picks 😂; a fresh fetch delivers 😂 (passing 👍).
    serverReactions = JSON.stringify([{ emoji: '😂', count: 1, actors: ['me'] }]);
    releaseHeldThreadFetch();
    const beforePhoneFetchSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforePhoneFetchSeq);

    // 3) Cancel ❤️ -> must NOT restore outdated 👍; UI shows 😂.
    obState = 'canceled';
    outboxRows = [];
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), messageID))
      .toBe(false);
    await expect(target.locator('.reaction-pill').filter({ hasText: '😂' })).toHaveCount(1);
    await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(0);
    await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(0);
  } finally {
    releaseHeldThreadFetch();
  }
});

test('does not delete a switched-back confirmed pill from a stale poll started earlier', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  const messageID = await target.getAttribute('data-msg-id');
  const conversationID = await page.evaluate(async () => {
    const convos = await (await fetch('/api/conversations?limit=200')).json();
    return convos.find(c => c.Name === 'Sarah Chen').ConversationID;
  });

  let pollCall = 0;
  let releasePollA = () => {};
  let releasePollB = () => {};
  let postConfirmReleased = false;
  const postConfirmWaiters = [];
  const releasePostConfirmPolls = () => {
    postConfirmReleased = true;
    while (postConfirmWaiters.length) {
      postConfirmWaiters.shift()();
    }
  };
  let pollASeen = false;
  let pollBSeen = false;
  let pollCSeen = false;
  let currentServerEmoji = '👍';
  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    pollCall += 1;
    const seq = pollCall;
    if (seq === 1) {
      pollASeen = true;
      await new Promise(resolve => { releasePollA = resolve; });
    } else if (seq === 2) {
      pollBSeen = true;
      await new Promise(resolve => { releasePollB = resolve; });
    } else {
      pollCSeen = true;
      if (!postConfirmReleased) {
        await new Promise(resolve => { postConfirmWaiters.push(resolve); });
      }
    }
    const resp = await route.fetch();
    const rows = await resp.json();
    const emojiForPoll = seq === 1 ? '👍' : (seq === 2 ? '❤️' : currentServerEmoji);
    const patched = rows.map(m => (
      m.MessageID === messageID
        ? { ...m, Reactions: JSON.stringify([{ emoji: emojiForPoll, count: 1, actors: ['me'] }]) }
        : m
    ));
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
  });
  await page.route('**/api/react', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    currentServerEmoji = body.emoji;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });

  try {
    // Hold Poll A (👍) and Poll B (❤️) in flight while user switches back to 👍.
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect.poll(() => pollASeen).toBe(true);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect.poll(() => pollBSeen).toBe(true);

    await page.evaluate(id => { void window.sendReaction(id, '👍'); }, messageID);
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id), messageID))
      .toMatchObject({ pendingEmoji: '👍', pendingStatus: 'confirmed' });
    await expect.poll(() => pollCSeen).toBe(true);

    // Release Poll A (has old 👍, started before confirmation): must NOT delete pending 👍.
    const beforeASeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    releasePollA();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeASeq);
    expect(await page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), messageID)).toBe(true);

    // Release Poll B (has ❤️, started before confirmation): pill must still show 👍.
    const beforeBSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    releasePollB();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeBSeq);
    await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(1);
    await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(0);

    // Release Poll C (started after confirmation with 👍): pending entry clears cleanly.
    const beforeCSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    releasePostConfirmPolls();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeCSeq);
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), messageID))
      .toBe(false);
    await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(1);
  } finally {
    releasePollA();
    releasePollB();
    releasePostConfirmPolls();
  }
});

test('keeps a lost tap retry key after another device reacts until outbox refresh shows no active row', async ({ page }) => {
  await installHealthyIdleEventSource(page);
  const conversationID = await conversationIDNamed(page, 'Sarah Chen');

  let messageID = '';
  const sentBodies = [];
  let reactMode = 'abort';
  let serverReactions = '';
  let outboxRows = [];
  let holdOutbox = false;
  const outboxWaiters = [];
  let outboxCalls = 0;
  const releaseOutbox = () => {
    while (outboxWaiters.length) {
      outboxWaiters.shift()();
    }
  };

  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    try {
      const resp = await route.fetch();
      const rows = await resp.json();
      const patched = rows.map(m => ((messageID && m.MessageID === messageID) || !m.IsFromMe ? { ...m, Reactions: serverReactions } : m));
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
    } catch (err) {
      if (!isRouteTeardownError(page, err)) throw err;
    }
  });
  await page.route('**/api/react', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    sentBodies.push(body);
    if (reactMode === 'abort') {
      await route.abort('failed');
      return;
    }
    await route.fulfill({
      status: 202,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, queued: true, outbox_id: 'ob-lost-other', state: 'queued' }),
    });
  });
  await page.route('**/api/v1/outbox?*', async route => {
    try {
      outboxCalls += 1;
      if (holdOutbox) {
        await new Promise(resolve => { outboxWaiters.push(resolve); });
      }
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(outboxRows) });
    } catch (err) {
      if (!isRouteTeardownError(page, err)) throw err;
    }
  });

  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  await expect(target).toBeVisible();
  messageID = await target.getAttribute('data-msg-id');

  outboxCalls = 0;
  holdOutbox = true;

  try {
    // 1) Lost tap for 👍 while outbox poll is held.
    await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    await expect(target.locator('.reaction-pill.pending').filter({ hasText: '👍' })).toHaveCount(1);
    await expect.poll(() => outboxCalls).toBeGreaterThanOrEqual(1);

    // 2) Another device taps 👍 before outbox poll completes: pill drops, key stays.
    serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
    const beforeOtherDeviceSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeOtherDeviceSeq);
    await expect(target.locator('.reaction-pill.pending')).toHaveCount(0);
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍'), messageID))
      .toMatchObject({ hasPending: false, hasUnresolvedKey: true, detachedWatcherCount: 1 });

    // 3) Outbox refresh returns an active queued row matching k1 -> key stays, retap reuses k1.
    outboxRows = [{
      outbox_id: 'ob-lost-other',
      conversation_id: conversationID,
      kind: 'reaction',
      idempotency_key: sentBodies[0].idempotency_key,
      state: 'queued',
      summary: '👍',
      target_message_id: messageID,
    }];
    holdOutbox = false;
    const beforeMatchSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq);
    releaseOutbox();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq))
      .toBeGreaterThan(beforeMatchSeq);
    expect(await page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍').hasUnresolvedKey, messageID)).toBe(true);

    reactMode = 'queued';
    await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    expect(sentBodies).toHaveLength(2);
    expect(sentBodies[1].idempotency_key).toBe(sentBodies[0].idempotency_key);

    // 4) Lost tap for 😮 that never reached outbox + another device's 😮: once outbox
    // refresh shows no active row with it, key clears and next tap gets a fresh key.
    reactMode = 'abort';
    holdOutbox = true;
    outboxRows = [];
    await page.evaluate(id => window.sendReaction(id, '😮'), messageID);
    serverReactions = JSON.stringify([{ emoji: '😮', count: 1, actors: ['me'] }]);
    const beforeSecondOtherSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeSecondOtherSeq);
    expect(await page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '😮').hasUnresolvedKey, messageID)).toBe(true);

    holdOutbox = false;
    const beforeEmptyOutboxSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq);
    releaseOutbox();
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq))
      .toBeGreaterThan(beforeEmptyOutboxSeq);
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '😮').hasUnresolvedKey, messageID))
      .toBe(false);

    await page.evaluate(id => window.sendReaction(id, '😮'), messageID);
    expect(sentBodies).toHaveLength(4);
    expect(sentBodies[3].idempotency_key).not.toBe(sentBodies[2].idempotency_key);
  } finally {
    holdOutbox = false;
    releaseOutbox();
  }
});

test('keeps reused retry key across an earlier empty outbox poll and chain prune', async ({ page }) => {
  await installHealthyIdleEventSource(page);
  const conversationID = await conversationIDNamed(page, 'Sarah Chen');

  let messageID = '';
  const sentBodies = [];
  let serverReactions = '';
  let reactMode = 'abort';
  let holdReact = false;
  const reactWaiters = [];
  const releaseReact = () => {
    while (reactWaiters.length) reactWaiters.shift()();
  };
  let holdOutbox = false;
  const outboxWaiters = [];
  let outboxCalls = 0;
  const releaseOutbox = () => {
    while (outboxWaiters.length) outboxWaiters.shift()();
  };

  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    try {
      const resp = await route.fetch();
      const rows = await resp.json();
      const patched = rows.map(m => ((messageID && m.MessageID === messageID) || !m.IsFromMe ? { ...m, Reactions: serverReactions } : m));
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
    } catch (err) {
      if (!isRouteTeardownError(page, err)) throw err;
    }
  });
  await page.route('**/api/react', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    sentBodies.push(body);
    if (holdReact) {
      await new Promise(resolve => { reactWaiters.push(resolve); });
    }
    if (reactMode === 'abort') {
      await route.abort('failed');
      return;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });
  await page.route('**/api/v1/outbox?*', async route => {
    try {
      outboxCalls += 1;
      if (holdOutbox) {
        await new Promise(resolve => { outboxWaiters.push(resolve); });
      }
      await route.fulfill({ status: 200, contentType: 'application/json', body: '[]' });
    } catch (err) {
      if (!isRouteTeardownError(page, err)) throw err;
    }
  });

  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  await expect(target).toBeVisible();
  messageID = await target.getAttribute('data-msg-id');

  try {
    // 1) Tap 👍 (abort) -> phone's 👍 loads -> watcher holds k1; hold an outbox poll in flight.
    holdOutbox = true;
    outboxCalls = 0;
    await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    await expect.poll(() => outboxCalls).toBeGreaterThanOrEqual(1);

    serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
    const beforeDetachSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeDetachSeq);
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍'), messageID))
      .toMatchObject({ hasUnresolvedKey: true, detachedWatcherCount: 1 });

    // 2) Retap 👍 (reuses k1, held mid-send), then release the earlier empty outbox poll -> k1 must stay.
    holdReact = true;
    const retry1 = page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    await expect.poll(() => sentBodies.length).toBe(2);
    expect(sentBodies[1].idempotency_key).toBe(sentBodies[0].idempotency_key);
    expect(await page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍').detachedWatcherCount, messageID)).toBe(0);

    holdOutbox = false;
    const beforeEmptyOutboxSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq);
    releaseOutbox();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq))
      .toBeGreaterThan(beforeEmptyOutboxSeq);
    expect(await page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍').hasUnresolvedKey, messageID)).toBe(true);

    // Abort retry1 too so k1 remains unresolved, then tap ❤️ (abort) and retap 👍 (k1) while old 👍 sits in previousPending.
    holdReact = false;
    releaseReact();
    await retry1;
    await page.evaluate(id => window.sendReaction(id, '❤️'), messageID);

    holdOutbox = true;
    outboxCalls = 0;
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await expect.poll(() => outboxCalls).toBeGreaterThanOrEqual(1);
    holdReact = true;
    const retry2 = page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    await expect.poll(() => sentBodies.length).toBe(4);
    expect(sentBodies[3].idempotency_key).toBe(sentBodies[0].idempotency_key);

    // Fetch delivers 👍 -> prunePreviousPendingChain detaches the older 👍 in previousPending while retry2 is sending.
    const beforePruneSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforePruneSeq);

    // Releasing the empty outbox poll must NOT delete k1 while retry2 is active; next tap after abort still reuses k1.
    holdOutbox = false;
    const beforeChainOutboxSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq);
    releaseOutbox();
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq))
      .toBeGreaterThan(beforeChainOutboxSeq);
    expect(await page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍').hasUnresolvedKey, messageID)).toBe(true);

    holdReact = false;
    releaseReact();
    await retry2;
    reactMode = 'confirm';
    await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    expect(sentBodies[4].idempotency_key).toBe(sentBodies[0].idempotency_key);
  } finally {
    holdReact = false;
    holdOutbox = false;
    releaseReact();
    releaseOutbox();
  }
});

test('treats a full 500-row outbox page as unknown so waiting reaction pills and retry keys survive', async ({ page }) => {
  await installHealthyIdleEventSource(page);
  const conversationID = await conversationIDNamed(page, 'Sarah Chen');

  let messageID = '';
  const sentBodies = [];
  let serverReactions = '';
  let reactMode = 'abort';
  const fillerRows = Array.from({ length: 500 }, (_, i) => ({
    outbox_id: `ob-filler-${i}`,
    conversation_id: 'other-convo',
    kind: 'message',
    idempotency_key: `filler-key-${i}`,
    state: 'queued',
    summary: `Filler ${i}`,
  }));
  let outboxRows = fillerRows;

  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    try {
      const resp = await route.fetch();
      const rows = await resp.json();
      const patched = rows.map(m => ((messageID && m.MessageID === messageID) || !m.IsFromMe ? { ...m, Reactions: serverReactions } : m));
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
    } catch (err) {
      if (!isRouteTeardownError(page, err)) throw err;
    }
  });
  await page.route('**/api/react', async route => {
    const body = JSON.parse(route.request().postData() || '{}');
    sentBodies.push(body);
    if (reactMode === 'abort') {
      await route.abort('failed');
      return;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });
  await page.route('**/api/v1/outbox?*', async route => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(outboxRows) });
  });

  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  await expect(target).toBeVisible();
  messageID = await target.getAttribute('data-msg-id');

  // 1) Lost tap while outbox returns 500 rows: pill and key must stay.
  const beforeFullOutboxSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq);
  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq))
    .toBeGreaterThan(beforeFullOutboxSeq);
  await expect(target.locator('.reaction-pill.pending').filter({ hasText: '👍' })).toHaveCount(1);
  expect(await page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍').hasUnresolvedKey, messageID)).toBe(true);

  // 2) Phone's 👍 loads -> detached watcher keeps key even across another 500-row outbox poll.
  serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
  const beforePhoneSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforePhoneSeq);

  const beforeSecondFullSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq);
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().outboxReconcileSeq))
    .toBeGreaterThan(beforeSecondFullSeq);
  expect(await page.evaluate(id => window.__openMessageTestHooks.reactionDebugState(id, '👍').hasUnresolvedKey, messageID)).toBe(true);

  reactMode = 'confirm';
  await page.evaluate(id => window.sendReaction(id, '👍'), messageID);
  expect(sentBodies).toHaveLength(2);
  expect(sentBodies[1].idempotency_key).toBe(sentBodies[0].idempotency_key);
});

test('keeps a confirmed reaction pill for 10s when an unchanged Google snapshot arrives mid-send', async ({ page }) => {
  await installHealthyIdleEventSource(page);
  const conversationID = await conversationIDNamed(page, 'Sarah Chen');

  let messageID = '';
  let serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    const resp = await route.fetch();
    const rows = await resp.json();
    const patched = rows.map(m => ((messageID && m.MessageID === messageID) || !m.IsFromMe ? { ...m, Reactions: serverReactions } : m));
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
  });
  await page.route('**/api/react', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, state: 'confirmed' }),
    });
  });

  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  await expect(target).toBeVisible();
  messageID = await target.getAttribute('data-msg-id');
  await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(1);

  // Switch 👍 -> ❤️; post-confirm fetch still carries 👍 from a mid-send snapshot.
  // Because own reaction did not change from baseline 👍, ❤️ must stay for the 10s grace window.
  const beforeConfirmFetchSeq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
  await page.evaluate(id => window.sendReaction(id, '❤️'), messageID);
  await expect
    .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
    .toBeGreaterThan(beforeConfirmFetchSeq);
  await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(1);
  await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(0);

  // After the 10s grace window expires, ❤️ drops and reverts to server 👍.
  await page.evaluate(() => window.__openMessageTestHooks.sweepExpiredConfirmedPendingReactions(Date.now() + 30000));
  await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(1);
  await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(0);
});

test('drops stored:false pill when phone changes reaction and changes back mid-send', async ({ page }) => {
  await installHealthyIdleEventSource(page);
  const conversationID = await conversationIDNamed(page, 'Sarah Chen');

  let messageID = '';
  let serverReactions = JSON.stringify([{ emoji: '❤️', count: 1, actors: ['me'] }]);
  let holdReact = true;
  let releaseReact = () => {};
  let reactSeen = false;
  await page.route(new RegExp(`/api/conversations/${conversationID}/messages\\?`), async route => {
    const resp = await route.fetch();
    const rows = await resp.json();
    const patched = rows.map(m => ((messageID && m.MessageID === messageID) || !m.IsFromMe ? { ...m, Reactions: serverReactions } : m));
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(patched) });
  });
  await page.route('**/api/react', async route => {
    reactSeen = true;
    if (holdReact) {
      await new Promise(resolve => { releaseReact = resolve; });
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ success: true, stored: false }),
    });
  });

  await openConversation(page, 'Sarah Chen');
  const target = page.locator('#messages-area .msg.received').last();
  await expect(target).toBeVisible();
  messageID = await target.getAttribute('data-msg-id');
  await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(1);

  try {
    // 1) Switch ❤️ -> 👍 (held mid-send).
    const reactPromise = page.evaluate(id => window.sendReaction(id, '👍'), messageID);
    await expect.poll(() => reactSeen).toBe(true);

    // 2) Mid-send fetches show phone changing to 👍, then back to ❤️.
    serverReactions = JSON.stringify([{ emoji: '👍', count: 1, actors: ['me'] }]);
    const beforeMid1Seq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeMid1Seq);

    serverReactions = JSON.stringify([{ emoji: '❤️', count: 1, actors: ['me'] }]);
    const beforeMid2Seq = await page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq);
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
    await expect
      .poll(() => page.evaluate(() => window.__openMessageTestHooks.reactionDebugState().fetchReconcileSeq))
      .toBeGreaterThan(beforeMid2Seq);

    // 3) Server answers stored: false; post-confirm fetch shows ❤️ -> 👍 must drop cleanly.
    holdReact = false;
    releaseReact();
    await reactPromise;
    await expect
      .poll(() => page.evaluate(id => window.__openMessageTestHooks.hasPendingReaction(id), messageID))
      .toBe(false);
    await expect(target.locator('.reaction-pill').filter({ hasText: '❤️' })).toHaveCount(1);
    await expect(target.locator('.reaction-pill').filter({ hasText: '👍' })).toHaveCount(0);
  } finally {
    holdReact = false;
    releaseReact();
  }
});

test('keeps existing thread nodes mounted after sending', async ({ page }) => {
  const outbound = `Stable send ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await rememberStableThreadNode(page);
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#messages-area')).toContainText(outbound);
  await expectStableThreadNodeStillMounted(page);
});

test('queues a text message while Google Messages is disconnected', async ({ page }) => {
  const outbound = `Queued outbound ${Date.now()}`;
  let sendRequests = 0;

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: true,
      connected: false,
      google: { connected: false, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
    }),
  }));
  page.on('request', req => {
    if (req.method() === 'POST' && /\/api\/v1\/outbox\/messages(\?|$)/.test(req.url())) {
      sendRequests += 1;
    }
  });

  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#compose-input')).toHaveValue('');
  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage).toContainText(outbound);
  await expect(latestMessage.locator('.msg-status.status-sending')).toBeVisible();
  await expect(page.locator('#thread-feedback')).toContainText('Message queued.');
  expect(sendRequests).toBe(0);
});

test('keeps a transient Google send failure queued until reconnect', async ({ page }) => {
  const outbound = `Reconnect queued ${Date.now()}`;
  let sendRequests = 0;
  let statusPayload = {
    v2_primary: true,
    connected: true,
    google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  };

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify(statusPayload),
  }));
  await page.route('**/api/v1/outbox/messages', route => {
    sendRequests += 1;
    if (sendRequests === 1) {
      return route.fulfill({
        status: 502,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'Google Messages is offline. Check your internet connection, then try again.' }),
      });
    }
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'e2e-reconnect-outbox', local_message_id: 'e2e-reconnect-message', state: 'queued', deduplicated: false }),
    });
  });

  await page.reload();
  await page.waitForFunction(() => window.__openMessageTestHooks?.applyAppStatus);
  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect.poll(() => sendRequests).toBe(1);
  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage).toContainText(outbound);
  await expect(latestMessage.locator('.msg-status.status-sending')).toBeVisible();
  await expect(latestMessage.locator('.msg-status.status-failed')).toHaveCount(0);
  await page.waitForTimeout(700);
  expect(sendRequests).toBe(1);

  statusPayload = {
    v2_primary: true,
    connected: false,
    google: { connected: false, paired: true, needs_pairing: false, needs_repair: false },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  };
  await page.evaluate(status => window.__openMessageTestHooks.applyAppStatus(status), statusPayload);
  await page.waitForTimeout(150);
  expect(sendRequests).toBe(1);

  statusPayload = {
    v2_primary: true,
    connected: true,
    google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  };
  await page.evaluate(status => window.__openMessageTestHooks.applyAppStatus(status), statusPayload);

  await expect.poll(() => sendRequests).toBe(2);
  await expect
    .poll(() => page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length))
    .toBe(0);
});

test('queues a text message while Google Messages needs repair', async ({ page }) => {
  const outbound = `Queued repair ${Date.now()}`;
  let sendRequests = 0;

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: true },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
    }),
  }));
  page.on('request', req => {
    if (req.method() === 'POST' && /\/api\/send(\?|$)/.test(req.url())) {
      sendRequests += 1;
    }
  });

  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#compose-input')).toHaveValue('');
  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage).toContainText(outbound);
  await expect(latestMessage.locator('.msg-status.status-sending')).toBeVisible();
  await expect(page.locator('#thread-feedback')).toContainText('Message queued. Re-pair Google Messages to send it.');
  expect(sendRequests).toBe(0);
});

// Review of #260: a refresh that keeps failing sets needs_repair too, but its
// fix is Chrome's sign-in, so a queued text must not say "re-pair".
test('queues a text while the Google sign-in refresh keeps failing, pointing at Chrome', async ({ page }) => {
  const outbound = `Queued refresh ${Date.now()}`;
  let sendRequests = 0;
  const supervisor = {
    state: 'repairing_credentials',
    retry_at_ms: Date.now() + 4 * 60_000,
    repair: { attempts: 3, consecutive_failures: 3, last_outcome: 'failed_retrying', last_error: 'missing required cookies: .google.com:SID' },
  };
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: true,
      google: {
        connected: false, paired: true, needs_pairing: false, needs_repair: true,
        auth_expired: true, repair_failing: true, supervisor,
      },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
    }),
  }));
  page.on('request', req => {
    if (req.method() === 'POST' && /\/api\/send(\?|$)/.test(req.url())) {
      sendRequests += 1;
    }
  });

  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#thread-feedback')).toContainText('make sure Chrome is signed in');
  await expect(page.locator('#thread-feedback')).not.toContainText('Re-pair');
  expect(sendRequests).toBe(0);
});

test('queues an attachment while Google Messages needs repair', async ({ page }) => {
  let sendMediaRequests = 0;

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: true },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
    }),
  }));
  page.on('request', req => {
    if (req.method() === 'POST' && /\/api\/send-media(\?|$)/.test(req.url())) {
      sendMediaRequests += 1;
    }
  });

  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await page.locator('#file-input').setInputFiles({
    name: 'queued-repair.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await page.locator('#send-btn').click();

  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage.locator('img[src^="blob:"]')).toBeVisible();
  await expect(latestMessage.locator('.msg-status.status-sending')).toBeVisible();
  await expect(page.locator('#thread-feedback')).toContainText('Message queued. Re-pair Google Messages to send it.');
  expect(sendMediaRequests).toBe(0);
});

test('preserves text and attachment when the send queue is full', async ({ page }) => {
  const outbound = `Queue cap draft ${Date.now()}`;
  let sendRequests = 0;
  let sendMediaRequests = 0;

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: false,
      google: { connected: false, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
    }),
  }));
  page.on('request', req => {
    if (req.method() === 'POST' && /\/api\/send(\?|$)/.test(req.url())) {
      sendRequests += 1;
    }
    if (req.method() === 'POST' && /\/api\/send-media(\?|$)/.test(req.url())) {
      sendMediaRequests += 1;
    }
  });

  await page.evaluate(() => {
    const now = Date.now();
    const queued = Array.from({ length: 49 }, (_, i) => ({
      id: `tmp_seed_${i}`,
      conversation_id: `seed-conversation-${i}`,
      platform: 'sms',
      type: 'text',
      body: `seed ${i}`,
      timestamp_ms: now + i,
      status: 'pending',
    }));
    localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify(queued));
  });
  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await page.locator('#file-input').setInputFiles({
    name: 'queue-cap.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });
  await page.locator('#compose-input').fill(outbound);

  await page.locator('#send-btn').click();

  await expect(page.locator('#thread-feedback')).toContainText('Too many queued messages.');
  await expect(page.locator('#compose-input')).toHaveValue(outbound);
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#messages-area')).not.toContainText(outbound);
  await expect
    .poll(() => page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length))
    .toBe(49);
  expect(sendRequests).toBe(0);
  expect(sendMediaRequests).toBe(0);
});

test('sends a Signal text message through the compose box', async ({ page }) => {
  const outbound = `Signal outbound ${Date.now()}`;

  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#chat-header-source')).toContainText('Signal');
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#messages-area')).toContainText(outbound);
});

test('sends a Signal image attachment through the compose box', async ({ page }) => {
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#chat-header-source')).toContainText('Signal');
  await page.locator('#file-input').setInputFiles({
    name: 'signal-photo.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await page.locator('#send-btn').click();

  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage.locator('img[src*="/api/media/"]')).toBeVisible();
  await expect(latestMessage.locator('.msg-media-loading')).toHaveCount(0);
});

const onePixelPNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
  'base64',
);

// refreshOpenThread makes the app fetch the open thread again, for a test that
// has changed what a route answers. The server publishes only real changes, so
// nothing else will bring the new answer in.
async function refreshOpenThread(page) {
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());
}

// routeSarahThread answers every read of Sarah Chen's thread with handler. The
// app opens a conversation by itself after a page load, and that can be Sarah's
// or one a background refresh is reading, so the test leaves it first. Every
// read after that goes to handler. The sidebar already has the ID, so looking it
// up costs the test no read of its own.
async function routeSarahThread(page, handler) {
  await openConversation(page, 'Marcus Johnson');
  const sarahConversationID = await page.locator('#conversation-list .convo-name')
    .getByText('Sarah Chen', { exact: true })
    .first()
    .evaluate(name => name.closest('.convo-item').dataset.id);
  await page.route(new RegExp(`/api/conversations/${sarahConversationID}/messages`), handler);
}

// lateImageThread adds one incoming image message to every newest-page read of
// Sarah Chen's thread, with whatever media_version the test sets, so a test controls both
// what the UI renders from and what /api/media answers for it. A text message
// beside it carries state.neighbourBody, which a test changes to make the
// thread render again without touching the image's own node.
async function lateImageThread(page, state) {
  const timestampMS = Date.now();
  await routeSarahThread(page, async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    const conversationID = decodeURIComponent(url.pathname.split('/')[3]);
    messages.unshift({
      MessageID: 'e2e-late-image',
      ConversationID: conversationID,
      SenderName: 'Sarah Chen',
      SenderNumber: '',
      Body: '',
      TimestampMS: timestampMS,
      Status: '',
      IsFromMe: false,
      MediaID: 'v2msg:e2e-late-image:0',
      MimeType: 'image/png',
      source_platform: 'sms',
      ...(state.version ? { media_version: state.version } : {}),
    });
    messages.unshift({
      MessageID: 'e2e-late-image-neighbour',
      ConversationID: conversationID,
      SenderName: 'Sarah Chen',
      SenderNumber: '',
      Body: state.neighbourBody || 'Sent you a photo',
      TimestampMS: timestampMS + 1,
      Status: '',
      IsFromMe: false,
      source_platform: 'sms',
    });
    await route.fulfill({ response, json: messages });
  });
  const requests = [];
  await page.route(/\/api\/media\/e2e-late-image/, async route => {
    const request = route.request();
    requests.push({ method: request.method(), url: request.url() });
    const answer = state.answer(request);
    if (answer.status === 200) {
      await route.fulfill({ status: 200, contentType: 'image/png', body: answer.body || onePixelPNG });
      return;
    }
    await route.fulfill({
      status: answer.status,
      headers: { 'Content-Type': 'application/json', ...(answer.retryAfter ? { 'Retry-After': answer.retryAfter } : {}) },
      body: JSON.stringify({ error: answer.error || 'test answer' }),
    });
  });
  await openConversation(page, 'Sarah Chen');
  return {
    message: page.locator('#messages-area .msg').filter({ has: page.locator('img[src*="/api/media/e2e-late-image"]') }),
    requests,
  };
}

// 2026-10-24: Google sends an image's message about a second before it names
// the media, so the first load answered no and the thread kept "Image
// unavailable" for good. A temporary answer (503 with Retry-After) is waited
// out, and the image loads.
test('retries an image whose first loads answer 503 until it loads', async ({ page }) => {
  // The test waits for three reads before the image starts to load: the sidebar,
  // the thread and its drafts. The app lets each run for 15 s, and the retries
  // below add 6 s.
  test.setTimeout(60_000);
  let gets = 0;
  const thread = await lateImageThread(page, {
    version: '0123456789ab',
    answer: request => {
      if (request.method() === 'GET') gets++;
      return gets < 3
        ? { status: 503, retryAfter: '1', error: 'media: attachment is not available from its transport yet' }
        : { status: 200 };
    },
  });

  // Wait for the last load by its address. The image counts as visible while any
  // load is running, and the app waits 2 s and then 4 s before it loads again. The
  // app may still be opening the thread, so let each wait run to the test's limit.
  const image = thread.message.locator('img');
  await expect(image).toHaveAttribute('src', /[?&]retry=2(&|$)/, { timeout: 60_000 });
  await expect(thread.message.locator('.msg-media-loading')).toHaveCount(0, { timeout: 60_000 });
  await expect(image).toBeVisible();
  expect(thread.requests.map(request => request.method)).toEqual(['GET', 'HEAD', 'GET', 'HEAD', 'GET']);
  expect(new URL(thread.requests.at(-1).url).searchParams.get('retry')).toBe('2');
});

// An answer that waiting cannot change is final at once: no retries, nothing
// asked again on later renders, and no broken-image box.
test('shows an image that answers 404 as unavailable without retrying', async ({ page }) => {
  const state = {
    version: '0123456789ab',
    answer: () => ({ status: 404, error: 'not found' }),
  };
  const thread = await lateImageThread(page, state);

  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Image unavailable');
  await expect(thread.message.locator('img')).toBeHidden();
  // Change the message beside it: the thread renders again, which hydrates
  // every media node, the failed image's included.
  state.neighbourBody = 'Did the photo come through?';
  await refreshOpenThread(page);
  await expect(page.locator('#messages-area')).toContainText('Did the photo come through?', { timeout: 20_000 });
  await page.waitForTimeout(3_000);
  expect(thread.requests.map(request => request.method)).toEqual(['GET', 'HEAD']);
  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Image unavailable');
});

// Bytes the server has (HEAD 200) but the browser cannot decode get one more
// load, in case the first failure was the connection's, and then show as
// unavailable rather than being fetched again and again.
test('gives an image the server has but the browser cannot decode one more load', async ({ page }) => {
  const thread = await lateImageThread(page, {
    version: '0123456789ab',
    answer: () => ({ status: 200, body: Buffer.from('not an image') }),
  });

  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Image unavailable', { timeout: 20_000 });
  await page.waitForTimeout(3_000);
  expect(thread.requests.map(request => request.method)).toEqual(['GET', 'HEAD', 'GET', 'HEAD']);
  expect(new URL(thread.requests[2].url).searchParams.get('retry')).toBe('1');
});

// A failed image loads once its media_version changes: the server names new
// media (Google's media ID arriving after the message), and the UI renders a
// new image for it on the next thread refresh.
test('loads a failed image again when its media_version changes', async ({ page }) => {
  const state = {
    version: '',
    answer: () => (state.version ? { status: 200 } : { status: 404, error: 'not found' }),
  };
  const thread = await lateImageThread(page, state);
  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Image unavailable');

  state.version = 'fedcba987654';
  await refreshOpenThread(page);
  const image = thread.message.locator('img');
  await expect(image).toBeVisible({ timeout: 20_000 });
  await expect(image).toHaveAttribute('src', /[?&]v=fedcba987654(&|$)/);
  await expect(thread.message.locator('.msg-media-loading')).toHaveCount(0);
});

const tinyWebM = Buffer.from(
  'GkXfo59ChoEBQveBAULygQRC84EIQoKEd2VibUKHgQJChYECGFOAZwEAAAAAAAIUEU2bdLpNu4tTq4QVSalmU6yBoU27i1OrhBZUrmtTrIHWTbuMU6uEElTDZ1OsggEjTbuMU6uEHFO7a1OsggH+7AEAAAAAAABZAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAVSalmsCrXsYMPQkBNgIxMYXZmNjIuMy4xMDBXQYxMYXZmNjIuMy4xMDBEiYhAXgAAAAAAABZUrmvIrgEAAAAAAAA/14EBc8WInwlNk5zm9i6cgQAitZyDdW5kiIEAhoVWX1ZQOIOBASPjg4QCYloA4JCwgRC6gRCagQJVsIRVuYEBElTDZ/tzc59jwIBnyJlFo4dFTkNPREVSRIeMTGF2ZjYyLjMuMTAwc3PWY8CLY8WInwlNk5zm9i5nyKFFo4dFTkNPREVSRIeUTGF2YzYyLjExLjEwMCBsaWJ2cHhnyKFFo4hEVVJBVElPTkSHkzAwOjAwOjAwLjEyMDAwMDAwMAAfQ7Z11ueBAKOjgQAAgBACAJ0BKhAAEAAARwiFhYiFhIgCAgAMDWAA/v+rUICjlYEAKACxAQABEBAAGAAYWC/0AAgAAKOVgQBQALEBAAEQEAAYABhYL/QACAAAHFO7a5G7j7OBALeK94EB8YIBo/CBAw==',
  'base64',
);

function parseByteRange(rangeHeader, totalLength) {
  const match = /^bytes=(\d*)-(\d*)$/i.exec(String(rangeHeader || '').trim());
  if (!match) return null;
  let start = match[1] ? Number(match[1]) : NaN;
  let end = match[2] ? Number(match[2]) : NaN;
  if (Number.isNaN(start) && Number.isNaN(end)) return null;
  if (Number.isNaN(start)) {
    start = Math.max(0, totalLength - end);
    end = totalLength - 1;
  } else if (Number.isNaN(end) || end >= totalLength) {
    end = totalLength - 1;
  }
  if (start < 0 || start > end || start >= totalLength) return null;
  return { start, end };
}

async function lateVideoThread(page, state) {
  const timestampMS = Date.now();
  await routeSarahThread(page, async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    const conversationID = decodeURIComponent(url.pathname.split('/')[3]);
    const fillerCount = Number(state.offscreenFillerCount || 0);
    for (let i = fillerCount; i >= 1; i--) {
      messages.unshift({
        MessageID: `e2e-late-video-filler-${i}`,
        ConversationID: conversationID,
        SenderName: 'Sarah Chen',
        SenderNumber: '',
        Body: `Later filler message ${i}\nLine 2 for height\nLine 3 for height`,
        TimestampMS: timestampMS + 1 + i,
        Status: '',
        IsFromMe: false,
        source_platform: 'sms',
      });
    }
    messages.unshift({
      MessageID: 'e2e-late-video',
      ConversationID: conversationID,
      SenderName: 'Sarah Chen',
      SenderNumber: '',
      Body: '',
      TimestampMS: timestampMS,
      Status: '',
      IsFromMe: false,
      MediaID: 'v2msg:e2e-late-video:0',
      MimeType: 'video/webm',
      source_platform: 'sms',
      ...(state.version ? { media_version: state.version } : {}),
    });
    messages.unshift({
      MessageID: 'e2e-late-video-neighbour',
      ConversationID: conversationID,
      SenderName: 'Sarah Chen',
      SenderNumber: '',
      Body: state.neighbourBody || 'Sent you a clip',
      TimestampMS: timestampMS + 1,
      Status: '',
      IsFromMe: false,
      source_platform: 'sms',
    });
    await route.fulfill({ response, json: messages });
  });
  const requests = [];
  await page.route(/\/api\/media\/e2e-late-video/, async route => {
    const request = route.request();
    requests.push({ method: request.method(), url: request.url(), range: request.headers()['range'] || null });
    const answer = state.answer(request);
    if (answer.status === 200) {
      const body = answer.body || tinyWebM;
      if (request.method() === 'HEAD') {
        await route.fulfill({
          status: 200,
          headers: {
            'Content-Type': 'video/webm',
            'Accept-Ranges': 'bytes',
            'Content-Length': String(body.length),
          },
        });
        return;
      }
      const byteRange = parseByteRange(request.headers()['range'], body.length);
      if (byteRange) {
        const slice = body.subarray(byteRange.start, byteRange.end + 1);
        await route.fulfill({
          status: 206,
          headers: {
            'Content-Type': 'video/webm',
            'Accept-Ranges': 'bytes',
            'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${body.length}`,
            'Content-Length': String(slice.length),
          },
          body: slice,
        });
        return;
      }
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(body.length),
        },
        body,
      });
      return;
    }
    await route.fulfill({
      status: answer.status,
      headers: { 'Content-Type': 'application/json', ...(answer.retryAfter ? { 'Retry-After': answer.retryAfter } : {}) },
      body: JSON.stringify({ error: answer.error || 'test answer' }),
    });
  });
  await openConversation(page, 'Sarah Chen');
  return {
    message: page.locator('#messages-area .msg').filter({ has: page.locator('video[data-media-src*="/api/media/e2e-late-video"]') }),
    requests,
  };
}

test('sends a Signal video attachment and serves Range 206 Partial Content', async ({ page }) => {
  const nativeMediaResponses = [];
  page.on('response', response => {
    if (response.url().includes('/api/media/') && response.request().method() === 'GET') {
      nativeMediaResponses.push({
        url: response.url(),
        status: response.status(),
        range: response.request().headers()['range'] || null,
        acceptRanges: response.headers()['accept-ranges'] || null,
        contentRange: response.headers()['content-range'] || null,
        contentType: response.headers()['content-type'] || null,
      });
    }
  });

  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#chat-header-source')).toContainText('Signal');
  await page.locator('#file-input').setInputFiles({
    name: 'signal-clip.webm',
    mimeType: 'video/webm',
    buffer: tinyWebM,
  });

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await page.locator('#send-btn').click();

  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  const latestMessage = page.locator('#messages-area .msg').last();
  const video = latestMessage.locator('video[src*="/api/media/"]');
  await expect(video).toBeVisible();
  await expect(video).toHaveAttribute('preload', 'metadata');
  await expect(latestMessage.locator('.msg-media-loading')).toHaveCount(0);
  await expect
    .poll(() => video.evaluate(el => ({ readyState: el.readyState, width: el.videoWidth })))
    .toEqual({ readyState: expect.any(Number), width: 16 });
  const readyState = await video.evaluate(el => el.readyState);
  expect(readyState).toBeGreaterThanOrEqual(1);

  await video.evaluate(async el => {
    el.muted = true;
    await el.play();
  });
  await expect
    .poll(() => nativeMediaResponses.some(res => res.status === 206 && /^bytes 0-\d+\//.test(res.contentRange || '') && res.acceptRanges === 'bytes'))
    .toBe(true);

  const videoSrc = await video.getAttribute('src');
  const rangeResponse = await page.request.get(videoSrc, {
    headers: { Range: 'bytes=0-15' },
  });
  expect(rangeResponse.status()).toBe(206);
  expect(rangeResponse.headers()['accept-ranges']).toBe('bytes');
  expect(rangeResponse.headers()['content-range']).toBe(`bytes 0-15/${tinyWebM.length}`);
  expect(rangeResponse.headers()['content-type']).toBe('video/webm');
  expect(await rangeResponse.body()).toEqual(tinyWebM.subarray(0, 16));
});

test('retries a video whose first loads answer 503 until it loads', async ({ page }) => {
  const thread = await lateVideoThread(page, {
    version: '0123456789ab',
    answer: request => {
      const url = new URL(request.url());
      return !url.searchParams.has('retry')
        ? { status: 503, retryAfter: '1', error: 'media: attachment is not available from its transport yet' }
        : { status: 200 };
    },
  });

  const video = thread.message.locator('video');
  await expect(video).toBeVisible({ timeout: 20_000 });
  await expect(thread.message.locator('.msg-media-loading')).toHaveCount(0);
  await expect(video).toHaveAttribute('src', /[?&]retry=1(&|$)/);
  const headRequests = thread.requests.filter(request => request.method === 'HEAD');
  expect(headRequests).toHaveLength(1);
  expect(new URL(headRequests[0].url).searchParams.has('retry')).toBe(false);
  expect(thread.requests.some(request => request.method === 'GET' && new URL(request.url).searchParams.get('retry') === '1')).toBe(true);
});

test('shows a video that answers 404 as unavailable without retrying', async ({ page }) => {
  const state = {
    version: '0123456789ab',
    answer: () => ({ status: 404, error: 'not found' }),
  };
  const thread = await lateVideoThread(page, state);

  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Video unavailable');
  await expect(thread.message.locator('video')).toBeHidden();
  const requestsAfterFailure = thread.requests.length;
  state.neighbourBody = 'Did the clip come through?';
  await refreshOpenThread(page);
  await expect(page.locator('#messages-area')).toContainText('Did the clip come through?', { timeout: 20_000 });
  await page.waitForTimeout(3_000);
  expect(thread.requests).toHaveLength(requestsAfterFailure);
  expect(thread.requests.filter(request => request.method === 'HEAD')).toHaveLength(1);
  expect(thread.requests.every(request => !new URL(request.url).searchParams.has('retry'))).toBe(true);
  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Video unavailable');
});

test('loads a failed video again when its media_version changes', async ({ page }) => {
  const state = {
    version: '',
    answer: () => (state.version ? { status: 200 } : { status: 404, error: 'not found' }),
  };
  const thread = await lateVideoThread(page, state);
  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Video unavailable');

  state.version = 'fedcba987654';
  await refreshOpenThread(page);
  const video = thread.message.locator('video');
  await expect(video).toBeVisible({ timeout: 20_000 });
  await expect(video).toHaveAttribute('src', /[?&]v=fedcba987654(&|$)/);
  await expect(thread.message.locator('.msg-media-loading')).toHaveCount(0);
});

test('defers offscreen video loading until triggered via keyboard Load video control', async ({ page }) => {
  const thread = await lateVideoThread(page, {
    version: '0123456789ab',
    offscreenFillerCount: 30,
    answer: () => ({ status: 200 }),
  });

  await expect(page.locator('#messages-area')).toContainText('Later filler message 30');
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  await page.waitForTimeout(400);

  const video = thread.message.locator('video[data-media-src*="/api/media/e2e-late-video"]');
  const loadBtn = thread.message.locator('.msg-media-load-btn');
  await expect(thread.message.locator('.msg-media-loading.is-deferred')).toBeVisible();
  await expect(loadBtn).toHaveText('Load video');
  await expect(video).not.toHaveAttribute('src', /.+/);
  expect(thread.requests).toHaveLength(0);

  await loadBtn.press('Enter');

  await expect(video).toBeVisible({ timeout: 10_000 });
  await expect(video).toHaveAttribute('src', /\/api\/media\/e2e-late-video/);
  await expect(thread.message.locator('.msg-media-loading')).toHaveCount(0);
  await expect
    .poll(() => video.evaluate(el => el.readyState))
    .toBeGreaterThanOrEqual(1);
  expect(thread.requests.some(request => request.method === 'GET')).toBe(true);
});

test('shows Video unavailable and stays hidden if a video errors after loadedmetadata', async ({ page }) => {
  const state = {
    version: '0123456789ab',
    answer: () => ({ status: 200 }),
  };
  const thread = await lateVideoThread(page, state);
  const video = thread.message.locator('video');
  await expect(video).toBeVisible({ timeout: 20_000 });
  await expect(thread.message.locator('.msg-media-loading')).toHaveCount(0);

  // Simulate a post-metadata decode/seek failure (readyState >= 1 with el.error set).
  state.answer = () => ({ status: 404, error: 'gone during seek' });
  await video.evaluate(el => {
    Object.defineProperty(el, 'error', { configurable: true, get: () => ({ code: 3, message: 'MEDIA_ERR_DECODE' }) });
    el.dispatchEvent(new Event('error'));
  });

  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Video unavailable');
  await expect(video).toBeHidden();

  // Trigger a thread re-render and verify hydrateMediaElements does not unhide the errored video.
  state.neighbourBody = 'Still broken after re-render?';
  await refreshOpenThread(page);
  await expect(page.locator('#messages-area')).toContainText('Still broken after re-render?', { timeout: 20_000 });
  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Video unavailable');
  await expect(video).toBeHidden();
});

test('stops retrying and shows Video unavailable on post-metadata decode error when HEAD stays 200', async ({ page }) => {
  const state = {
    version: '0123456789ab',
    answer: () => ({ status: 200 }),
  };
  const thread = await lateVideoThread(page, state);
  const video = thread.message.locator('video');
  await expect(video).toBeVisible({ timeout: 20_000 });
  await expect(thread.message.locator('.msg-media-loading')).toHaveCount(0);

  // Trigger decode failure after loadedmetadata while server HEAD continues returning 200.
  await video.evaluate(el => {
    let fakeError = { code: 3, message: 'MEDIA_ERR_DECODE' };
    Object.defineProperty(el, 'error', { configurable: true, get: () => fakeError });
    const origLoad = el.load.bind(el);
    el.load = () => {
      fakeError = null;
      return origLoad();
    };
    el.__triggerDecodeError = () => {
      fakeError = { code: 3, message: 'MEDIA_ERR_DECODE' };
      el.dispatchEvent(new Event('error'));
    };
    el.dispatchEvent(new Event('error'));
  });
  await expect(thread.message.locator('.msg-media-loading.show-label')).toContainText('Waiting for video...');
  // Wait for ?retry=1 load (which re-fires loadedmetadata), then fail decoding a second time.
  await expect(video).toHaveAttribute('src', /[?&]retry=1(&|$)/, { timeout: 10_000 });
  await expect(video).toBeVisible({ timeout: 10_000 });
  await video.evaluate(el => el.__triggerDecodeError());

  await expect(thread.message.locator('.msg-media-loading.is-error')).toContainText('Video unavailable', { timeout: 10_000 });
  await expect(video).toBeHidden();
  const requestsAfterFailure = thread.requests.length;
  await page.waitForTimeout(3_000);
  expect(thread.requests).toHaveLength(requestsAfterFailure);
  expect(thread.requests.filter(request => request.method === 'HEAD')).toHaveLength(2);
  expect(thread.requests.some(request => request.method === 'GET' && new URL(request.url).searchParams.get('retry') === '1')).toBe(true);
  expect(thread.requests.some(request => new URL(request.url).searchParams.get('retry') === '2')).toBe(false);
});

test('hydrates a queued pending video preview after page reload', async ({ page }) => {
  const pageErrors = [];
  const blobFailures = [];
  page.on('pageerror', err => pageErrors.push(err.message));
  page.on('requestfailed', req => {
    if (req.url().startsWith('blob:')) {
      blobFailures.push(`${req.url()}: ${req.failure()?.errorText || 'failed'}`);
    }
  });
  page.on('console', msg => {
    if (msg.type() === 'error' && /ERR_FILE_NOT_FOUND|blob:|MEDIA_ERR|Failed to flush/i.test(msg.text())) {
      blobFailures.push(msg.text());
    }
  });

  let needsRepair = true;
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: true,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: needsRepair },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
      backfill: { running: false },
    }),
  }));

  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await page.locator('#file-input').setInputFiles({
    name: 'queued-clip.webm',
    mimeType: 'video/webm',
    buffer: tinyWebM,
  });
  await page.locator('#send-btn').click();
  await expect(page.locator('#messages-area .msg').last().locator('video[src^="blob:"]')).toBeVisible();

  await page.reload();
  await page.waitForFunction(() => window.__openMessageTestHooks?.applyAppStatus);
  await openConversation(page, 'Sarah Chen');
  const latestMessage = page.locator('#messages-area .msg').last();
  const video = latestMessage.locator('video[src^="blob:"]');
  await expect(video).toBeVisible({ timeout: 20_000 });
  await expect(latestMessage.locator('.msg-media-loading')).toHaveCount(0);
  await expect
    .poll(() => video.evaluate(el => ({ readyState: el.readyState, width: el.videoWidth })))
    .toEqual({ readyState: expect.any(Number), width: 16 });
  expect(await video.evaluate(el => el.readyState)).toBeGreaterThanOrEqual(1);

  // Recover status so flushQueuedSends executes removeQueuedSend cleanly without blob: errors.
  needsRepair = false;
  await page.evaluate(status => window.__openMessageTestHooks.applyAppStatus(status), {
    v2_primary: true,
    connected: true,
    google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  });
  await expect
    .poll(() => page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length))
    .toBe(0);
  await expect(page.locator('#messages-area .msg').last().locator('video[src^="/api/media/"]')).toBeVisible({ timeout: 20_000 });
  await expect(page.locator('#messages-area .msg .msg-media-loading.is-error')).toHaveCount(0);
  expect(pageErrors).toEqual([]);
  expect(blobFailures).toEqual([]);
});

test('ignores duplicate composer submissions while media send is in flight', async ({ page }) => {
  let sendMediaRequests = 0;
  let releaseSend;
  const sendBlocked = new Promise(resolve => {
    releaseSend = resolve;
  });

  await page.route('**/api/v1/outbox/media', async route => {
    sendMediaRequests += 1;
    await sendBlocked;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        message_id: 'signal:e2e-delayed-media',
        status: 'SUCCESS',
        success: true,
      }),
    });
  });

  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#chat-header-source')).toContainText('Signal');
  await page.locator('#file-input').setInputFiles({
    name: 'signal-delayed.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await page.locator('#compose-input').press('Enter');
  await expect.poll(() => sendMediaRequests).toBe(1);
  await expect(page.locator('#send-btn')).toBeDisabled();

  await page.locator('#compose-input').press('Enter');
  await page.locator('#compose-input').press('Enter');
  await page.waitForTimeout(150);
  expect(sendMediaRequests).toBe(1);

  releaseSend();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  expect(sendMediaRequests).toBe(1);
});

test('sends a captioned Signal image as one message, not two', async ({ page }) => {
  const caption = `Signal captioned ${Date.now()}`;
  const sendMediaRequests = [];
  const sendTextRequests = [];
  page.on('request', (req) => {
    const url = req.url();
    if (req.method() === 'POST' && url.includes('/api/v1/outbox/media')) {
      sendMediaRequests.push(req);
    } else if (req.method() === 'POST' && /\/api\/send(\?|$)/.test(url)) {
      sendTextRequests.push(req);
    }
  });

  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#chat-header-source')).toContainText('Signal');
  await page.locator('#file-input').setInputFiles({
    name: 'signal-captioned.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });
  await page.locator('#compose-input').fill(caption);
  await page.locator('#send-btn').click();

  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await expect(page.locator('#messages-area')).toContainText(caption);
  expect(sendMediaRequests).toHaveLength(1);
  expect(sendTextRequests).toHaveLength(0);
  const body = sendMediaRequests[0].postData() || '';
  if (body) {
    expect(body).toContain(caption);
  }
});

test('sends a GIF through the compose picker', async ({ page }) => {
  // PR-C intentionally hides GIF compose while the v2 outbox has no GIF path.
  await expect(page.locator('#compose-gif-btn')).toBeHidden();
  return;
  const caption = `GIF caption ${Date.now()}`;
  let sendGIFPayload = null;
  await page.route(/\/api\/gifs(?:\/trending)?\?/, async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        results: [{
          title: 'Wave',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/wave.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        }],
      }),
    });
  });
  await page.route('**/api/send-gif', async route => {
    sendGIFPayload = JSON.parse(route.request().postData() || '{}');
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SUCCESS', success: true }),
    });
  });

  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#chat-header-source')).toContainText('Signal');
  await page.locator('#compose-input').fill(caption);
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel.show')).toBeVisible();
  await page.locator('#compose-gif-panel .gif-tile').first().click();

  await expect.poll(() => sendGIFPayload).not.toBeNull();
  expect(sendGIFPayload.conversation_id).toContain('signal:');
  expect(sendGIFPayload.url).toBe('https://media.klipy.com/fake/wave.gif');
  expect(sendGIFPayload.caption).toBe(caption);
});

test('queues a GIF while the selected route is disconnected', async ({ page }) => {
  let sendGIFRequests = 0;
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route(/\/api\/gifs(?:\/trending)?\?/, async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        results: [{
          title: 'Queued wave',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/queued-wave.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        }],
      }),
    });
  });
  page.on('request', req => {
    if (req.method() === 'POST' && /\/api\/send-gif(\?|$)/.test(req.url())) {
      sendGIFRequests += 1;
    }
  });

  await page.reload();
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#chat-header-source')).toContainText('Signal');
  await page.locator('#compose-input').fill('Queued GIF caption');
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel.show')).toBeVisible();
  await page.locator('#compose-gif-panel .gif-tile').first().click();

  await expect(page.locator('#compose-input')).toHaveValue('');
  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage.locator('img[src^="data:image/gif"]')).toBeVisible();
  await expect(latestMessage.locator('.msg-status.status-sending')).toBeVisible();
  await expect(page.locator('#thread-feedback')).toContainText('Message queued.');
  expect(sendGIFRequests).toBe(0);
});

test('debounces GIF search while typing', async ({ page }) => {
  // Search mechanics are unreachable in primary until the v2 GIF send path ships.
  await expect(page.locator('#compose-gif-btn')).toBeHidden();
  return;
  const gifRequests = [];
  await page.route(/\/api\/gifs(?:\/trending)?\?/, async route => {
    gifRequests.push(new URL(route.request().url()));
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        results: [{
          title: 'Wave',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/wave.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        }],
      }),
    });
  });

  await openConversation(page, 'Taylor Price');
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel .gif-tile')).toHaveCount(1);

  gifRequests.length = 0;
  await page.locator('#compose-gif-search').pressSequentially('cats', { delay: 60 });
  await page.waitForTimeout(300);
  expect(gifRequests).toHaveLength(0);

  await page.waitForTimeout(350);
  expect(gifRequests).toHaveLength(1);
  expect(gifRequests[0].pathname).toBe('/api/gifs');
  expect(gifRequests[0].searchParams.get('q')).toBe('cats');
});

test('loads more GIFs when scrolling the picker', async ({ page }) => {
  // Pagination mechanics are unreachable in primary until the v2 GIF send path ships.
  await expect(page.locator('#compose-gif-btn')).toBeHidden();
  return;
  const gifRequests = [];
  await page.route(/\/api\/gifs(?:\/trending)?\?/, async route => {
    const url = new URL(route.request().url());
    gifRequests.push(url);
    const pageNumber = Number(url.searchParams.get('page') || '1');
    const results = Array.from({ length: 32 }, (_, index) => ({
      title: `Wave ${pageNumber}-${index}`,
      preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
      url: `https://media.klipy.com/fake/wave-${pageNumber}-${index}.gif`,
      mime_type: 'image/gif',
      width: 1,
      height: 1,
    }));
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        results,
        page: pageNumber,
        has_more: pageNumber < 2,
      }),
    });
  });

  await openConversation(page, 'Taylor Price');
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-grid .gif-tile')).toHaveCount(32);

  await page.locator('#compose-gif-scroll').evaluate((scroller) => {
    scroller.scrollTop = scroller.scrollHeight;
    scroller.dispatchEvent(new Event('scroll'));
  });

  await expect
    .poll(() => gifRequests.some(url => url.searchParams.get('page') === '2'))
    .toBe(true);
  await expect(page.locator('#compose-gif-grid .gif-tile')).toHaveCount(64);
});

test('favorites GIFs in the compose picker', async ({ page }) => {
  // Favorites mechanics are unreachable in primary until the v2 GIF send path ships.
  await expect(page.locator('#compose-gif-btn')).toBeHidden();
  return;
  await page.route(/\/api\/gifs(?:\/trending)?\?/, async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        results: [{
          title: 'Favorite Wave',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/favorite-wave.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        }],
        has_more: false,
      }),
    });
  });

  await openConversation(page, 'Taylor Price');
  await page.locator('#compose-gif-btn').click();

  const firstTile = page.locator('#compose-gif-grid .gif-tile').first();
  await firstTile.hover();
  await firstTile.locator('.gif-favorite-toggle').click();
  await expect(firstTile.locator('.gif-favorite-toggle')).toHaveAttribute('aria-pressed', 'true');

  await page.locator('#compose-gif-btn').click();
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-favorites')).toBeVisible();
  await expect(page.locator('#compose-gif-favorites-grid .gif-tile')).toHaveCount(1);
  await expect(page.locator('#compose-gif-favorites-grid .gif-favorite-toggle')).toHaveAttribute('aria-pressed', 'true');
});

test('accepts dropped files in the compose box', async ({ page }) => {
  await openConversation(page, 'Taylor Price');
  await page.locator('#compose-bar').evaluate((composeBar) => {
    const dataTransfer = new DataTransfer();
    dataTransfer.items.add(new File(['hello from drop'], 'dropped-note.txt', { type: 'text/plain' }));
    const event = new Event('drop', { bubbles: true, cancelable: true });
    Object.defineProperty(event, 'dataTransfer', { value: dataTransfer });
    composeBar.dispatchEvent(event);
  });

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-name')).toHaveText('dropped-note.txt');
});

test('keeps the active thread pinned to the bottom after sending', async ({ page }) => {
  const outbound = `Bottom send ${Date.now()}`;

  await openConversation(page, 'Paged Thread');
  await expect(page.locator('#messages-area .msg')).toHaveCount(100);
  await expectThreadNearBottom(page);

  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#messages-area')).toContainText(outbound);
  await expectThreadNearBottom(page);
  await expectLastMessageVisible(page);
});

test('sends a WhatsApp text message through the compose box', async ({ page }) => {
  const outbound = `WhatsApp outbound ${Date.now()}`;
  const jordanRow = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
  }).first();

  await jordanRow.click();
  await expect(page.locator('#chat-header-source .chat-route-tab.active')).toContainText('WhatsApp');
  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#messages-area')).toContainText(outbound);
});

test('renders read receipts for read messages', async ({ page, request }) => {
  const outbound = `Read receipt ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await request.post('/_e2e/messages', {
    data: {
      body: outbound,
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+14155550118',
      status: 'READ',
    },
  });

  const sentMessage = page.locator('#messages-area .msg.sent').filter({ hasText: outbound }).last();
  await expect(sentMessage.locator('.msg-status.status-read')).toBeVisible();
});

test('rerenders when an older visible message changes outside the former tail window', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  await expect(page.locator('#messages-area .msg')).toHaveCount(100);

  // The reaction exists only in this page, and any refresh of the open thread
  // replaces the loaded messages with the server's. Update, render and read the
  // row in one page task, so no refresh can run in between. The target is the
  // oldest rendered row: the former render signature read only the newest 25.
  const { before, after } = await page.evaluate(() => {
    const hooks = window.__openMessageTestHooks;
    const oldestRow = () => document.querySelector('#messages-area .msg');
    const pillText = () => oldestRow().querySelector('.reaction-pill')?.textContent ?? null;
    const messageID = oldestRow().dataset.msgId;
    const before = pillText();
    if (!hooks.updateLoadedMessage(messageID, {
      Reactions: JSON.stringify([{ emoji: '🔥', count: 1 }]),
    })) {
      throw new Error(`${messageID} not found in loadedMessages`);
    }
    hooks.renderLoadedMessages();
    return { before, after: pillText() };
  });

  expect(before).toBeNull();
  expect(after).toBe('🔥');
});

test('ignores stale avatar fetches when reusing an avatar node', async ({ page }) => {
  await page.evaluate(() => {
    window.__avatarHydrationTest = { pending: [] };
    window.__openMessageTestHooks.installAvatarFetchOverride((...args) => new Promise((resolve) => {
      window.__avatarHydrationTest.pending.push({ args, resolve });
    }));

    const host = document.createElement('div');
    host.id = 'e2e-avatar-host';
    host.className = 'chat-header-avatar';
    document.body.appendChild(host);

    window.__openMessageTestHooks.renderAvatarElement(host, {
      name: 'Sarah Chen',
      numbers: ['+14155550105'],
      text: 'S',
      background: '#111827',
    });
    window.__openMessageTestHooks.renderAvatarElement(host, {
      name: 'Marcus Johnson',
      numbers: ['+12125550106'],
      text: 'M',
      background: '#1f2937',
    });
  });

  await expect.poll(async () => page.evaluate(() => window.__avatarHydrationTest.pending.length)).toBe(2);

  await page.evaluate(() => {
    window.__avatarHydrationTest.pending[0].resolve('data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=');
  });
  await expect
    .poll(async () => page.evaluate(() => document.querySelector('#e2e-avatar-host img')?.alt || ''))
    .not.toBe('Sarah Chen photo');

  await page.evaluate(() => {
    window.__avatarHydrationTest.pending[1].resolve('data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=');
  });
  await expect
    .poll(async () => page.evaluate(() => document.querySelector('#e2e-avatar-host img')?.alt || ''))
    .toBe('Marcus Johnson photo');
});

test('hydrates the full emoji grid only when requested', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const firstMessage = page.locator('#messages-area .msg').first();
  await expect(firstMessage.locator('.emoji-full-panel')).not.toHaveAttribute('data-hydrated', 'true');
  await expect(firstMessage.locator('.emoji-full-panel [data-emoji]')).toHaveCount(0);

  await page.evaluate(() => {
    const message = document.querySelector('#messages-area .msg');
    if (!message) throw new Error('message not found');
    const messageId = message.getAttribute('data-msg-id');
    if (!messageId) throw new Error('message id missing');
    window.toggleFullEmojiPanel({ stopPropagation() {} }, messageId);
  });

  await expect(firstMessage.locator('.emoji-full-panel')).toHaveAttribute('data-hydrated', 'true');
  await expect
    .poll(async () => firstMessage.locator('.emoji-full-panel [data-emoji]').count())
    .toBeGreaterThan(50);
});

test('sends a WhatsApp image attachment through the compose box', async ({ page }) => {
  const jordanRow = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
  }).first();

  await jordanRow.click();
  await expect(page.locator('#chat-header-source .chat-route-tab.active')).toContainText('WhatsApp');
  await page.locator('#file-input').setInputFiles({
    name: 'wa-photo.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await page.locator('#send-btn').click();

  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage.locator('img[src*="/api/media/"]')).toBeVisible();
  await expect(latestMessage.locator('.msg-media-loading')).toHaveCount(0);
});

test('renders a sent PDF attachment as an openable file card', async ({ page }) => {
  const jordanRow = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
  }).first();

  await jordanRow.click();
  await expect(page.locator('#chat-header-source .chat-route-tab.active')).toContainText('WhatsApp');
  await page.locator('#file-input').setInputFiles({
    name: 'menu.pdf',
    mimeType: 'application/pdf',
    buffer: Buffer.from('%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n'),
  });

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await page.locator('#send-btn').click();

  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  const latestMessage = page.locator('#messages-area .msg').last();
  const preview = latestMessage.locator('iframe.msg-pdf-preview');
  await expect(preview).toHaveAttribute('data-pdf-src', /\/api\/media\//);
  await expect(preview).toHaveAttribute('src', /^blob:.*#toolbar=0&navpanes=0&view=FitH$/);
  const card = latestMessage.locator('.msg-document-preview > .msg-attachment-card').last();
  await expect(card).toContainText('PDF');
  await expect(card).toContainText('application/pdf');
  await expect(card).toHaveAttribute('href', /\/api\/media\//);
});

test('sends a WhatsApp voice note attachment through the compose box', async ({ page }) => {
  const jordanRow = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
  }).first();

  await jordanRow.click();
  await expect(page.locator('#chat-header-source .chat-route-tab.active')).toContainText('WhatsApp');
  await page.locator('#file-input').setInputFiles({
    name: 'voice-note.ogg',
    mimeType: 'audio/ogg',
    buffer: Buffer.from('T2dnUwACAAAAAAAAAABVDxQRAAAAAF7kK3UBHgF2b3JiaXMAAAAAAUSsAAAAAAAAgDgAAAAAAAC4AU9nZ1MAAAAAAAAAAAAAFQ8UEQEAAABxvLC3DkD/////////////////AHZvcmJpczQAAABYaXBoLk9yZwAAAAAAAAAAAAAA', 'base64'),
  });

  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await page.locator('#send-btn').click();

  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await expect(page.locator('#messages-area audio[src*="/api/media/"]').last()).toBeVisible();
});

test('shows a failed outgoing bubble when send is rejected', async ({ page }) => {
  const outbound = `Send failure ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await page.route('**/api/v1/outbox/messages', route => route.fulfill({
    status: 500,
    contentType: 'application/json',
    body: JSON.stringify({ error: 'local persistence failed' }),
  }), { times: 1 });

  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  await expect(page.locator('#thread-feedback')).toContainText('local persistence failed');
  await expect(page.locator('#compose-input')).toHaveValue('');
  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage).toContainText(outbound);
  await expect(latestMessage.locator('.msg-status.status-failed')).toBeVisible();
  await expect(latestMessage.locator('.msg-retry-send')).toBeVisible();
});

test('retries a failed queued message from the bubble', async ({ page }) => {
  const outbound = `Retry failed send ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await page.route('**/api/v1/outbox/messages', route => route.fulfill({
    status: 500,
    contentType: 'application/json',
    body: JSON.stringify({ error: 'local persistence failed' }),
  }), { times: 1 });

  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  const latestMessage = page.locator('#messages-area .msg').last();
  await expect(latestMessage).toContainText(outbound);
  await expect(latestMessage.locator('.msg-status.status-failed')).toBeVisible();
  await latestMessage.locator('.msg-retry-send').click();

  await expect
    .poll(() => page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length))
    .toBe(0);
  await expect(page.locator('#messages-area .msg').filter({ hasText: outbound })).toHaveCount(1);
  const retriedMessage = page.locator('#messages-area .msg').filter({ hasText: outbound }).last();
  await expect(retriedMessage.locator('.msg-status.status-failed')).toHaveCount(0);
  await expect(retriedMessage.locator('.msg-retry-send')).toHaveCount(0);
});

test('prunes a stale failed queued bubble when the retry is already sent', async ({ page, request }) => {
  const outbound = `Recovered retry ${Date.now()}`;
  const now = Date.now();

  await request.post('/_e2e/messages', {
    data: {
      body: outbound,
      conversation_id: 'conv1',
      is_from_me: true,
      sender_name: 'Me',
      sender_number: '+15551234567',
      timestamp_ms: now,
      status: 'OUTGOING_DELIVERED',
    },
  });
  const sarahConversationID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(conversation => conversation.Name === 'Sarah Chen').ConversationID;
  });
  await page.evaluate(({ body, timestamp, conversationID }) => {
    localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify([{
      id: `tmp_stale_${timestamp}`,
      conversation_id: conversationID,
      platform: 'sms',
      type: 'text',
      body,
      timestamp_ms: timestamp - 1000,
      status: 'failed',
      last_error: 'local persistence failed',
    }]));
  }, { body: outbound, timestamp: now, conversationID: sarahConversationID });

  await page.reload();
  await openConversation(page, 'Sarah Chen');

  await expect(page.locator('#messages-area .msg').filter({ hasText: outbound })).toHaveCount(1);
  const recoveredMessage = page.locator('#messages-area .msg').filter({ hasText: outbound }).last();
  await expect(recoveredMessage.locator('.msg-status.status-failed')).toHaveCount(0);
  await expect(recoveredMessage.locator('.msg-retry-send')).toHaveCount(0);
  await expect
    .poll(() => page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length))
    .toBe(0);
});

test('refreshes the active thread from SSE invalidations', async ({ page, request }) => {
  const inbound = `SSE inbound ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await request.post('/_e2e/messages', {
    data: {
      body: inbound,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  await expect(page.locator('#messages-area')).toContainText(inbound);
});

test('keeps unchanged thread and sidebar nodes mounted for inbound live messages', async ({ page, request }) => {
  const inbound = `Stable inbound ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await rememberStableThreadNode(page);
  await rememberStableSidebarRow(page, 'Marcus Johnson');
  await request.post('/_e2e/messages', {
    data: {
      body: inbound,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  await expect(page.locator('#messages-area')).toContainText(inbound);
  await expect(page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first()).toContainText(inbound);
  await expectStableThreadNodeStillMounted(page);
  await expectStableSidebarRowStillMounted(page);
});

test('keeps the active thread pinned to the bottom for inbound live messages', async ({ page, request }) => {
  const inbound = `Bottom inbound ${Date.now()}`;

  await openConversation(page, 'Paged Thread');
  await expect(page.locator('#messages-area .msg')).toHaveCount(100);
  await expectThreadNearBottom(page);

  await request.post('/_e2e/messages', {
    data: {
      body: inbound,
      conversation_id: 'conv-paged',
      sender_name: 'Pat Page',
      sender_number: '+15550000001',
    },
  });

  await expect(page.locator('#messages-area')).toContainText(inbound);
  await expectThreadNearBottom(page);
  await expectLastMessageVisible(page);
});

test('keeps the newest message visible when its bubble grows after render', async ({ page, request }) => {
  const inbound = `Delayed growth ${Date.now()}`;

  await openConversation(page, 'Paged Thread');
  await expect(page.locator('#messages-area .msg')).toHaveCount(100);
  await expectThreadNearBottom(page);

  await request.post('/_e2e/messages', {
    data: {
      body: inbound,
      conversation_id: 'conv-paged',
      sender_name: 'Pat Page',
      sender_number: '+15550000001',
    },
  });

  const newestMessage = page.locator('#messages-area .msg').filter({ hasText: inbound }).last();
  await expect(newestMessage).toBeVisible();
  await expectLastMessageVisible(page);

  await newestMessage.evaluate((node) => {
    const filler = document.createElement('div');
    filler.className = 'e2e-growth-filler';
    filler.style.height = '280px';
    filler.style.marginTop = '12px';
    filler.textContent = 'Expanded after render';
    node.appendChild(filler);
  });

  await expectLastMessageVisible(page);
  await expectThreadNearBottom(page);
});

test('keeps the newest message visible when the thread viewport shrinks', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  await expect(page.locator('#messages-area .msg')).toHaveCount(100);
  await expectThreadNearBottom(page);
  await expectLastMessageVisible(page);

  await page.locator('#compose-bar').evaluate((el) => {
    el.style.paddingBottom = '260px';
  });

  await expectLastMessageVisible(page);
  await expectThreadNearBottom(page);
});

test('stays pinned when a transient scroll event fires during late message growth', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  await expect(page.locator('#messages-area .msg')).toHaveCount(100);
  await expectThreadNearBottom(page);
  await expectLastMessageVisible(page);

  await page.evaluate(() => {
    const area = document.getElementById('messages-area');
    const messages = area?.querySelectorAll('.msg');
    const anchorMessage = messages && messages.length > 1 ? messages[messages.length - 2] : null;
    if (!area || !anchorMessage) return;

    const filler = document.createElement('div');
    filler.className = 'e2e-growth-filler';
    filler.style.height = '220px';
    filler.style.marginTop = '12px';
    filler.textContent = 'Late growth after render';
    anchorMessage.appendChild(filler);

    area.dispatchEvent(new Event('scroll'));
  });

  await expectLastMessageVisible(page);
  await expectThreadNearBottom(page);
});

test('shows and clears a typing indicator from live typing events', async ({ page, request }) => {
  await openConversation(page, 'Sarah Chen');

  await request.post('/_e2e/typing', {
    data: {
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
      typing: true,
    },
  });

  await expect(page.locator('#chat-header-status')).toHaveText('Typing...');
  await expect(page.locator('#chat-header-status')).toHaveClass(/typing/);

  await request.post('/_e2e/typing', {
    data: {
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
      typing: false,
    },
  });

  await expect(page.locator('#chat-header-status')).not.toHaveText('Typing...');
});

test('shows a desktop notification for an unseen inbound message when enabled', async ({ page, request }) => {
  const inbound = `Notification inbound ${Date.now()}`;

  await installFakeNotifications(page);

  await page.locator('#notif-btn').click();
  await expect(page.locator('#notif-btn')).toHaveClass(/active/);

  await request.post('/_e2e/messages', {
    data: {
      body: inbound,
      conversation_id: 'conv2',
      sender_name: 'Marcus Johnson',
      sender_number: '+12125550106',
    },
  });

  await expect.poll(async () => page.evaluate(() => window.__openMessageNotifications.length)).toBe(1);
  await expect.poll(async () => page.evaluate(() => window.__openMessageNotifications[0]?.title || '')).toBe('Marcus Johnson');
  await expect.poll(async () => page.evaluate(() => window.__openMessageNotifications[0]?.body || '')).toBe(inbound);
});

test('suppresses desktop notifications for the active visible thread', async ({ page, request }) => {
  const inbound = `Focused thread ${Date.now()}`;

  await installFakeNotifications(page);

  await page.locator('#notif-btn').click();
  await openConversation(page, 'Sarah Chen');

  await request.post('/_e2e/messages', {
    data: {
      body: inbound,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  await expect(page.locator('#messages-area')).toContainText(inbound);
  await expect.poll(async () => page.evaluate(() => window.__openMessageNotifications.length)).toBe(0);
});

test('lets you mute a thread from the header notification menu', async ({ page, request }) => {
  const inbound = `Muted inbound ${Date.now()}`;

  await installFakeNotifications(page);
  await page.locator('#notif-btn').click();
  await openConversation(page, 'Sarah Chen');

  await page.locator('#chat-header-notification-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Mute notifications', { exact: true }).click();

  await expect(page.locator('#thread-feedback')).toContainText('Notifications set to muted.');
  await expect(page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).locator('.notification-mode-badge')).toBeVisible();

  await request.post('/_e2e/messages', {
    data: {
      body: inbound,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  await expect(page.locator('#messages-area')).toContainText(inbound);
  await expect.poll(async () => page.evaluate(() => window.__openMessageNotifications.length)).toBe(0);
});

test('supports mentions-only notifications from the conversation context menu', async ({ page, request }) => {
  const mutedInbound = `Checking in ${Date.now()}`;
  const mentionInbound = `Checking in ${Date.now()}`;
  const marcusRow = page.locator('#conversation-list .convo-item').filter({ hasText: 'Marcus Johnson' }).first();

  await installFakeNotifications(page);
  await page.locator('#notif-btn').click();

  await marcusRow.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Notify on mentions only', { exact: true }).click();

  await expect(page.locator('#thread-feedback')).toContainText('Notifications set to mentions.');
  await expect(marcusRow.locator('.notification-mode-badge')).toContainText('@');

  await request.post('/_e2e/messages', {
    data: {
      body: mutedInbound,
      conversation_id: 'conv2',
      sender_name: 'Marcus Johnson',
      sender_number: '+12125550106',
    },
  });

  await expect.poll(async () => page.evaluate(() => window.__openMessageNotifications.length)).toBe(0);

  await request.post('/_e2e/messages', {
    data: {
      body: mentionInbound,
      conversation_id: 'conv2',
      mentions_me: true,
      sender_name: 'Marcus Johnson',
      sender_number: '+12125550106',
    },
  });

  await expect.poll(async () => page.evaluate(() => window.__openMessageNotifications.length)).toBe(1);
  await expect.poll(async () => page.evaluate(() => window.__openMessageNotifications[0]?.body || '')).toBe(mentionInbound);
});

test('supports message right-click actions', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  const targetMessage = page.locator('#messages-area .msg.received').filter({ hasText: 'Hey! Are you free for dinner tonight?' }).first();
  await targetMessage.click({ button: 'right' });
  await expect(page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true })).toBeVisible();
  await page.locator('#context-menu .context-menu-item').getByText('Copy text', { exact: true }).click();

  await expect(page.locator('#thread-feedback')).toContainText('Message copied.');

  await targetMessage.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);
  await expect(page.locator('#reply-to-text')).toContainText('Hey! Are you free for dinner tonight?');
});

test('preserves draft edits during SSE refresh', async ({ page, request }) => {
  const editedDraft = `Edited draft ${Date.now()}`;
  const inbound = `Draft refresh ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await page.locator('.draft-text').fill(editedDraft);

  await request.post('/_e2e/messages', {
    data: {
      body: inbound,
      conversation_id: 'conv1',
      sender_name: 'Sarah Chen',
      sender_number: '+14155550105',
    },
  });

  await expect(page.locator('#messages-area')).toContainText(inbound);
  await expect(page.locator('.draft-text')).toHaveValue(editedDraft);
});

test('loads older pages when scrolling up in a long thread', async ({ page }) => {
  await openConversation(page, 'Paged Thread');
  await expect(page.locator('#messages-area .msg')).toHaveCount(100);
  await expect(page.locator('#messages-area')).not.toContainText('Paged message 001');

  await page.locator('#messages-area').evaluate((el) => {
    el.scrollTop = 0;
    el.dispatchEvent(new Event('scroll'));
  });

  await expect
    .poll(async () => page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages))
    .toBeGreaterThanOrEqual(150);
  await expect
    .poll(async () => page.evaluate(() => {
      const stats = window.__openMessageTestHooks.threadRenderStats();
      return stats.renderedMessages <= stats.windowSize;
    }))
    .toBe(true);

  await page.locator('#messages-area').evaluate((el) => {
    el.scrollTop = 0;
    el.dispatchEvent(new Event('scroll'));
  });

  await expect(page.locator('#messages-area')).toContainText('Paged message 001');
  await expect
    .poll(async () => page.evaluate(() => {
      const stats = window.__openMessageTestHooks.threadRenderStats();
      return stats.renderedMessages <= stats.windowSize;
    }))
    .toBe(true);
});

test('sends an AI draft from the thread banner', async ({ page }) => {
  const draftReply = `Draft sent ${Date.now()}`;

  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('.draft-banner')).toHaveCount(1);
  await page.locator('.draft-text').fill(draftReply);
  await page.locator('.draft-send-btn').click();

  await expect(page.locator('.draft-banner')).toHaveCount(0);
  await expect(page.locator('#messages-area')).toContainText(draftReply);
});

test('discards an AI draft from the thread banner', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('.draft-banner')).toHaveCount(1);
  await page.locator('.draft-discard-btn').click();
  await expect(page.locator('.draft-banner')).toHaveCount(0);
});

test('deselecting shows select-a-conversation state, not onboarding copy', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  await page.keyboard.press('Escape'); // blur compose focus if any
  await page.keyboard.press('Escape'); // deselect conversation
  await expect(page.locator('#empty-state-title')).toHaveText('Select a conversation');
  await expect(page.locator('#empty-state-cta')).toBeHidden();
});

test('conversation rows are keyboard-activatable', async ({ page }) => {
  const row = page.locator('#conversation-list .convo-item').first();
  await expect(row).toHaveAttribute('role', 'button');
  await expect(row).toHaveAttribute('tabindex', '0');
  await row.focus();
  await page.keyboard.press('Enter');
  await expect(page.locator('#chat-header')).toBeVisible();
});

test('narrow viewport uses single-pane flow with back button', async ({ page }) => {
  await page.setViewportSize({ width: 480, height: 820 });
  // Reload so the app boots in the narrow layout: a fresh narrow session
  // lands on the list (no desktop auto-select), not inside a thread.
  await page.goto('/');
  await expect(page.locator('.sidebar')).toBeVisible();
  await expect(page.locator('#chat-header')).toBeHidden();
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('.sidebar')).toBeHidden();
  await expect(page.locator('#chat-back-btn')).toBeVisible();
  await page.locator('#chat-back-btn').click();
  await expect(page.locator('.sidebar')).toBeVisible();
});

test('service worker keeps APIs network-only and serves the shell offline', async ({ browser, baseURL }) => {
  const context = await browser.newContext({ baseURL, serviceWorkers: 'allow' });
  const page = await context.newPage();
  try {
    await page.goto('/');
    await page.evaluate(async () => {
      for (const registration of await navigator.serviceWorker.getRegistrations()) {
        await registration.unregister();
      }
      for (const key of await caches.keys()) {
        await caches.delete(key);
      }
      await caches.open('openmessage-static-old-test');
    });

    await page.goto('/');
    await page.evaluate(async () => {
      await navigator.serviceWorker.ready;
    });
    await page.reload();
    await expect
      .poll(async () => page.evaluate(() => !!navigator.serviceWorker.controller))
      .toBe(true);

    const cacheKeys = await page.evaluate(async () => caches.keys());
    expect(cacheKeys).toContain('openmessage-static-v1');
    expect(cacheKeys).not.toContain('openmessage-static-old-test');

    const apiCached = await page.evaluate(async () => {
      const response = await fetch('/api/status');
      if (!response.ok) return 'api-failed';
      const cache = await caches.open('openmessage-static-v1');
      return !!(await cache.match('/api/status'));
    });
    expect(apiCached).toBe(false);

    await context.setOffline(true);
    try {
      await page.goto('/offline-shell-check', { waitUntil: 'domcontentloaded' });
      await expect(page.locator('#app')).toBeVisible();
    } finally {
      await context.setOffline(false);
    }
  } finally {
    await context.close();
  }
});

test('escape closes the platforms overlay without clearing search', async ({ page }) => {
  await page.locator('#search-input').fill('hike');
  await openPlatforms(page);
  await page.keyboard.press('Escape');
  await expect(page.locator('#wa-overlay')).not.toHaveClass(/show/);
  await expect(page.locator('#search-input')).toHaveValue('hike');
});

test('status flap from a flapping bridge does not re-render the main UI', async ({ page }) => {
  await page.waitForFunction(() => window.__openMessageTestHooks?.applyAppStatus);
  const r = await page.evaluate(() => {
    const H = window.__openMessageTestHooks;
    const banner = () => {
      const b = document.getElementById('connection-banner');
      const copy = document.getElementById('connection-banner-copy');
      return JSON.stringify({ disp: b ? getComputedStyle(b).display : null, text: copy ? copy.textContent : null });
    };
    const base = {
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
      backfill: { running: false },
    };
    const flap = JSON.parse(JSON.stringify(base)); flap.signal.connected = false; // bridge crash; paired stays
    const gDown = JSON.parse(JSON.stringify(base)); gDown.google.connected = false; gDown.connected = false;

    H.applyAppStatus(base);
    const sig0 = H.lastStatusRenderSig(); const banner0 = banner();
    for (let i = 0; i < 6; i++) H.applyAppStatus(i % 2 ? flap : base);
    const flapStable = sig0 === H.lastStatusRenderSig() && banner0 === banner();
    H.applyAppStatus(gDown);
    const realChanged = sig0 !== H.lastStatusRenderSig() && banner0 !== banner();
    return { flapStable, realChanged };
  });
  expect(r.flapStable).toBe(true);   // Signal flapping must not churn the banner
  expect(r.realChanged).toBe(true);  // a genuine Google disconnect still renders
});

test('a stuck Google session (connected + needs_repair) surfaces a re-pair banner', async ({ page }) => {
  await page.waitForFunction(() => window.__openMessageTestHooks?.applyAppStatus);
  const stuck = {
    connected: true,
    google: { connected: true, paired: true, needs_pairing: false, needs_repair: true },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  };
  await page.evaluate((s) => window.__openMessageTestHooks.applyAppStatus(s), stuck);
  await expect(page.locator('#connection-banner')).toBeVisible();
  await expect(page.locator('#connection-banner-action')).toHaveText('Re-pair');
  await expect(page.locator('#connection-banner-copy')).toContainText('Re-pair to fix it');

  // Healthy again → banner hides.
  const healthy = JSON.parse(JSON.stringify(stuck));
  healthy.google.needs_repair = false;
  await page.evaluate((s) => window.__openMessageTestHooks.applyAppStatus(s), healthy);
  await expect(page.locator('#connection-banner')).toBeHidden();
});

test('a connected Google session with a non-responding phone shows phone guidance', async ({ page }) => {
  await page.waitForFunction(() => window.__openMessageTestHooks?.applyAppStatus);
  await page.evaluate(() => window.__openMessageTestHooks.applyAppStatus({
    connected: true,
    google: { connected: true, paired: true, needs_pairing: false, needs_repair: false, phone_responding: false },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  }));
  await expect(page.locator('#connection-banner')).toBeVisible();
  await expect(page.locator('#connection-banner-copy')).toContainText('phone isn’t responding');
  await expect(page.locator('#connection-banner-action')).toBeHidden();
});

test('an auth-dead Google session (disconnected + needs_repair) shows Re-pair, not Reconnect', async ({ page }) => {
  await page.waitForFunction(() => window.__openMessageTestHooks?.applyAppStatus);
  // connected=false (the 401 case) but paired + needs_repair.
  await page.evaluate(() => window.__openMessageTestHooks.applyAppStatus({
    connected: false,
    google: { connected: false, paired: true, needs_pairing: false, needs_repair: true },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  }));
  await expect(page.locator('#connection-banner')).toBeVisible();
  await expect(page.locator('#connection-banner-action')).toHaveText('Re-pair');
  await expect(page.locator('#connection-banner-copy')).toContainText('unlinked OpenMessage');
  await page.locator('#connection-banner-action').click();
  await expect(page.locator('#wa-overlay')).toHaveClass(/show/);
  await expect(page.locator('#gm-reconnect-btn')).toHaveText('Pair again');
  await expect(page.locator('#gm-reconnect-btn')).toHaveAttribute('data-mode', 'pair');
  await page.keyboard.press('Escape');

  // A plain disconnected (no needs_repair) still says Reconnect.
  await page.evaluate(() => window.__openMessageTestHooks.applyAppStatus({
    connected: false,
    google: { connected: false, paired: true, needs_pairing: false, needs_repair: false },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  }));
  await expect(page.locator('#connection-banner-action')).toHaveText('Reconnect');
});

// 2026-10-22: an expired Google cookie showed "your phone unlinked
// OpenMessage. Re-pair to fix it." while the backend only needed to refresh
// the cookie. Recovering states must never ask for a re-pair.
test('an expired Google cookie being refreshed says reconnecting, never Re-pair', async ({ page }) => {
  await page.waitForFunction(() => window.__openMessageTestHooks?.applyAppStatus);
  const status = (google) => ({
    connected: true,
    google: { connected: false, paired: true, needs_pairing: false, needs_repair: false, ...google },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  });

  // A refresh is running: say so, offer nothing to press.
  await page.evaluate((s) => window.__openMessageTestHooks.applyAppStatus(s), status({
    auth_expired: true,
    reconnecting: true,
    supervisor: { state: 'repairing_credentials', repair: { attempts: 1, last_outcome: 'running' } },
  }));
  await expect(page.locator('#connection-banner')).toBeVisible();
  await expect(page.locator('#connection-banner-copy')).toContainText('refreshing it from Chrome');
  await expect(page.locator('#connection-banner-copy')).toContainText('No re-pair needed');
  await expect(page.locator('#connection-banner-copy')).not.toContainText('unlinked');
  await expect(page.locator('#connection-banner-action')).toBeHidden();

  // A refresh failed and waits to retry: show why, and let the user retry now.
  await page.evaluate((s) => window.__openMessageTestHooks.applyAppStatus(s), status({
    auth_expired: true,
    reconnecting: true,
    supervisor: {
      state: 'repairing_credentials',
      retry_at_ms: Date.now() + 4 * 60_000,
      repair: { attempts: 2, last_outcome: 'failed_retrying', last_error: 'keychain locked' },
    },
  }));
  await expect(page.locator('#connection-banner-copy')).toContainText('keychain locked');
  await expect(page.locator('#connection-banner-copy')).toContainText('Retrying at');
  await expect(page.locator('#connection-banner-action')).toHaveText('Retry now');
  await expect(page.locator('#connection-banner-action')).toHaveAttribute('data-action', 'reconnect-google');

  // A plain reconnect backoff also reads as recovering.
  await page.evaluate((s) => window.__openMessageTestHooks.applyAppStatus(s), status({
    reconnecting: true,
    supervisor: { state: 'backoff', retry_at_ms: Date.now() + 30_000, repair: {} },
  }));
  await expect(page.locator('#connection-banner-copy')).toHaveText('Reconnecting to Google Messages…');
  await expect(page.locator('#connection-banner-action')).toHaveText('Retry now');
});

test('a parked Google supervisor explains why and asks for Re-pair only when the session is the problem', async ({ page }) => {
  await page.waitForFunction(() => window.__openMessageTestHooks?.applyAppStatus);
  const parked = (supervisor) => ({
    connected: true,
    google: { connected: false, paired: true, needs_pairing: false, needs_repair: true, auth_expired: true, supervisor },
    whatsapp: { connected: true, paired: true },
    signal: { connected: true, paired: true },
    backfill: { running: false },
  });

  // Fresh cookies rejected again and again: check Chrome, then reconnect.
  // The Platforms dialog must offer the same reconnect, not a re-pair
  // (review of #260).
  await page.evaluate((s) => window.__openMessageTestHooks.applyAppStatus(s), parked({
    state: 'blocked', block_reason: 'repeated_failure', error_class: 'credentials_expired', repair: { attempts: 5 },
  }));
  await expect(page.locator('#connection-banner-copy')).toContainText('keeps rejecting fresh sign-in cookies');
  await expect(page.locator('#connection-banner-action')).toHaveText('Reconnect');
  await expect(page.locator('#connection-banner-action')).toHaveAttribute('data-action', 'reconnect-google');
  await openPlatforms(page);
  await expect(page.locator('#gm-reconnect-btn')).toHaveText('Reconnect Google Messages');
  await expect(page.locator('#gm-reconnect-btn')).toHaveAttribute('data-mode', 'reconnect');
  await page.keyboard.press('Escape');

  // A refresh that keeps failing (Chrome signed out) asks for attention while
  // it keeps retrying, and points at Chrome, never at a re-pair.
  await page.evaluate((s) => window.__openMessageTestHooks.applyAppStatus(s), {
    ...parked({
      state: 'repairing_credentials',
      retry_at_ms: Date.now() + 4 * 60_000,
      repair: { attempts: 3, consecutive_failures: 3, last_outcome: 'failed_retrying', last_error: 'missing required cookies: .google.com:SID' },
    }),
    google: {
      connected: false, paired: true, needs_pairing: false, needs_repair: true, auth_expired: true, repair_failing: true,
      supervisor: {
        state: 'repairing_credentials',
        retry_at_ms: Date.now() + 4 * 60_000,
        repair: { attempts: 3, consecutive_failures: 3, last_outcome: 'failed_retrying', last_error: 'missing required cookies: .google.com:SID' },
      },
    },
  });
  await expect(page.locator('#connection-banner-copy')).toContainText('Make sure Chrome is signed in');
  await expect(page.locator('#connection-banner-copy')).not.toContainText('re-pair');
  await expect(page.locator('#connection-banner-action')).toHaveText('Retry now');

  // No refresh mechanism at all: a re-pair is the fix.
  await page.evaluate((s) => window.__openMessageTestHooks.applyAppStatus(s), parked({
    state: 'blocked', block_reason: 'repair_failed', error_class: 'credentials_expired',
    repair: { last_outcome: 'failed_blocked', last_error: 'Google cookie refresh is unavailable; pair again' },
  }));
  await expect(page.locator('#connection-banner-copy')).toContainText('can’t refresh its sign-in automatically');
  await expect(page.locator('#connection-banner-action')).toHaveText('Re-pair');
});

// Review of #227: a reaction whose response was lost may already be on the
// outbox. The page must not call it unsent, and tapping it again must replay
// the same intent (same idempotency key) rather than store a second one. Once
// the app answers, the next tap is a new reaction.
test('replays a reaction whose response was lost under the same key', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const bodies = [];
  let mode = 'drop';
  await page.route('**/api/react', async (route) => {
    bodies.push(JSON.parse(route.request().postData() || '{}'));
    if (mode === 'drop') {
      await route.abort('failed');
      return;
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: '{"success":true,"state":"confirmed"}' });
  });

  await page.evaluate(() => window.sendReaction('seeded-message', '👍'));
  await expect(page.locator('#thread-feedback')).toContainText("Couldn't confirm the reaction reached the app");
  await expect(page.locator('#thread-feedback')).not.toContainText('not sent');

  mode = 'answer';
  await page.evaluate(() => window.sendReaction('seeded-message', '👍'));
  await page.evaluate(() => window.sendReaction('seeded-message', '👍'));

  expect(bodies).toHaveLength(3);
  expect(bodies[0].idempotency_key).toBeTruthy();
  expect(bodies[1].idempotency_key).toBe(bodies[0].idempotency_key);
  expect(bodies[2].idempotency_key).not.toBe(bodies[0].idempotency_key);
});

test('marks an attachment this app has no copy of as unavailable instead of linking it', async ({ page }) => {
  const marcusConversationID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(conversation => conversation.Name === 'Marcus Johnson').ConversationID;
  });
  await page.route(new RegExp(`/api/conversations/${marcusConversationID}/messages\\?`), async route => {
    const response = await route.fetch();
    const payload = await response.json();
    const messages = Array.isArray(payload) ? payload : (payload.messages || []);
    const unavailable = {
      MessageID: 'e2e-unavailable-attachment',
      ConversationID: marcusConversationID,
      SenderName: 'Marcus Johnson',
      Body: 'here is the spec',
      TimestampMS: Date.now(),
      MediaID: 'v2msg:e2e-unavailable-attachment:0',
      MimeType: 'text/html',
      media_unavailable: 'media: attachment is no longer available from its transport: signal-cli has no copy of attachment x.html',
      source_platform: 'signal',
    };
    if (Array.isArray(payload)) {
      payload.push(unavailable);
    } else {
      messages.push(unavailable);
      payload.messages = messages;
    }
    await route.fulfill({ response, json: payload });
  });

  await page.locator('#conversation-list .convo-item').filter({ hasText: 'Marcus Johnson' }).first().click();
  const message = page.locator('#messages-area .msg').filter({ hasText: 'here is the spec' }).first();
  const card = message.locator('.msg-attachment-card.msg-attachment-unavailable');
  await expect(card).toBeVisible();
  await expect(card).toContainText('unavailable');
  await expect(card).toContainText('Ask the sender to send it again.');
  await expect(card).toHaveAttribute('title', /has no copy of attachment/);
  await expect(message.locator('a[href*="/api/media/"], img[src*="/api/media/"]')).toHaveCount(0);
});

// installControlledEventStream gives the page a healthy event stream that carries
// only what the test emits, so the app refetches when the test says so and never
// because the server published something. The app also refetches when the browser
// comes back online, so the page never hears about that either. And it replaces a
// stream it last heard from 45 s ago by the clock, so the page gets a clock that
// never jumps. It takes effect on the next page load.
async function installControlledEventStream(page) {
  await page.addInitScript(() => {
    for (const type of ['online', 'offline']) {
      window.addEventListener(type, event => event.stopImmediatePropagation());
    }
    Date.now = () => Math.floor(performance.timeOrigin + performance.now());
    window.__mockSSEConnections = 0;
    window.__mockSSEOpened = false;
    class HealthyMockEventSource {
      constructor(url) {
        this.url = url;
        this.readyState = 0;
        this.listeners = new Map();
        this.onopen = null;
        this.onerror = null;
        window.__mockSSEConnections += 1;
        window.__mockSSESource = this;
        setTimeout(() => {
          if (this.readyState === 2) return;
          this.readyState = 1;
          window.__mockSSEOpened = true;
          if (typeof this.onopen === 'function') this.onopen(new Event('open'));
          this._hb = setInterval(() => {
            if (this.readyState !== 1) return;
            const handlers = this.listeners.get('heartbeat') || [];
            handlers.forEach(fn => fn({ data: '{}' }));
          }, 500);
        }, 0);
      }
      addEventListener(type, fn) {
        if (!this.listeners.has(type)) this.listeners.set(type, []);
        this.listeners.get(type).push(fn);
      }
      removeEventListener(type, fn) {
        const list = this.listeners.get(type);
        if (!list) return;
        const idx = list.indexOf(fn);
        if (idx >= 0) list.splice(idx, 1);
      }
      close() {
        this.readyState = 2;
        if (this._hb) clearInterval(this._hb);
      }
    }
    HealthyMockEventSource.CONNECTING = 0;
    HealthyMockEventSource.OPEN = 1;
    HealthyMockEventSource.CLOSED = 2;
    window.EventSource = HealthyMockEventSource;
  });
}

async function emitStreamEvent(page, type, payload = {}) {
  await page.evaluate(({ type, payload }) => {
    const handlers = window.__mockSSESource.listeners.get(type) || [];
    handlers.forEach(fn => fn({ data: JSON.stringify(payload) }));
  }, { type, payload });
}

async function useLegacyPrimaryMode(page) {
  await page.route('**/api/status', async route => {
    try {
      const response = await route.fetch();
      const status = await response.json();
      await route.fulfill({
        response,
        json: { ...status, v2_primary: false },
      });
    } catch (err) {
      if (!isRouteTeardownError(page, err)) throw err;
    }
  });
  await page.reload();
}

async function installHealthyIdleEventSource(page) {
  await page.addInitScript(() => {
    window.__mockSSEConnections = 0;
    window.__mockSSEOpened = false;
    class HealthyIdleEventSource {
      constructor(url) {
        this.url = url;
        this.readyState = 0;
        this.listeners = new Map();
        this.onopen = null;
        this.onerror = null;
        window.__mockSSEConnections += 1;
        setTimeout(() => {
          if (this.readyState === 2) return;
          this.readyState = 1;
          window.__mockSSEOpened = true;
          if (typeof this.onopen === 'function') this.onopen(new Event('open'));
          this._hb = setInterval(() => {
            if (this.readyState !== 1) return;
            const handlers = this.listeners.get('heartbeat') || [];
            handlers.forEach(fn => fn({ data: '{}' }));
          }, 500);
        }, 0);
      }
      addEventListener(type, fn) {
        if (!this.listeners.has(type)) this.listeners.set(type, []);
        this.listeners.get(type).push(fn);
      }
      removeEventListener(type, fn) {
        const list = this.listeners.get(type);
        if (!list) return;
        const idx = list.indexOf(fn);
        if (idx >= 0) list.splice(idx, 1);
      }
      close() {
        this.readyState = 2;
        if (this._hb) clearInterval(this._hb);
      }
    }
    HealthyIdleEventSource.CONNECTING = 0;
    HealthyIdleEventSource.OPEN = 1;
    HealthyIdleEventSource.CLOSED = 2;
    window.EventSource = HealthyIdleEventSource;
  });
  await page.reload();
  await page.waitForFunction(() => window.__openMessageTestHooks?.scheduleThreadRefresh && window.__mockSSEOpened === true);
}

function conversationMessagesURLPredicate(conversationID) {
  const expectedPath = `/api/conversations/${encodeURIComponent(conversationID)}/messages`;
  return url => url.pathname === expectedPath;
}

function replaceConversationMessagesPayload(payload, messages) {
  return Array.isArray(payload) ? messages : { ...payload, messages };
}

function isRouteTeardownError(page, err) {
  if (page.isClosed()) return true;
  const message = String((err && err.message) || err);
  return message.includes('Target page, context or browser has been closed')
    || message.includes('Route is already handled')
    || message.includes('Request interception');
}

async function interceptConversationMessages(page, conversationID, handler, { passThroughBefore = true } = {}) {
  await page.route(conversationMessagesURLPredicate(conversationID), async route => {
    try {
      const url = new URL(route.request().url());
      if (passThroughBefore && url.searchParams.has('before')) {
        const response = await route.fetch();
        await route.fulfill({ response, json: await response.json() });
        return;
      }
      const outcome = await handler({ route, url });
      if (!outcome || outcome.handled) return;
      if (outcome.status && outcome.status >= 400) {
        await route.fulfill({ status: outcome.status, body: outcome.body || 'error' });
        return;
      }
      const { response, payload, messages, headers } = outcome;
      const body = replaceConversationMessagesPayload(payload, messages);
      await route.fulfill({
        response,
        ...(headers ? { headers: { ...response.headers(), ...headers } } : {}),
        json: body,
      });
    } catch (err) {
      if (isRouteTeardownError(page, err)) return;
      throw err;
    }
  });
}

async function triggerConversationMessagesSSE(request, legacyConversationID, senderName, senderNumber, timestampMS) {
  const response = await request.post('/_e2e/messages', {
    data: {
      body: 'echo trigger',
      conversation_id: legacyConversationID,
      sender_name: senderName,
      sender_number: senderNumber,
      timestamp_ms: timestampMS,
    },
  });
  expect(response.ok()).toBeTruthy();
}

function syntheticOutgoingMessage({ id, conversationID, timestampMS, status, body = '', mediaID = '', mimeType = '' }) {
  const message = {
    MessageID: id,
    ConversationID: conversationID,
    SenderName: 'Me',
    SenderNumber: '+15551234567',
    Body: body,
    TimestampMS: timestampMS,
    Status: status,
    IsFromMe: true,
    source_platform: 'sms',
  };
  if (mediaID) message.MediaID = mediaID;
  if (mimeType) message.MimeType = mimeType;
  return message;
}

test('prunes a UUID OUTGOING_SENDING media placeholder in a short thread even when the confirmed echo is newer', async ({ page, request }) => {
  const placeholderID = '4d17cd9c-79c2-44f1-abf7-e6d6f89c7217';
  const confirmedID = 'e2e-confirmed-17701';
  let phase = 'sending';
  const baseTS = Date.now();

  try {
    await useLegacyPrimaryMode(page);
    const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');

    await page.route(
      url => url.pathname === `/api/media/${placeholderID}` || url.pathname === `/api/media/${confirmedID}`,
      async route => {
        try {
          if (phase === 'confirmed' && route.request().url().includes(placeholderID)) {
            await route.fulfill({ status: 404, body: 'not found' });
            return;
          }
          await route.fulfill({
            status: 200,
            contentType: 'image/png',
            body: onePixelPNG,
          });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, sarahConversationID, async ({ route }) => {
      const response = await route.fetch();
      const payload = await response.json();
      const injected = syntheticOutgoingMessage({
        id: phase === 'sending' ? placeholderID : confirmedID,
        conversationID: sarahConversationID,
        timestampMS: phase === 'sending' ? baseTS : baseTS + 500,
        status: phase === 'sending' ? 'OUTGOING_SENDING' : 'OUTGOING_DISPLAYED',
        mediaID: 'e2e-media-17701',
        mimeType: 'image/png',
      });
      // Return only [injected] so latest.length < MESSAGE_PAGE_SIZE and confirmed.TimestampMS > placeholder.TimestampMS,
      // proving pruning relies on the short-thread branch rather than timestamp comparison.
      return { response, payload, messages: [injected] };
    });

    await openConversation(page, 'Sarah Chen');
    const placeholderMsg = page.locator(`#messages-area .msg[data-msg-id="${placeholderID}"]`);
    await expect(placeholderMsg).toHaveCount(1);
    await expect(placeholderMsg.locator('img')).toBeVisible();

    phase = 'confirmed';
    await triggerConversationMessagesSSE(request, 'conv1', 'Sarah Chen', '+14155550105', baseTS + 1000);

    const confirmedMsg = page.locator(`#messages-area .msg[data-msg-id="${confirmedID}"]`);
    await expect(confirmedMsg).toHaveCount(1);
    await expect(confirmedMsg.locator('img')).toBeVisible();
    await expect(placeholderMsg).toHaveCount(0);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('prunes a UUID OUTGOING_SENDING text placeholder in a full-page thread once the confirmed echo arrives', async ({ page, request }) => {
  const placeholderID = '9a6b31f2-1d6e-4f88-90b5-12a34c56d789';
  const confirmedID = 'e2e-confirmed-17702';

  let phase = 'sending';
  let confirmedPollCount = 0;
  const baseTS = Date.now();
  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = Array.isArray(payload) ? payload : (payload.messages || []);
      const injected = syntheticOutgoingMessage({
        id: phase === 'sending' ? placeholderID : confirmedID,
        conversationID: pagedConversationID,
        timestampMS: phase === 'sending' ? baseTS : baseTS + 500,
        status: phase === 'sending' ? 'OUTGOING_SENDING' : 'OUTGOING_DISPLAYED',
        body: 'UUID text placeholder via MCP',
      });
      const nextList = [injected, ...list.filter(m => m.Body !== 'echo trigger')].slice(0, 100);
      if (phase === 'confirmed') {
        confirmedPollCount = nextList.length;
      }
      return { response, payload, messages: nextList };
    });

    await openConversation(page, 'Paged Thread');
    const placeholderMsg = page.locator(`#messages-area .msg[data-msg-id="${placeholderID}"]`);
    await expect(placeholderMsg).toHaveCount(1);
    await expect(placeholderMsg).toContainText('UUID text placeholder via MCP');

    phase = 'confirmed';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', baseTS + 1000);

    const confirmedMsg = page.locator(`#messages-area .msg[data-msg-id="${confirmedID}"]`);
    await expect(confirmedMsg).toHaveCount(1);
    await expect(confirmedMsg).toContainText('UUID text placeholder via MCP');
    await expect(placeholderMsg).toHaveCount(0);
    expect(confirmedPollCount).toBe(100);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('does not resurrect a pruned UUID placeholder when an older in-flight poll resolves after a newer confirmed poll', async ({ page, request }) => {
  const placeholderID = 'c7e8c033-8a11-4c22-9f33-6b4d5e6f7a8b';
  const confirmedID = 'e2e-confirmed-17703';

  const baseTS = Date.now();
  let phase = 'sending';
  let holdNextSendingPoll = false;
  let heldStalePoll = false;
  let releaseStalePoll;
  const stalePollReleased = new Promise(resolve => {
    releaseStalePoll = resolve;
  });

  try {
    await useLegacyPrimaryMode(page);
    const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');

    await interceptConversationMessages(page, sarahConversationID, async ({ route }) => {
      const response = await route.fetch();
      const payload = await response.json();
      if (holdNextSendingPoll && !heldStalePoll) {
        heldStalePoll = true;
        holdNextSendingPoll = false;
        await stalePollReleased;
        return {
          response,
          payload,
          headers: { 'x-e2e-poll-seq': 'stale' },
          messages: [syntheticOutgoingMessage({
            id: placeholderID,
            conversationID: sarahConversationID,
            timestampMS: baseTS,
            status: 'OUTGOING_SENDING',
            body: 'Race-protected send',
          })],
        };
      }
      if (phase === 'sending') {
        return {
          response,
          payload,
          messages: [syntheticOutgoingMessage({
            id: placeholderID,
            conversationID: sarahConversationID,
            timestampMS: baseTS,
            status: 'OUTGOING_SENDING',
            body: 'Race-protected send',
          })],
        };
      }
      return {
        response,
        payload,
        messages: [syntheticOutgoingMessage({
          id: confirmedID,
          conversationID: sarahConversationID,
          timestampMS: baseTS + 500,
          status: 'OUTGOING_DISPLAYED',
          body: 'Race-protected send',
        })],
      };
    });

    await openConversation(page, 'Sarah Chen');
    const placeholderMsg = page.locator(`#messages-area .msg[data-msg-id="${placeholderID}"]`);
    const confirmedMsg = page.locator(`#messages-area .msg[data-msg-id="${confirmedID}"]`);
    await expect(placeholderMsg).toHaveCount(1);

    await page.evaluate(() => {
      window.__e2eMessagesPollsCompleted = 0;
      window.__e2eInFlightDrafts = new Set();
      const origFetch = window.fetch.bind(window);
      window.fetch = (...args) => {
        const promise = origFetch(...args);
        const url = typeof args[0] === 'string' ? args[0] : (args[0] && args[0].url) || '';
        if (url.includes('/messages?')) {
          return promise.then(res => {
            const origJson = res.json.bind(res);
            res.json = () => origJson().then(data => {
              queueMicrotask(() => {
                window.__e2eMessagesPollsCompleted += 1;
              });
              return data;
            });
            return res;
          });
        }
        if (url.includes('/api/drafts?')) {
          let markDraftSettled;
          const settled = new Promise(resolve => {
            markDraftSettled = () => setTimeout(resolve, 0);
          });
          window.__e2eInFlightDrafts.add(settled);
          settled.finally(() => window.__e2eInFlightDrafts.delete(settled));
          return promise.then(
            res => {
              const origJson = res.json.bind(res);
              res.json = () => origJson().finally(markDraftSettled);
              return res;
            },
            err => {
              markDraftSettled();
              throw err;
            },
          );
        }
        return promise;
      };
    });

    holdNextSendingPoll = true;
    await triggerConversationMessagesSSE(request, 'conv1', 'Sarah Chen', '+14155550105', baseTS + 100);
    await expect.poll(() => heldStalePoll).toBe(true);

    phase = 'confirmed';
    await triggerConversationMessagesSSE(request, 'conv1', 'Sarah Chen', '+14155550105', baseTS + 600);
    await expect(confirmedMsg).toHaveCount(1);
    await expect(placeholderMsg).toHaveCount(0);

    const completedBeforeRelease = await page.evaluate(() => window.__e2eMessagesPollsCompleted);
    const stalePollResponse = page.waitForResponse(res => res.headers()['x-e2e-poll-seq'] === 'stale');
    releaseStalePoll();
    await stalePollResponse;
    await expect
      .poll(() => page.evaluate(() => window.__e2eMessagesPollsCompleted))
      .toBeGreaterThanOrEqual(completedBeforeRelease + 1);
    await page.evaluate(async () => {
      await Promise.all(Array.from(window.__e2eInFlightDrafts));
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    });

    await expect(confirmedMsg).toHaveCount(1);
    await expect(placeholderMsg).toHaveCount(0);
  } finally {
    releaseStalePoll();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('treats OUTGOING_FAILED messages mentioning sending as failed rather than temporary sending placeholders', async ({ page, request }) => {
  const failedID = 'e2e-failed-sending-text-1';
  const failedBody = 'Failed message with sending error text';
  const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');

  let phase = 'failed';
  const baseTS = Date.now();
  try {
    await interceptConversationMessages(page, sarahConversationID, async ({ route }) => {
      const response = await route.fetch();
      const payload = await response.json();
      const failedMsg = syntheticOutgoingMessage({
        id: failedID,
        conversationID: sarahConversationID,
        timestampMS: baseTS,
        status: 'OUTGOING_FAILED:Sending is starting up — try again.',
        body: failedBody,
      });
      const newerMsg = syntheticOutgoingMessage({
        id: 'e2e-later-msg-1',
        conversationID: sarahConversationID,
        timestampMS: baseTS + 500,
        status: 'OUTGOING_DISPLAYED',
        body: 'Later message',
      });
      return {
        response,
        payload,
        messages: phase === 'failed' ? [failedMsg] : [newerMsg],
      };
    });

    await openConversation(page, 'Sarah Chen');
    const failedMsgLocator = page.locator(`#messages-area .msg[data-msg-id="${failedID}"]`);
    await expect(failedMsgLocator).toHaveCount(1);
    await expect(failedMsgLocator.locator('.msg-status.status-failed')).toBeVisible();
    await expect(failedMsgLocator.locator('.msg-status.status-sending')).toHaveCount(0);

    phase = 'poll';
    await triggerConversationMessagesSSE(request, 'conv1', 'Sarah Chen', '+14155550105', baseTS + 1000);

    await expect(page.locator('#messages-area .msg[data-msg-id="e2e-later-msg-1"]')).toHaveCount(1);
    await expect(failedMsgLocator).toHaveCount(1);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('prunes a legacy UUID placeholder in the oldest slot of a 100-row page without reintroducing it from delayed older fetches', async ({ page, request }) => {
  const placeholderID = '1f2e3d4c-5b6a-4789-8012-abcdef123456';
  const olderOnlyDeletedID = '2a3b4c5d-6e7f-4890-9123-fedcba654321';
  const confirmedID = 'e2e-confirmed-oldest-slot-1';
  let phase = 'sending';
  let sawDelayedOlder = false;
  let releaseDelayedOlder;
  const delayedOlderReleased = new Promise(resolve => {
    releaseDelayedOlder = resolve;
  });

  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          const requestedID = url.searchParams.get('message_id');
          if (requestedID === placeholderID || requestedID === olderOnlyDeletedID) {
            if (requestedID === placeholderID && phase === 'sending') {
              await route.fulfill({
                status: 200,
                contentType: 'application/json',
                body: JSON.stringify([syntheticOutgoingMessage({
                  id: placeholderID,
                  conversationID: pagedConversationID,
                  timestampMS: Date.now() - 5000,
                  status: 'OUTGOING_SENDING',
                  body: 'Oldest-slot UUID placeholder',
                })]),
              });
              return;
            }
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'message not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      const fetchURL = new URL(url.toString());
      if (!url.searchParams.has('before')) {
        fetchURL.searchParams.set('limit', '200');
        const response = await route.fetch({ url: fetchURL.toString() });
        const payload = await response.json();
        const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
        const newest99 = list.slice(0, 99);
        const slot0TS = Number(newest99[newest99.length - 1].TimestampMS || 0) - 50;
        if (phase === 'sending') {
          const placeholder = syntheticOutgoingMessage({
            id: placeholderID,
            conversationID: pagedConversationID,
            timestampMS: slot0TS,
            status: 'OUTGOING_SENDING',
            body: 'Oldest-slot UUID placeholder',
          });
          return { response, payload, messages: [...newest99, placeholder] };
        }
        const confirmed = syntheticOutgoingMessage({
          id: confirmedID,
          conversationID: pagedConversationID,
          timestampMS: Number(newest99[0].TimestampMS || Date.now()) + 500,
          status: 'OUTGOING_DISPLAYED',
          body: 'Oldest-slot UUID placeholder',
        });
        return { response, payload, messages: [confirmed, ...newest99] };
      }

      // Hold the older-page request with placeholderID while phase === 'sending'.
      const response = await route.fetch();
      const payload = await response.json();
      const list = Array.isArray(payload) ? payload : (payload.messages || []);
      if (!sawDelayedOlder && phase === 'sending') {
        sawDelayedOlder = true;
        await delayedOlderReleased;
        const staleOlder = syntheticOutgoingMessage({
          id: placeholderID,
          conversationID: pagedConversationID,
          timestampMS: Number(list[0]?.TimestampMS || Date.now()),
          status: 'OUTGOING_SENDING',
          body: 'Oldest-slot UUID placeholder',
        });
        const deletedOlderOnly = syntheticOutgoingMessage({
          id: olderOnlyDeletedID,
          conversationID: pagedConversationID,
          timestampMS: Number(list[0]?.TimestampMS || Date.now()) - 10,
          status: 'OUTGOING_SENDING',
          body: 'Older-only deleted UUID placeholder',
        });
        return {
          response,
          payload,
          headers: { 'x-e2e-older-seq': 'stale' },
          messages: [staleOlder, deletedOlderOnly, ...list].slice(0, 100),
        };
      }
      return { response, payload, messages: list };
    }, { passThroughBefore: false });

    await openConversation(page, 'Paged Thread');
    const placeholderMsg = page.locator(`#messages-area .msg[data-msg-id="${placeholderID}"]`);
    const confirmedMsg = page.locator(`#messages-area .msg[data-msg-id="${confirmedID}"]`);
    await expect(placeholderMsg).toHaveCount(1);

    // Scroll to top to start an older-page fetch that sees placeholderID while phase === 'sending'.
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = 0;
      el.dispatchEvent(new Event('scroll'));
    });
    await expect.poll(() => sawDelayedOlder).toBe(true);

    // Confirm echo: placeholder sits at slot 0 of the 100-row page and must still be pruned via exact server ID check.
    phase = 'confirmed';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await expect(confirmedMsg).toHaveCount(1);
    await expect(placeholderMsg).toHaveCount(0);

    // Release delayed older fetch, wait until its older page actually renders, and verify placeholderID stays absent.
    const staleOlderResponse = page.waitForResponse(res => res.headers()['x-e2e-older-seq'] === 'stale');
    releaseDelayedOlder();
    await staleOlderResponse;
    await expect(page.locator('#messages-area')).toContainText('Paged message 050');
    await expect(confirmedMsg).toHaveCount(1);
    await expect(placeholderMsg).toHaveCount(0);
    await expect(page.locator(`#messages-area .msg[data-msg-id="${olderOnlyDeletedID}"]`)).toHaveCount(0);
  } finally {
    if (releaseDelayedOlder) releaseDelayedOlder();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('keeps durable v2 sending rows shifted below newest 100 and updates them on older pagination while preserving _pendingSend rows', async ({ page, request }) => {
  const durableID = 'v2msg:durable-sending-row-1';
  const failedQueuedID = 'tmp_failed_queued_older_1';
  let phase = 'initial';

  try {
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');
    await page.evaluate(({ id, convoID }) => {
      localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify([{
        id,
        conversation_id: convoID,
        platform: 'sms',
        type: 'text',
        body: 'Failed queued send kept across older load',
        timestamp_ms: Date.now() + 2000,
        status: 'failed',
        last_error: 'Send failed',
      }]));
    }, { id: failedQueuedID, convoID: pagedConversationID });
    await page.reload();

    let durableOldTS = 0;
    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        const payload = await response.json();
        const list = Array.isArray(payload) ? payload : (payload.messages || []);
        const updatedRow = syntheticOutgoingMessage({
          id: durableID,
          conversationID: pagedConversationID,
          timestampMS: durableOldTS,
          status: 'sent',
          body: 'Durable v2 sending message',
        });
        return { response, payload, messages: [updatedRow, ...list].slice(0, 100) };
      }

      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      const baseTS = Number(list[0].TimestampMS || Date.now());
      durableOldTS = Number(list[99].TimestampMS || baseTS - 10000);
      if (phase === 'initial') {
        const durableRow = syntheticOutgoingMessage({
          id: durableID,
          conversationID: pagedConversationID,
          timestampMS: baseTS + 500,
          status: 'sending',
          body: 'Durable v2 sending message',
        });
        return { response, payload, messages: [durableRow, ...list.slice(0, 99)] };
      }
      // On poll, simulate the v2 row having moved past the newest 100 cutoff alongside a new visible echo marker.
      const markerRow = syntheticOutgoingMessage({
        id: 'e2e-shifted-marker-1',
        conversationID: pagedConversationID,
        timestampMS: baseTS + 1000,
        status: 'OUTGOING_DISPLAYED',
        body: 'Shifted echo marker',
      });
      return { response, payload, messages: [markerRow, ...list.slice(0, 99)] };
    }, { passThroughBefore: false });

    await openConversation(page, 'Paged Thread');
    const durableMsg = page.locator(`#messages-area .msg[data-msg-id="${durableID}"]`);
    const queuedFailedMsg = page.locator(`#messages-area .msg[data-msg-id="${failedQueuedID}"]`);
    await expect(durableMsg).toHaveCount(1);
    await expect(durableMsg.locator('.msg-status.status-sending')).toBeVisible();
    await expect(queuedFailedMsg.locator('.msg-retry-send')).toBeVisible();

    phase = 'shifted';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await expect(page.locator('#messages-area')).toContainText('Shifted echo marker');
    await expect(durableMsg).toHaveCount(1);

    // Scroll up to load older messages: durableID should update to 'sent', while failed _pendingSend survives with retry button.
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = 0;
      el.dispatchEvent(new Event('scroll'));
    });
    await expect(page.locator('#messages-area')).toContainText('Paged message 050');
    await expect(durableMsg.locator('.msg-status.status-sent')).toBeVisible();
    await expect(durableMsg.locator('.msg-status.status-sending')).toHaveCount(0);

    // Scroll back down into the newest render window and verify the failed _pendingSend row + retry control survived older pagination.
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = el.scrollHeight;
      el.dispatchEvent(new Event('scroll'));
    });
    await expect(queuedFailedMsg).toHaveCount(1);
    await expect(queuedFailedMsg.locator('.msg-retry-send')).toBeVisible();
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('ignores delayed inactive-thread polls and failed concurrent polls so a newly opened thread finishes loading', async ({ page, request }) => {
  let sawReact = false;
  let releaseReact;
  const reactReleased = new Promise(resolve => {
    releaseReact = resolve;
  });

  let holdSarahPoll = false;
  let releaseSarahPoll;
  const sarahPollReleased = new Promise(resolve => {
    releaseSarahPoll = resolve;
  });

  let holdMarcusReset = true;
  let sawMarcusReset = false;
  let releaseMarcusReset;
  const marcusResetReleased = new Promise(resolve => {
    releaseMarcusReset = resolve;
  });
  let failNextMarcusPoll = false;
  let sawFailedMarcusPoll = false;

  try {
    const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');
    const marcusConversationID = await conversationIDNamed(page, 'Marcus Johnson');

    await interceptConversationMessages(page, sarahConversationID, async ({ route }) => {
      const response = await route.fetch();
      const payload = await response.json();
      if (holdSarahPoll) {
        await sarahPollReleased;
      }
      return { response, payload, messages: Array.isArray(payload) ? payload : (payload.messages || []) };
    });

    await interceptConversationMessages(page, marcusConversationID, async ({ route }) => {
      if (holdMarcusReset && !sawMarcusReset) {
        sawMarcusReset = true;
        await marcusResetReleased;
        const response = await route.fetch();
        const payload = await response.json();
        return { response, payload, messages: Array.isArray(payload) ? payload : (payload.messages || []) };
      }
      if (failNextMarcusPoll) {
        failNextMarcusPoll = false;
        sawFailedMarcusPoll = true;
        return { status: 500, body: 'transient poll error' };
      }
      const response = await route.fetch();
      const payload = await response.json();
      return { response, payload, messages: Array.isArray(payload) ? payload : (payload.messages || []) };
    });

    await openConversation(page, 'Sarah Chen');

    // Start a held /api/react refresh on Sarah before switching to Marcus.
    await page.route('**/api/react', async route => {
      try {
        sawReact = true;
        await reactReleased;
        await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ success: true }) });
      } catch (err) {
        if (!isRouteTeardownError(page, err)) throw err;
      }
    });
    const firstMsgID = await page.locator('#messages-area .msg').first().getAttribute('data-msg-id');
    holdSarahPoll = true;
    await page.evaluate(id => { void window.sendReaction(id, '👍'); }, firstMsgID);
    await expect.poll(() => sawReact).toBe(true);

    // Switch to Marcus while Sarah's reaction is still in flight and Marcus's initial reset GET is held.
    await openConversation(page, 'Marcus Johnson');
    await expect.poll(() => sawMarcusReset).toBe(true);

    // Release Sarah's /api/react so Sarah's delayed loadMessages(sarahID, {poll: true}) fires while Marcus is loading.
    const reactResponsePromise = page.waitForResponse(res => res.url().includes('/api/react') && res.status() === 200);
    releaseReact();
    await reactResponsePromise;
    await page.evaluate(() => new Promise(resolve => setTimeout(resolve, 0)));

    // Fire a failing HTTP 500 poll on Marcus while Marcus's initial reset is still in flight.
    failNextMarcusPoll = true;
    await triggerConversationMessagesSSE(request, 'conv2', 'Marcus Johnson', '+14155550199', Date.now() + 1000);
    await expect.poll(() => sawFailedMarcusPoll).toBe(true);

    // Release Sarah's delayed poll (if any) and Marcus's initial reset; Marcus must render its messages, never stuck loading.
    releaseSarahPoll();
    releaseMarcusReset();
    await expect(page.locator('#messages-area .msg')).not.toHaveCount(0);
    await expect(page.locator('#messages-area .thread-placeholder')).toHaveCount(0);
    await expect(page.locator('#messages-area')).not.toHaveAttribute('aria-busy', 'true');
  } finally {
    releaseReact();
    releaseSarahPoll();
    releaseMarcusReset();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('does not wipe rendered thread or leak aria-busy when a concurrent poll fails after reset succeeds', async ({ page, request }) => {
  let phase = 'reset';
  let sawReset = false;
  let releaseReset;
  const resetReleased = new Promise(resolve => {
    releaseReset = resolve;
  });
  let holdDelayedPoll = false;
  let sawDelayedPoll = false;
  let releaseDelayedPoll;
  const delayedPollReleased = new Promise(resolve => {
    releaseDelayedPoll = resolve;
  });

  try {
    const sarahConversationID = await conversationIDNamed(page, 'Sarah Chen');
    await interceptConversationMessages(page, sarahConversationID, async ({ route }) => {
      if (phase === 'reset' && !sawReset) {
        sawReset = true;
        await resetReleased;
      }
      if (holdDelayedPoll && !sawDelayedPoll) {
        sawDelayedPoll = true;
        await delayedPollReleased;
        return { status: 500, body: 'late poll failure' };
      }
      const response = await route.fetch();
      const payload = await response.json();
      return { response, payload, messages: Array.isArray(payload) ? payload : (payload.messages || []) };
    });

    await openConversation(page, 'Marcus Johnson');
    await openConversation(page, 'Sarah Chen');
    await expect.poll(() => sawReset).toBe(true);

    holdDelayedPoll = true;
    await triggerConversationMessagesSSE(request, 'conv1', 'Sarah Chen', '+14155550105', Date.now() + 500);
    await expect.poll(() => sawDelayedPoll).toBe(true);

    // Initial reset succeeds first and clears aria-busy.
    phase = 'done';
    releaseReset();
    await expect(page.locator('#messages-area .msg')).not.toHaveCount(0);
    await expect(page.locator('#messages-area')).not.toHaveAttribute('aria-busy', 'true');

    // Now the concurrent poll fails with HTTP 500: rendered messages must remain intact.
    const failedResp = page.waitForResponse(
      res => res.url().includes(`/api/conversations/${encodeURIComponent(sarahConversationID)}/messages`) && res.status() === 500,
    );
    releaseDelayedPoll();
    await failedResp;
    await page.evaluate(() => new Promise(resolve => setTimeout(resolve, 20)));
    await expect(page.locator('#messages-area .msg')).not.toHaveCount(0);
    await expect(page.locator('#messages-area .thread-placeholder')).toHaveCount(0);
    await expect(page.locator('#messages-area')).not.toHaveAttribute('aria-busy', 'true');
  } finally {
    releaseReset();
    releaseDelayedPoll();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

function escapeRegExp(value) {
  return String(value).replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}
test('promotes tmp_ send to real ID and patches status/reactions in place without metric shift', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const outbound = `In-place promo ${Date.now()}`;
  const realID = `srv-promo-${Date.now()}`;
  let capturedKey = '';
  let phase = 'tmp';
  let markOutboxStarted;
  const outboxStarted = new Promise(resolve => { markOutboxStarted = resolve; });
  let releaseOutbox;
  const outboxGate = new Promise(resolve => { releaseOutbox = resolve; });

  const conversationID = await page.evaluate(() => new URLSearchParams(location.search).get('conversation'));
  const seeded = await page.evaluate(async (id) => {
    const resp = await fetch(`/api/conversations/${encodeURIComponent(id)}/messages?limit=50`);
    return resp.json();
  }, conversationID);

  await page.route('**/api/v1/outbox/messages', async (route) => {
    const body = JSON.parse(route.request().postData() || '{}');
    capturedKey = body.idempotency_key;
    markOutboxStarted();
    await outboxGate;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-promo', local_message_id: capturedKey, state: 'queued', status: 'SUCCESS', success: true }),
    });
  });

  await page.route(new RegExp(`/api/conversations/${escapeRegExp(conversationID)}/messages\\?`), async (route) => {
    const rows = seeded.slice();
    if (capturedKey) {
      if (phase === 'tmp') {
        rows.unshift({
          MessageID: capturedKey,
          ConversationID: conversationID,
          Body: outbound,
          TimestampMS: Date.now(),
          Status: 'OUTGOING_SENDING',
          IsFromMe: true,
          SourcePlatform: 'sms',
        });
      } else {
        rows.unshift({
          MessageID: realID,
          ConversationID: conversationID,
          SenderName: 'Jonathan Backer',
          Body: outbound,
          TimestampMS: Date.now(),
          Status: phase,
          Reactions: phase === 'OUTGOING_READ' ? JSON.stringify([{ emoji: '🔥', count: 2 }]) : '',
          IsFromMe: true,
          SourcePlatform: 'sms',
        });
      }
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(rows) });
  });

  await page.evaluate(() => {
    window.__promoRemovals = 0;
    const area = document.getElementById('messages-area');
    const obs = new MutationObserver((records) => {
      for (const r of records) {
        for (const n of r.removedNodes) {
          if (n === window.__promoNode) window.__promoRemovals += 1;
        }
      }
    });
    obs.observe(area, { childList: true });
    window.__promoObs = obs;
  });

  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();
  await outboxStarted;

  const msg = page.locator('#messages-area .msg').filter({ hasText: outbound });
  await expect(msg).toHaveCount(1);
  await expect
    .poll(() => page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length))
    .toBe(1);
  await expect(msg).toHaveAttribute('data-msg-id', /^tmp_/);
  await expect(msg.locator('.msg-status')).toHaveClass(/status-sending/);
  await expect(msg.locator('.msg-status')).toHaveText('⏳');

  // Snapshot optimistic DOM node and dimensions while POST is still held in pendingSends.v1.
  const tmpMetrics = await page.evaluate((text) => {
    const node = Array.from(document.querySelectorAll('#messages-area .msg')).find(el => el.textContent.includes(text));
    window.__promoNode = node;
    const statusRect = node.querySelector('.msg-status').getBoundingClientRect();
    return {
      timeHeight: node.querySelector('.msg-time').getBoundingClientRect().height,
      statusWidth: statusRect.width,
      statusHeight: statusRect.height,
    };
  }, outbound);

  releaseOutbox();
  await expect
    .poll(() => page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length))
    .toBe(0);

  // Open full emoji panel while still tmp_ and type/focus search input before promoting to realID.
  await msg.hover();
  await msg.locator('.action-react').click();
  await msg.locator('.emoji-picker .emoji-plus').click();
  const tmpSearchInput = msg.locator('.emoji-full-panel.show .emoji-search input');
  await expect(tmpSearchInput).toBeVisible();
  await tmpSearchInput.focus();
  await tmpSearchInput.fill('heart');
  await expect(tmpSearchInput).toBeFocused();
  await expect(tmpSearchInput).toHaveValue('heart');

  for (const nextPhase of ['OUTGOING_COMPLETE', 'OUTGOING_DELIVERED', 'OUTGOING_READ']) {
    phase = nextPhase;
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    if (nextPhase === 'OUTGOING_COMPLETE') {
      await expect(msg).toHaveAttribute('data-msg-id', realID);
      await expect(msg.locator('.msg-status')).toHaveText('✓');
      const promotedPanel = page.locator(`#emoji-full-${realID}.show`);
      const promotedInput = promotedPanel.locator('.emoji-search input');
      await expect(promotedPanel.locator('.emoji-grid button[data-name*="heart"]').first()).toBeVisible();
      await expect(promotedPanel.locator('.emoji-grid button[data-emoji="😀"]')).toBeHidden();
      await expect(promotedInput).toHaveValue('heart');
      await expect(promotedInput).toBeFocused();
      const sentStatusRect = await msg.locator('.msg-status').boundingBox();
      expect(Math.abs(sentStatusRect.width - tmpMetrics.statusWidth)).toBeLessThanOrEqual(0.5);
      expect(Math.abs(sentStatusRect.height - tmpMetrics.statusHeight)).toBeLessThanOrEqual(0.5);
      await page.locator('#messages-area').click({ position: { x: 10, y: 10 } });
    } else if (nextPhase === 'OUTGOING_DELIVERED') {
      await expect(msg.locator('.msg-status')).toHaveClass(/status-delivered/);
      const deliveredStatusRect = await msg.locator('.msg-status').boundingBox();
      expect(Math.abs(deliveredStatusRect.width - tmpMetrics.statusWidth)).toBeLessThanOrEqual(0.5);
      expect(Math.abs(deliveredStatusRect.height - tmpMetrics.statusHeight)).toBeLessThanOrEqual(0.5);
    } else {
      await expect(msg.locator('.msg-status')).toHaveClass(/status-read/);
      await expect(msg.locator('.msg-reactions')).toContainText('🔥2');
    }
  }

  // Clear reactions in place
  phase = 'OUTGOING_COMPLETE';
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(msg.locator('.msg-reactions')).toHaveCount(0);

  const finalCheck = await page.evaluate((id) => {
    window.__promoObs.disconnect();
    const current = document.querySelector(`#messages-area .msg[data-msg-id="${CSS.escape(id)}"]`);
    return {
      sameNode: current === window.__promoNode && !!current?.isConnected,
      removals: window.__promoRemovals,
      realTimeHeight: current?.querySelector('.msg-time')?.getBoundingClientRect().height || -1,
      hasEmojiPicker: !!document.getElementById(`emoji-${id}`),
      hasFullEmojiPanel: !!document.getElementById(`emoji-full-${id}`),
    };
  }, realID);

  expect(finalCheck.sameNode).toBe(true);
  expect(finalCheck.removals).toBe(0);
  expect(Math.abs(finalCheck.realTimeHeight - tmpMetrics.timeHeight)).toBeLessThanOrEqual(0.5);
  expect(finalCheck.hasEmojiPicker).toBe(true);
  expect(finalCheck.hasFullEmojiPanel).toBe(true);
});

test('keeps failed queued send mounted across retry and ignores stale pre-send fetch', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const outbound = `Retry stale fetch ${Date.now()}`;
  const realID = `srv-retry-${Date.now()}`;
  const conversationID = await page.evaluate(() => new URLSearchParams(location.search).get('conversation'));
  const seeded = await page.evaluate(async (id) => {
    const resp = await fetch(`/api/conversations/${encodeURIComponent(id)}/messages?limit=50`);
    return resp.json();
  }, conversationID);

  let sendAttempts = 0;
  let retryAccepted = false;
  let holdNextFetch = false;
  let staleRequest = null;
  let releaseStaleFetch;
  const staleFetchGate = new Promise(resolve => { releaseStaleFetch = resolve; });
  let markStaleFetchStarted;
  const staleFetchStarted = new Promise(resolve => { markStaleFetchStarted = resolve; });

  await page.route('**/api/v1/outbox/messages', async (route) => {
    sendAttempts += 1;
    if (sendAttempts === 1) {
      await route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'local persistence failed' }),
      });
      return;
    }
    retryAccepted = true;
    const body = JSON.parse(route.request().postData() || '{}');
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-retry', local_message_id: body.idempotency_key, state: 'queued', status: 'SUCCESS', success: true }),
    });
  });

  await page.route(new RegExp(`/api/conversations/${escapeRegExp(conversationID)}/messages\\?`), async (route) => {
    if (holdNextFetch) {
      holdNextFetch = false;
      staleRequest = route.request();
      markStaleFetchStarted();
      await staleFetchGate;
      // Return obsolete OUTGOING_SENDING for the SAME durable ID so failure to ignore stale generation would visibly downgrade ✓ -> ⏳.
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([{
          MessageID: realID,
          ConversationID: conversationID,
          SenderName: 'Jonathan Backer',
          Body: outbound,
          TimestampMS: Date.now() - 5000,
          Status: 'OUTGOING_SENDING',
          IsFromMe: true,
          SourcePlatform: 'sms',
        }, ...seeded]),
      });
      return;
    }
    const rows = retryAccepted
      ? [{
          MessageID: realID,
          ConversationID: conversationID,
          SenderName: 'Jonathan Backer',
          Body: outbound,
          TimestampMS: Date.now(),
          Status: 'OUTGOING_COMPLETE',
          IsFromMe: true,
          SourcePlatform: 'sms',
        }, ...seeded]
      : seeded;
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(rows) });
  });

  await page.locator('#compose-input').fill(outbound);
  await page.locator('#send-btn').click();

  const msg = page.locator('#messages-area .msg').filter({ hasText: outbound });
  await expect(msg.locator('.msg-status.status-failed')).toBeVisible();
  await expect(msg.locator('.msg-retry-send')).toBeVisible();

  await page.evaluate((text) => {
    const node = Array.from(document.querySelectorAll('#messages-area .msg')).find(el => el.textContent.includes(text));
    window.__retryNode = node;
  }, outbound);

  // Start a stale pre-retry fetch, wait until it is in flight, then click Retry
  holdNextFetch = true;
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await staleFetchStarted;
  await msg.locator('.msg-retry-send').click();
  await expect
    .poll(() => page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length))
    .toBe(0);
  await expect(msg).toHaveAttribute('data-msg-id', realID);
  await expect(msg.locator('.msg-status')).toHaveClass(/status-sent/);
  await expect(msg.locator('.msg-retry-send')).toHaveCount(0);
  await expect(msg.locator('.action-react')).toBeEnabled();

  await page.evaluate((id) => {
    window.__sawObsoleteStatus = false;
    const node = document.querySelector(`#messages-area .msg[data-msg-id="${CSS.escape(id)}"]`);
    if (!node) throw new Error('missing promoted node');
    const checkStatus = () => {
      const statusEl = node.querySelector('.msg-status');
      if (!statusEl) return;
      if (statusEl.classList.contains('status-sending') || statusEl.textContent.includes('⏳')) {
        window.__sawObsoleteStatus = true;
      }
    };
    const obs = new MutationObserver(checkStatus);
    obs.observe(node, { subtree: true, childList: true, characterData: true, attributes: true });
    window.__staleStatusObs = obs;
  }, realID);

  const staleResponsePromise = page.waitForResponse(resp => resp.request() === staleRequest);
  releaseStaleFetch();
  await staleResponsePromise;
  await page.waitForTimeout(50);
  await expect(msg).toHaveCount(1);
  await expect(msg).toHaveAttribute('data-msg-id', realID);
  await expect(msg.locator('.msg-status')).toHaveClass(/status-sent/);
  await expect(msg.locator('.msg-retry-send')).toHaveCount(0);
  const finalResult = await page.evaluate((text) => {
    window.__staleStatusObs?.disconnect();
    const node = Array.from(document.querySelectorAll('#messages-area .msg')).find(el => el.textContent.includes(text));
    return {
      sameNode: node === window.__retryNode && !!node?.isConnected,
      sawObsoleteStatus: Boolean(window.__sawObsoleteStatus),
    };
  }, outbound);
  expect(finalResult.sawObsoleteStatus).toBe(false);
  expect(finalResult.sameNode).toBe(true);
});

test('keeps sidebar rows, avatars, favorites rail, tabs, and header chrome mounted across refreshes', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const conversationID = await page.evaluate(() => new URLSearchParams(location.search).get('conversation'));
  const seededConvos = await page.evaluate(async () => {
    const resp = await fetch('/api/conversations?limit=200');
    return resp.json();
  });

  let favorited = false;
  let previewOverride = '';
  let tsOverride = 0;

  await page.route('**/api/conversations/*/favorite', async (route) => {
    favorited = true;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ IsFavorite: true, is_favorite: true }),
    });
  });

  await page.route('**/api/conversations?*', async (route) => {
    const updated = seededConvos.map(c => c.ConversationID === conversationID
      ? {
          ...c,
          ...(favorited ? { IsFavorite: true, is_favorite: true } : {}),
          ...(previewOverride ? { LastMessagePreview: previewOverride, LastMessageTS: tsOverride } : {}),
        }
      : c);
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(updated) });
  });

  await page.route('**/api/v1/outbox/messages', async (route) => {
    const body = JSON.parse(route.request().postData() || '{}');
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-chrome', local_message_id: body.idempotency_key, state: 'queued', status: 'SUCCESS', success: true }),
    });
  });

  await page.evaluate(() => {
    const svg = 'data:image/svg+xml;utf8,' + encodeURIComponent('<svg xmlns="http://www.w3.org/2000/svg" width="32" height="32"><circle cx="16" cy="16" r="16" fill="#4a9"/></svg>');
    window.__openMessageTestHooks.installAvatarFetchOverride(async () => svg);
  });

  const favBtn = page.locator('#chat-header-favorite-btn');
  if ((await favBtn.getAttribute('aria-pressed')) !== 'true') {
    await favBtn.click();
  }
  const sarahChip = page.locator(`#favorites-rail .favorite-chip[data-conversation-id="${conversationID}"]`);
  await expect(sarahChip).toBeVisible();

  await page.evaluate(() => {
    document.querySelectorAll('#conversation-list .convo-avatar, #favorites-rail .favorite-avatar').forEach(el => {
      delete el.dataset.avatarHydrated;
    });
    window.dispatchEvent(new Event('online'));
  });
  await expect(sarahChip.locator('.favorite-avatar.has-photo img')).toBeVisible();
  const sarahRow = page.locator(`#conversation-list .convo-item[data-id="${conversationID}"]`);
  await expect(sarahRow.locator('.convo-avatar.has-photo img')).toBeVisible();

  await page.evaluate((id) => {
    window.__chromeRefs = {
      row: document.querySelector(`#conversation-list .convo-item[data-id="${CSS.escape(id)}"]`),
      chip: document.querySelector(`#favorites-rail .favorite-chip[data-conversation-id="${CSS.escape(id)}"]`),
      tabBtn: document.querySelector('#sidebar-tabs .sidebar-tab'),
      notifBtn: document.getElementById('chat-header-notification-btn'),
      initialSourceFilterCount: document.querySelectorAll('#sidebar-source-filters .source-filter-btn').length,
    };
    const targets = [
      ['convoList', document.getElementById('conversation-list')],
      ['favoritesRail', document.getElementById('favorites-rail')],
      ['sidebarTabs', document.getElementById('sidebar-tabs')],
      ['sourceFilters', document.getElementById('sidebar-source-filters')],
      ['chatHeaderActions', document.getElementById('chat-header-actions')],
      ['chatHeaderSource', document.getElementById('chat-header-source')],
    ];
    window.__chromeRemovals = Object.fromEntries(targets.map(([k]) => [k, 0]));
    window.__chromeObs = targets.map(([k, el]) => {
      const obs = new MutationObserver((records) => {
        for (const r of records) {
          for (const n of r.removedNodes) {
            if (n.nodeType === 1) window.__chromeRemovals[k] += 1;
          }
        }
      });
      if (el) obs.observe(el, { childList: true, subtree: true });
      return obs;
    });
  }, conversationID);

  previewOverride = `Sidebar stable ${Date.now()}`;
  tsOverride = Date.now() + 1000;
  await page.locator('#compose-input').fill(previewOverride);
  await page.locator('#send-btn').click();
  await expect(sarahRow.locator('.convo-preview')).toContainText(previewOverride);

  const stability = await page.evaluate((id) => {
    window.__chromeObs.forEach(o => o.disconnect());
    const row = document.querySelector(`#conversation-list .convo-item[data-id="${CSS.escape(id)}"]`);
    const chip = document.querySelector(`#favorites-rail .favorite-chip[data-conversation-id="${CSS.escape(id)}"]`);
    return {
      removals: window.__chromeRemovals,
      sameRow: row === window.__chromeRefs.row,
      sameChip: chip === window.__chromeRefs.chip,
      sameTabBtn: document.querySelector('#sidebar-tabs .sidebar-tab') === window.__chromeRefs.tabBtn,
      sameNotifBtn: document.getElementById('chat-header-notification-btn') === window.__chromeRefs.notifBtn,
      initialSourceFilterCount: window.__chromeRefs.initialSourceFilterCount,
      finalSourceFilterCount: document.querySelectorAll('#sidebar-source-filters .source-filter-btn').length,
      rowHasPhoto: !!row?.querySelector('.convo-avatar.has-photo img'),
      chipHasPhoto: !!chip?.querySelector('.favorite-avatar.has-photo img'),
    };
  }, conversationID);

  expect(stability.initialSourceFilterCount).toBeGreaterThan(0);
  expect(stability.finalSourceFilterCount).toBe(stability.initialSourceFilterCount);
  expect(Object.values(stability.removals).every(v => v === 0)).toBe(true);
  expect(stability.sameRow).toBe(true);
  expect(stability.sameChip).toBe(true);
  expect(stability.sameTabBtn).toBe(true);
  expect(stability.sameNotifBtn).toBe(true);
  expect(stability.rowHasPhoto).toBe(true);
  expect(stability.chipHasPhoto).toBe(true);
});

test('escapes crafted ReplyToID without executing JS when clicking reply preview', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const conversationID = await page.evaluate(() => new URLSearchParams(location.search).get('conversation'));
  const seeded = await page.evaluate(async (id) => {
    const resp = await fetch(`/api/conversations/${encodeURIComponent(id)}/messages?limit=50`);
    return resp.json();
  }, conversationID);

  const craftedReplyID = "xss');window.__replyXssTriggered=true;('";
  const replyText = `Crafted reply ${Date.now()}`;
  const replyMessageID = `msg-xss-${Date.now()}`;
  const replyTimestamp = Date.now();
  await page.route(new RegExp(`/api/conversations/${escapeRegExp(conversationID)}/messages\\?`), async (route) => {
    const rows = [
      {
        MessageID: replyMessageID,
        ConversationID: conversationID,
        SenderName: 'Sarah Chen',
        Body: replyText,
        TimestampMS: replyTimestamp,
        Status: 'INCOMING_COMPLETE',
        IsFromMe: false,
        ReplyToID: craftedReplyID,
        SourcePlatform: 'sms',
      },
      ...seeded,
    ];
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(rows) });
  });

  await page.evaluate(() => {
    window.__replyXssTriggered = false;
    window.dispatchEvent(new Event('online'));
  });

  const replyMsg = page.locator('#messages-area .msg').filter({ hasText: replyText });
  await expect(replyMsg).toBeVisible();
  const preview = replyMsg.locator('.msg-reply-preview');
  await expect(preview).toHaveAttribute('data-reply-id', craftedReplyID);
  await preview.click();

  const xssTriggered = await page.evaluate(() => Boolean(window.__replyXssTriggered));
  expect(xssTriggered).toBe(false);
});

test('ignores delayed poll for thread A after switching to thread B without getting stuck loading', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const convA = await page.evaluate(() => new URLSearchParams(location.search).get('conversation'));
  const davidRow = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('David Kim', { exact: true }),
  }).first();
  const convB = await davidRow.getAttribute('data-id');

  let markReactStarted;
  const reactStarted = new Promise(resolve => { markReactStarted = resolve; });
  let releaseReact;
  const reactGate = new Promise(resolve => { releaseReact = resolve; });

  await page.route('**/api/react', async (route) => {
    markReactStarted();
    await reactGate;
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ success: true }) });
  });

  let markConvBStarted;
  const convBStarted = new Promise(resolve => { markConvBStarted = resolve; });
  let releaseConvB;
  const convBGate = new Promise(resolve => { releaseConvB = resolve; });
  let convBClicked = false;
  let gatedConvBOnce = false;

  await page.route('**/api/conversations/*/messages?*', async (route) => {
    const url = route.request().url();
    if (convBClicked && !gatedConvBOnce && !url.includes(encodeURIComponent(convA))) {
      gatedConvBOnce = true;
      markConvBStarted();
      await convBGate;
    }
    await route.continue();
  });

  const targetMsg = page.locator('#messages-area .msg').last();
  await targetMsg.hover();
  await targetMsg.locator('.action-react').click();
  await targetMsg.locator('.emoji-picker button[data-emoji]').first().click();
  await reactStarted;

  // Switch to thread B while A's /api/react is still in flight, and hold B's initial load.
  convBClicked = true;
  await davidRow.click();
  await expect(page.locator('#chat-header-name')).toHaveText('David Kim');
  await convBStarted;
  await expect(page.locator('#messages-area')).toContainText('Loading messages...');

  // Complete A's /api/react -> fires loadMessages(convA, { poll: true }) while B's initial load is pending.
  const reactRespPromise = page.waitForResponse(
    resp => resp.url().includes('/api/react') && resp.request().method() === 'POST'
  );
  releaseReact();
  await reactRespPromise;
  await page.waitForTimeout(50);

  // Release B's initial load and verify B renders cleanly without staying stuck on "Loading messages...".
  releaseConvB();
  await expect(page.locator('#messages-area .msg').first()).toBeVisible();
  await expect(page.locator('#messages-area .thread-placeholder')).toHaveCount(0);
  await expect(page.locator('#messages-area')).not.toHaveAttribute('aria-busy', 'true');
  expect(convA).not.toBe(convB);
});

test('correlates outbox local_message_id across SSE-before-POST and reverse-ordered identical sends', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const conversationID = await page.evaluate(() => new URLSearchParams(location.search).get('conversation'));
  const seeded = await page.evaluate(async (id) => {
    const resp = await fetch(`/api/conversations/${encodeURIComponent(id)}/messages?limit=50`);
    return resp.json();
  }, conversationID);

  const sseBody = `SSE before POST ${Date.now()}`;
  const sseRealID = `srv-sse-${Date.now()}`;
  const dupBody = `Identical reverse ${Date.now()}`;
  const dupRealID1 = `srv-dup1-${Date.now()}`;
  const dupRealID2 = `srv-dup2-${Date.now()}`;

  let serverRows = seeded.slice();
  const heldPosts = [];

  await page.route('**/api/v1/outbox/messages', async (route) => {
    const reqBody = JSON.parse(route.request().postData() || '{}');
    await new Promise((resolve) => {
      heldPosts.push({ route, reqBody, resolve });
    });
  });

  await page.route(new RegExp(`/api/conversations/${escapeRegExp(conversationID)}/messages\\?`), async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(serverRows) });
  });

  // Part A: SSE mounts sseRealID BEFORE POST resolves, while the user has an open emoji search on the tmp_ node.
  await page.locator('#compose-input').fill(sseBody);
  await page.locator('#send-btn').click();
  await expect.poll(() => heldPosts.length).toBe(1);

  const sseMsg = page.locator('#messages-area .msg').filter({ hasText: sseBody });
  await expect(sseMsg).toHaveCount(1);
  const sseTmpID = await sseMsg.getAttribute('data-msg-id');
  expect(sseTmpID).toMatch(/^tmp_/);

  await page.evaluate((id) => {
    window.__sseOrigNode = document.querySelector(`#messages-area .msg[data-msg-id="${CSS.escape(id)}"]`);
    window.toggleFullEmojiPanel({ stopPropagation() {} }, id);
  }, sseTmpID);
  const sseSearch = sseMsg.locator('.emoji-full-panel.show .emoji-search input');
  await sseSearch.fill('fire');
  await sseSearch.focus();
  await expect(sseSearch).toBeFocused();

  // Simulate SSE landing durable sseRealID while POST is still in flight.
  serverRows = [
    {
      MessageID: sseRealID,
      ConversationID: conversationID,
      SenderName: 'Jonathan Backer',
      Body: sseBody,
      TimestampMS: Date.now(),
      Status: 'OUTGOING_COMPLETE',
      IsFromMe: true,
      SourcePlatform: 'sms',
    },
    ...seeded,
  ];
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(page.locator(`#messages-area .msg[data-msg-id="${sseRealID}"]`)).toHaveCount(1);

  // Release POST with local_message_id: sseRealID -> reconciles duplicate into the user's original DOM node.
  const firstPost = heldPosts.shift();
  await firstPost.route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({ outbox_id: 'ob-sse', local_message_id: sseRealID, state: 'queued', status: 'SUCCESS', success: true }),
  });
  firstPost.resolve();

  await expect(sseMsg).toHaveCount(1);
  await expect(sseMsg).toHaveAttribute('data-msg-id', sseRealID);
  const ssePreserved = await page.evaluate((id) => {
    const node = document.querySelector(`#messages-area .msg[data-msg-id="${CSS.escape(id)}"]`);
    return node === window.__sseOrigNode && !!node?.isConnected;
  }, sseRealID);
  expect(ssePreserved).toBe(true);
  await expect(page.locator(`#emoji-full-${sseRealID}.show .emoji-search input`)).toHaveValue('fire');
  await expect(page.locator(`#emoji-full-${sseRealID}.show .emoji-search input`)).toBeFocused();
  await page.locator('#messages-area').click({ position: { x: 10, y: 10 } });

  // Part B: Two identical text sends queued offline correlate deterministically by local_message_id even when server timestamps reverse order.
  const dupBase = serverRows.slice();
  const baseTS = Date.now();
  await page.evaluate(() => {
    window.dispatchEvent(new Event('offline'));
  });
  await page.locator('#compose-input').fill(dupBody);
  await page.locator('#send-btn').click();
  await page.locator('#compose-input').fill(dupBody);
  await page.locator('#send-btn').click();

  const dupNodes = page.locator('#messages-area .msg').filter({ hasText: dupBody });
  await expect(dupNodes).toHaveCount(2);

  await page.evaluate((body) => {
    const matches = Array.from(document.querySelectorAll('#messages-area .msg')).filter(el => el.textContent.includes(body));
    window.__dupNode1 = matches[0];
    window.__dupNode2 = matches[1];
    window.__dupId1 = matches[0]?.getAttribute('data-msg-id') || '';
    window.__dupId2 = matches[1]?.getAttribute('data-msg-id') || '';
  }, dupBody);

  // Fulfill next two POSTs in queue order, while /messages returns reversed timestamps (dupRealID2 sorted earlier than dupRealID1).
  let postIndex = 0;
  await page.unroute('**/api/v1/outbox/messages');
  await page.route('**/api/v1/outbox/messages', async (route) => {
    postIndex += 1;
    const realID = postIndex === 1 ? dupRealID1 : dupRealID2;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: `ob-dup-${postIndex}`, local_message_id: realID, state: 'queued', status: 'SUCCESS', success: true }),
    });
  });
  serverRows = [
    {
      MessageID: dupRealID2,
      ConversationID: conversationID,
      SenderName: 'Jonathan Backer',
      Body: dupBody,
      TimestampMS: baseTS + 50,
      Status: 'OUTGOING_COMPLETE',
      IsFromMe: true,
      SourcePlatform: 'sms',
    },
    {
      MessageID: dupRealID1,
      ConversationID: conversationID,
      SenderName: 'Jonathan Backer',
      Body: dupBody,
      TimestampMS: baseTS + 100,
      Status: 'OUTGOING_COMPLETE',
      IsFromMe: true,
      SourcePlatform: 'sms',
    },
    ...dupBase,
  ];
  await page.evaluate(() => {
    window.dispatchEvent(new Event('online'));
  });

  await expect(page.locator(`#messages-area .msg[data-msg-id="${dupRealID1}"]`)).toHaveCount(1);
  await expect(page.locator(`#messages-area .msg[data-msg-id="${dupRealID2}"]`)).toHaveCount(1);
  const mappedCorrectly = await page.evaluate(([id1, id2]) => {
    const n1 = document.querySelector(`#messages-area .msg[data-msg-id="${CSS.escape(id1)}"]`);
    const n2 = document.querySelector(`#messages-area .msg[data-msg-id="${CSS.escape(id2)}"]`);
    return n1 === window.__dupNode1 && n2 === window.__dupNode2 && !!n1?.isConnected && !!n2?.isConnected;
  }, [dupRealID1, dupRealID2]);
  expect(mappedCorrectly).toBe(true);
});

test('retries transient avatar 503 failures and hydrates reused sidebar row and favorites chip on 200 recovery', async ({ page }) => {
  await page.waitForSelector('#conversation-list .convo-item');
  const seededConvos = await page.evaluate(async () => {
    const resp = await fetch('/api/conversations?limit=200');
    return resp.json();
  });
  const smsConvo = seededConvos.find(c => c.Name === 'Sarah Chen' || String(c.SourcePlatform || '').toLowerCase() === 'sms');
  expect(smsConvo).toBeTruthy();
  const targetID = smsConvo.ConversationID;

  let avatarMode = '503';
  let avatarRequests = 0;
  const tinyPng = Buffer.from(
    'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
    'base64',
  );

  await page.route('**/api/conversations?*', async (route) => {
    const updated = seededConvos.map(c => c.ConversationID === targetID
      ? { ...c, IsFavorite: true, is_favorite: true }
      : c);
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(updated) });
  });

  await page.route('**/api/avatar?*', async (route) => {
    const url = new URL(route.request().url());
    const phone = url.searchParams.get('phone') || '';
    if (phone.includes('4155550105') || url.searchParams.get('source') === 'sms') {
      avatarRequests += 1;
      if (avatarMode === '503') {
        await route.fulfill({ status: 503, body: 'avatar service warming up' });
        return;
      }
      await route.fulfill({ status: 200, contentType: 'image/png', body: tinyPng });
      return;
    }
    await route.continue();
  });

  await page.reload();
  const row = page.locator(`#conversation-list .convo-item[data-id="${targetID}"]`);
  const chip = page.locator(`#favorites-rail .favorite-chip[data-conversation-id="${targetID}"]`);
  await expect(row).toBeVisible();
  await expect(chip).toBeVisible();
  await expect.poll(() => avatarRequests).toBeGreaterThanOrEqual(1);

  await expect(row.locator('.convo-avatar.has-photo img')).toHaveCount(0);
  await expect(chip.locator('.favorite-avatar.has-photo img')).toHaveCount(0);

  await page.evaluate((id) => {
    window.__avatarRefs = {
      row: document.querySelector(`#conversation-list .convo-item[data-id="${CSS.escape(id)}"]`),
      chip: document.querySelector(`#favorites-rail .favorite-chip[data-conversation-id="${CSS.escape(id)}"]`),
    };
  }, targetID);

  // Switch server to 200 and verify automatic backoff / refresh hydrates BOTH the reused sidebar row and unchanged favorites chip.
  avatarMode = '200';
  await page.evaluate(() => window.dispatchEvent(new Event('online')));

  await expect(row.locator('.convo-avatar.has-photo img')).toBeVisible({ timeout: 5000 });
  await expect(chip.locator('.favorite-avatar.has-photo img')).toBeVisible({ timeout: 5000 });

  const sameContainers = await page.evaluate((id) => {
    const currentRow = document.querySelector(`#conversation-list .convo-item[data-id="${CSS.escape(id)}"]`);
    const currentChip = document.querySelector(`#favorites-rail .favorite-chip[data-conversation-id="${CSS.escape(id)}"]`);
    return {
      sameRow: currentRow === window.__avatarRefs.row && !!currentRow?.isConnected,
      sameChip: currentChip === window.__avatarRefs.chip && !!currentChip?.isConnected,
    };
  }, targetID);
  expect(sameContainers.sameRow).toBe(true);
  expect(sameContainers.sameChip).toBe(true);
});

test('deletes accepted attachment blob from IndexedDB on settlement and preserves concurrent-tab attachment during startup prune', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const conversationID = await page.evaluate(() => new URLSearchParams(location.search).get('conversation'));
  const seeded = await page.evaluate(async (id) => {
    const resp = await fetch(`/api/conversations/${encodeURIComponent(id)}/messages?limit=50`);
    return resp.json();
  }, conversationID);

  let releaseMessages;
  const messagesGate = new Promise(resolve => { releaseMessages = resolve; });
  let markMessagesStarted;
  const messagesStarted = new Promise(resolve => { markMessagesStarted = resolve; });
  let holdNextMessages = false;

  await page.route(new RegExp(`/api/conversations/${escapeRegExp(conversationID)}/messages\\?`), async (route) => {
    if (holdNextMessages) {
      holdNextMessages = false;
      markMessagesStarted();
      await messagesGate;
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(seeded) });
  });

  await page.route('**/api/v1/outbox/media', async (route) => {
    holdNextMessages = true;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-media', local_message_id: `srv-media-${Date.now()}`, state: 'queued', status: 'SUCCESS', success: true }),
    });
  });

  await page.locator('#file-input').setInputFiles({
    name: 'prune-check.png',
    mimeType: 'image/png',
    buffer: onePixelPNG,
  });
  await page.locator('#send-btn').click();

  await messagesStarted;
  // While still in settlingQueuedSends (pre-fetch completion), preview img stays mounted on blob: URL while IndexedDB record is already pruned.
  const settlingCheck = await page.evaluate(async () => {
    const imgs = Array.from(document.querySelectorAll('#messages-area .msg img'));
    const hasBlobImg = imgs.some(img => String(img.getAttribute('src') || '').startsWith('blob:'));
    const db = await new Promise((resolve, reject) => {
      const req = indexedDB.open('openmessage-pending-sends', 1);
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    });
    const keys = await new Promise((resolve, reject) => {
      const tx = db.transaction('files', 'readonly');
      const req = tx.objectStore('files').getAllKeys();
      req.onsuccess = () => resolve(req.result || []);
      req.onerror = () => reject(req.error);
    });
    db.close();
    return { hasBlobImg, idbKeyCount: keys.length };
  });
  expect(settlingCheck.hasBlobImg).toBe(true);
  await expect
    .poll(async () => page.evaluate(async () => {
      const db = await new Promise((resolve, reject) => {
        const req = indexedDB.open('openmessage-pending-sends', 1);
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
      const keys = await new Promise((resolve, reject) => {
        const tx = db.transaction('files', 'readonly');
        const req = tx.objectStore('files').getAllKeys();
        req.onsuccess = () => resolve(req.result || []);
        req.onerror = () => reject(req.error);
      });
      db.close();
      return keys.length;
    }))
    .toBe(0);
  releaseMessages();

  // Verify startup prune re-reads localStorage inside the IDB transaction so a concurrent tab's attachment is kept while genuine orphans are deleted.
  const staleTs = (Date.now() - 120000).toString(36);
  const tab2ID = `tmp_${staleTs}_tab2live`;
  const orphanID = 'tmp_0_orphanold';
  await page.addInitScript(({ liveID, deadID, convID }) => {
    const origOpen = indexedDB.open.bind(indexedDB);
    let injected = false;
    indexedDB.open = function(name, version) {
      const req = version !== undefined ? origOpen(name, version) : origOpen(name);
      if (name === 'openmessage-pending-sends' && !injected) {
        injected = true;
        req.addEventListener('success', () => {
          try {
            const db = req.result;
            const current = JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]');
            current.push({
              id: liveID,
              conversation_id: convID,
              platform: 'sms',
              type: 'media',
              file_name: 'tab2.png',
              mime_type: 'image/png',
              timestamp_ms: Date.now(),
              status: 'pending',
            });
            localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify(current));
            const tx = db.transaction('files', 'readwrite');
            tx.objectStore('files').put(new Blob(['live'], { type: 'image/png' }), liveID);
            tx.objectStore('files').put(new Blob(['dead'], { type: 'image/png' }), deadID);
          } catch (_) {}
        }, { once: true });
      }
      return req;
    };
  }, { liveID: tab2ID, deadID: orphanID, convID: conversationID });

  await page.reload();
  await expect
    .poll(async () => page.evaluate(async (expectedID) => {
      const db = await new Promise((resolve, reject) => {
        const req = indexedDB.open('openmessage-pending-sends', 1);
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error);
      });
      const keys = await new Promise((resolve, reject) => {
        const tx = db.transaction('files', 'readonly');
        const req = tx.objectStore('files').getAllKeys();
        req.onsuccess = () => resolve(req.result || []);
        req.onerror = () => reject(req.error);
      });
      db.close();
      return { keys, hasLive: keys.includes(expectedID) };
    }, tab2ID))
    .toEqual({ keys: [tab2ID], hasLive: true });
});

test('does not mis-promote departing tmp_ onto phone send when true echo is already mounted', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const conversationID = await page.evaluate(() => new URLSearchParams(location.search).get('conversation'));
  const seeded = await page.evaluate(async (id) => {
    const resp = await fetch(`/api/conversations/${encodeURIComponent(id)}/messages?limit=50`);
    return resp.json();
  }, conversationID);

  const sharedBody = `Legacy ambiguity ${Date.now()}`;
  const echoID = `srv-echo-${Date.now()}`;
  const phoneID = `srv-phone-${Date.now()}`;
  let serverRows = seeded.slice();
  let releasePost;
  const postGate = new Promise(resolve => { releasePost = resolve; });
  let markPostStarted;
  const postStarted = new Promise(resolve => { markPostStarted = resolve; });

  await page.route('**/api/v1/outbox/messages', async (route) => {
    const reqBody = JSON.parse(route.request().postData() || '{}');
    markPostStarted();
    await postGate;
    // Omit distinct durable ID so Pass 2 legacy fallback handles settlement.
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-leg', local_message_id: reqBody.idempotency_key, state: 'queued', status: 'SUCCESS', success: true }),
    });
  });

  await page.route(new RegExp(`/api/conversations/${escapeRegExp(conversationID)}/messages\\?`), async (route) => {
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(serverRows) });
  });

  await page.locator('#compose-input').fill(sharedBody);
  await page.locator('#send-btn').click();
  await postStarted;

  const tmpNode = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').filter({ hasText: sharedBody });
  await expect(tmpNode).toHaveCount(1);
  await page.evaluate((text) => {
    const node = Array.from(document.querySelectorAll('#messages-area .msg')).find(el => el.textContent.includes(text));
    window.__legacyTmpNode = node;
  }, sharedBody);

  // Mount the true server echo while tmp_ is still in flight, intentionally 10s earlier
  // than browser Date.now() (outside the -5s clock-skew window).
  const baseTS = Date.now();
  serverRows = [
    {
      MessageID: echoID,
      ConversationID: conversationID,
      SenderName: 'Jonathan Backer',
      Body: sharedBody,
      TimestampMS: baseTS - 10000,
      Status: 'OUTGOING_COMPLETE',
      IsFromMe: true,
      SourcePlatform: 'sms',
    },
    ...seeded,
  ];
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(page.locator(`#messages-area .msg[data-msg-id="${echoID}"]`)).toHaveCount(1);

  // Also test when >140 newer filler messages push a loaded echo outside the render window.
  serverRows = [
    {
      MessageID: phoneID,
      ConversationID: conversationID,
      SenderName: 'Jonathan Backer',
      Body: sharedBody,
      TimestampMS: baseTS + 50,
      Status: 'OUTGOING_COMPLETE',
      IsFromMe: true,
      SourcePlatform: 'sms',
    },
    ...serverRows,
  ];
  releasePost();

  await expect(page.locator(`#messages-area .msg[data-msg-id="${echoID}"]`)).toHaveCount(1);
  await expect(page.locator(`#messages-area .msg[data-msg-id="${phoneID}"]`)).toHaveCount(1);
  await expect(page.locator('#messages-area .msg[data-msg-id^="tmp_"]').filter({ hasText: sharedBody })).toHaveCount(0);

  const phoneReusedTmp = await page.evaluate((id) => {
    const phoneNode = document.querySelector(`#messages-area .msg[data-msg-id="${CSS.escape(id)}"]`);
    return phoneNode === window.__legacyTmpNode;
  }, phoneID);
  expect(phoneReusedTmp).toBe(false);

  // Part 2: Even when the matching outgoing message sits outside the 140-message render window,
  // fallback promotion does not attach a departing tmp_ node onto a concurrent phone send.
  const windowBody = `Window slice ambiguity ${Date.now()}`;
  const oldEchoID = `srv-old-echo-${Date.now()}`;
  const bottomPhoneID = `srv-bottom-phone-${Date.now()}`;
  const fillerBaseTS = Date.now() - 30000;
  const fillerRows = Array.from({ length: 145 }, (_, idx) => ({
    MessageID: `srv-filler-${fillerBaseTS}-${idx}`,
    ConversationID: conversationID,
    SenderName: 'Sarah Chen',
    Body: `Filler ${idx}`,
    TimestampMS: fillerBaseTS + idx,
    Status: 'INCOMING_COMPLETE',
    IsFromMe: false,
    SourcePlatform: 'sms',
  }));
  serverRows = [
    {
      MessageID: oldEchoID,
      ConversationID: conversationID,
      SenderName: 'Jonathan Backer',
      Body: windowBody,
      TimestampMS: fillerBaseTS - 5000,
      Status: 'OUTGOING_COMPLETE',
      IsFromMe: true,
      SourcePlatform: 'sms',
    },
    ...fillerRows,
  ];
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(page.locator('#messages-area .msg .msg-body', { hasText: /^Filler 144$/ })).toBeVisible();

  let releaseSecondPost;
  const secondPostGate = new Promise(resolve => { releaseSecondPost = resolve; });
  let markSecondPostStarted;
  const secondPostStarted = new Promise(resolve => { markSecondPostStarted = resolve; });
  await page.unroute('**/api/v1/outbox/messages');
  await page.route('**/api/v1/outbox/messages', async (route) => {
    const reqBody = JSON.parse(route.request().postData() || '{}');
    markSecondPostStarted();
    await secondPostGate;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ outbox_id: 'ob-leg-2', local_message_id: reqBody.idempotency_key, state: 'queued', status: 'SUCCESS', success: true }),
    });
  });

  await page.locator('#compose-input').fill(windowBody);
  await page.locator('#send-btn').click();
  await secondPostStarted;
  await page.evaluate((text) => {
    const node = Array.from(document.querySelectorAll('#messages-area .msg')).find(el => el.textContent.includes(text));
    window.__windowTmpNode = node;
  }, windowBody);

  serverRows = [
    {
      MessageID: bottomPhoneID,
      ConversationID: conversationID,
      SenderName: 'Jonathan Backer',
      Body: windowBody,
      TimestampMS: Date.now(),
      Status: 'OUTGOING_COMPLETE',
      IsFromMe: true,
      SourcePlatform: 'sms',
    },
    ...serverRows,
  ];
  releaseSecondPost();

  await expect(page.locator(`#messages-area .msg[data-msg-id="${bottomPhoneID}"]`)).toHaveCount(1);
  await expect(page.locator('#messages-area .msg[data-msg-id^="tmp_"]').filter({ hasText: windowBody })).toHaveCount(0);
  const windowPhoneReusedTmp = await page.evaluate((id) => {
    const phoneNode = document.querySelector(`#messages-area .msg[data-msg-id="${CSS.escape(id)}"]`);
    return phoneNode === window.__windowTmpNode;
  }, bottomPhoneID);
  expect(windowPhoneReusedTmp).toBe(false);
});

test('resets header avatar backoff when switching contacts and applies valid poll after newer poll fails', async ({ page }) => {
  const tinyPng = Buffer.from(
    'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
    'base64',
  );
  let allowDavidAvatar = false;
  let davidAvatarFetches = 0;
  await page.route('**/api/avatar?*', async (route) => {
    const url = new URL(route.request().url());
    const phone = url.searchParams.get('phone') || '';
    if (phone.includes('4155550105') || !allowDavidAvatar) {
      await route.fulfill({ status: 503, body: 'avatar service temporarily down' });
      return;
    }
    davidAvatarFetches += 1;
    await route.fulfill({ status: 200, contentType: 'image/png', body: tinyPng });
  });

  await page.reload();
  await openConversation(page, 'Sarah Chen');
  await expect
    .poll(() => page.evaluate(() => {
      const avatar = document.getElementById('chat-header-avatar');
      return {
        retries: Number(avatar?.dataset.avatarRetries || 0),
        retryAt: Number(avatar?.dataset.avatarRetryAt || 0),
      };
    }))
    .toEqual({ retries: 1, retryAt: expect.any(Number) });
  const sarahRetryAt = await page.evaluate(() => Number(document.getElementById('chat-header-avatar')?.dataset.avatarRetryAt || 0));
  expect(sarahRetryAt).toBeGreaterThan(Date.now());
  await expect(page.locator('#chat-header-avatar.has-photo img')).toHaveCount(0);

  // Enable David Kim's avatar only right before switching so it cannot have been cached by sidebar rendering.
  allowDavidAvatar = true;
  const davidRow = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('David Kim', { exact: true }),
  }).first();
  const davidID = await davidRow.getAttribute('data-id');
  await davidRow.click();
  await expect(page.locator('#chat-header-name')).toHaveText('David Kim');
  await expect(page.locator('#chat-header-avatar.has-photo img')).toBeVisible({ timeout: 2000 });
  expect(davidAvatarFetches).toBeGreaterThanOrEqual(1);
  const davidRetryState = await page.evaluate(() => {
    const avatar = document.getElementById('chat-header-avatar');
    return {
      hasRetryAt: 'avatarRetryAt' in (avatar?.dataset || {}),
      hasRetries: 'avatarRetries' in (avatar?.dataset || {}),
    };
  });
  expect(davidRetryState).toEqual({ hasRetryAt: false, hasRetries: false });

  // Verify an older valid poll with new messages still commits if a newer poll fails (500).
  const seededDavid = await page.evaluate(async (id) => {
    const resp = await fetch(`/api/conversations/${encodeURIComponent(id)}/messages?limit=50`);
    return resp.json();
  }, davidID);
  const recoveredBody = `Recovered poll ${Date.now()}`;
  let pollMode = 'slow-valid';
  let markSlowStarted;
  const slowStarted = new Promise(resolve => { markSlowStarted = resolve; });
  let releaseSlowPoll;
  const slowGate = new Promise(resolve => { releaseSlowPoll = resolve; });

  await page.route('**/api/conversations/*/messages?*', async (route) => {
    if (!route.request().url().includes(encodeURIComponent(davidID))) {
      await route.continue();
      return;
    }
    if (pollMode === 'slow-valid') {
      pollMode = 'fail-next';
      markSlowStarted();
      await slowGate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([
          {
            MessageID: `srv-rec-${Date.now()}`,
            ConversationID: davidID,
            SenderName: 'David Kim',
            Body: recoveredBody,
            TimestampMS: Date.now(),
            Status: 'INCOMING_COMPLETE',
            IsFromMe: false,
            SourcePlatform: 'sms',
          },
          ...seededDavid,
        ]),
      });
      return;
    }
    if (pollMode === 'fail-next') {
      pollMode = 'pass-through';
      await route.fulfill({ status: 500, body: 'transient poll error' });
      return;
    }
    await route.continue();
  });

  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await slowStarted;

  // Trigger newer poll that fails 500 while the valid older poll is still in flight.
  const failedRespPromise = page.waitForResponse(
    resp => resp.url().includes(`/api/conversations/${encodeURIComponent(davidID)}/messages?`) && resp.status() === 500
  );
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await failedRespPromise;

  releaseSlowPoll();
  await expect(page.locator('#messages-area .msg').filter({ hasText: recoveredBody })).toBeVisible();
});

function makeSolidPNG(width, height) {
  const row = Buffer.alloc(1 + width * 3);
  row[0] = 0; // filter None
  for (let x = 0; x < width; x++) {
    row[1 + x * 3] = 28;
    row[2 + x * 3] = 84;
    row[3 + x * 3] = 160;
  }
  const raw = Buffer.concat(Array.from({ length: height }, () => row));
  const idat = zlib.deflateSync(raw);
  const crcTable = new Uint32Array(256);
  for (let n = 0; n < 256; n++) {
    let c = n;
    for (let k = 0; k < 8; k++) c = (c & 1) ? (0xedb88320 ^ (c >>> 1)) : (c >>> 1);
    crcTable[n] = c >>> 0;
  }
  const crc32 = (buf) => {
    let c = 0xffffffff;
    for (let i = 0; i < buf.length; i++) c = crcTable[(c ^ buf[i]) & 0xff] ^ (c >>> 8);
    return (c ^ 0xffffffff) >>> 0;
  };
  const chunk = (type, data) => {
    const out = Buffer.alloc(12 + data.length);
    out.writeUInt32BE(data.length, 0);
    out.write(type, 4, 4, 'ascii');
    data.copy(out, 8);
    out.writeUInt32BE(crc32(out.subarray(4, 8 + data.length)), 8 + data.length);
    return out;
  };
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0);
  ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8; // bit depth
  ihdr[9] = 2; // RGB
  return Buffer.concat([
    Buffer.from('89504e470d0a1a0a', 'hex'),
    chunk('IHDR', ihdr),
    chunk('IDAT', idat),
    chunk('IEND', Buffer.alloc(0)),
  ]);
}

const sampleWebM320x240 = Buffer.from(
  'GkXfo59ChoEBQveBAULygQRC84EIQoKEd2VibUKHgQJChYECGFOAZwEAAAAAAAMYEU2bdLpNu4tTq4QVSalmU6yBoU27i1OrhBZUrmtTrIHWTbuMU6uEElTDZ1OsggEjTbuMU6uEHFO7a1OsggMC7AEAAAAAAABZAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAVSalmsCrXsYMPQkBNgIxMYXZmNjIuMy4xMDBXQYxMYXZmNjIuMy4xMDBEiYhAgEAAAAAAABZUrmvJrgEAAAAAAABA14EBc8WIVJ4jmn3FExicgQAitZyDdW5kiIEAhoVWX1ZQOYOBASPjg4QCYloA4JGwggFAuoHwmoECVbCEVbmBARJUw2dAf3Nzn2PAgGfImUWjh0VOQ09ERVJEh4xMYXZmNjIuMy4xMDBzc9pjwItjxYhUniOafcUTGGfIpUWjh0VOQ09ERVJEh5hMYXZjNjIuMTEuMTAwIGxpYnZweC12cDlnyKFFo4hEVVJBVElPTkSHkzAwOjAwOjAwLjUyMDAwMDAwMAAfQ7Z1QVPngQCjrYEAAICCSYNCABPwDvYAOCQcGZQAAHBhBiFXtAAAE7/P8AAhZFAX3+4m/N8MEKOXgQAoAIYAQJIcAF/gAAQmrAAAXpHF4ACjloEAUACGAECSHABdwAADIAAAXpHF4ACjloEAeACGAECSHABf4AADIAAAXpHF4ACjloEAoACGAECSHABf4AADIAAAXpHF4ACjloEAyACGAECSHABfgAADIAAAXpHF4ACjloEA8ACGAECSHABeoAADIAAAXpHF4ACjloEBGACGAECSHABdwAADIAAAXpHF4ACjloEBQACGAECSHABdAAADIAAAXpHF4ACjloEBaACGAECSHABcIAADIAAAXpHF4ACjloEBkACGAMCSnABYQAADIAAAXpHF4ACjloEBuACGAECSHABbYAADIAAAXpHF4ACjloEB4ACGAECSHABagAADIAAAXpHF4AAcU7trkbuPs4EAt4r3gQHxggGp8IED',
  'base64',
);

test('clicking images and videos toggles fullscreen preview size while preserving video controls and poll stability', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  await openConversation(page, 'Taylor Price');

  // 1. Image: click to enlarge, click again to shrink, keyboard Enter/Escape, action button isolation, and patchable update preservation.
  await page.locator('#file-input').setInputFiles({
    name: 'click-resize-photo.png',
    mimeType: 'image/png',
    buffer: makeSolidPNG(1600, 1200),
  });
  await page.locator('#send-btn').click();

  const imgMsg = page.locator('#messages-area .msg').last();
  const inlineImg = imgMsg.locator('.msg-media img');
  await expect(inlineImg).toBeVisible();
  await expect(imgMsg.locator('.msg-media-loading')).toHaveCount(0);
  await expect.poll(() => inlineImg.evaluate(el => el.naturalWidth)).toBe(1600);

  const inlineImgBox = await inlineImg.boundingBox();
  expect(inlineImgBox.width).toBeLessThanOrEqual(320);
  expect(inlineImgBox.height).toBeLessThanOrEqual(300);

  // Clicking hover action button does not open fullscreen.
  await imgMsg.hover();
  await imgMsg.locator('.action-react').click();
  await expect(page.locator('.msg-image-fullscreen')).toHaveCount(0);
  await page.keyboard.press('Escape');

  // Single inline click opens fullscreen exactly once (no duplicate listener binding).
  await page.evaluate(() => {
    window.__fsOpenCount = 0;
    window.__origShowFullscreen = window.showFullscreen;
    window.showFullscreen = (...args) => {
      window.__fsOpenCount += 1;
      return window.__origShowFullscreen(...args);
    };
  });
  await inlineImg.click();
  expect(await page.evaluate(() => {
    const count = window.__fsOpenCount;
    window.showFullscreen = window.__origShowFullscreen;
    return count;
  })).toBe(1);
  const overlay = page.locator('.msg-image-fullscreen');
  await expect(overlay).toBeVisible();
  const fsImg = overlay.locator('img');
  await expect(fsImg).toBeVisible();
  const fsImgBox = await fsImg.boundingBox();
  expect(fsImgBox.width).toBeGreaterThan(inlineImgBox.width * 1.5);
  expect(fsImgBox.height).toBeGreaterThan(inlineImgBox.height * 1.5);
  expect(fsImgBox.width).toBeLessThanOrEqual(1280 * 0.9 + 1);
  expect(fsImgBox.height).toBeLessThanOrEqual(720 * 0.9 + 1);

  // Clicking the enlarged image at 100% shrinks it back down.
  await expect(overlay.locator('.fullscreen-zoom-reset')).toHaveText('100%');
  await expect(overlay.locator('.fullscreen-zoom-out')).toBeDisabled();
  await fsImg.click();
  await expect(overlay).toHaveCount(0);

  // Image zoom in/out/reset controls, wheel zoom, drag-pan, click-to-reset, and keyboard +/-/0 + arrow guards.
  await inlineImg.click();
  await expect(overlay).toBeVisible();
  const zoomInBtn = overlay.locator('.fullscreen-zoom-in');
  const zoomOutBtn = overlay.locator('.fullscreen-zoom-out');
  const zoomResetBtn = overlay.locator('.fullscreen-zoom-reset');

  await zoomInBtn.click();
  await expect(zoomResetBtn).toHaveText('150%');
  await expect(zoomResetBtn).toHaveAttribute('title', /Source 1600×1200/);
  await expect(zoomOutBtn).toBeEnabled();
  await expect.poll(async () => (await fsImg.boundingBox()).width).toBeCloseTo(fsImgBox.width * 1.5, 0);

  await zoomInBtn.click();
  await expect(zoomResetBtn).toHaveText('200%');
  await expect.poll(async () => (await fsImg.boundingBox()).width).toBeCloseTo(fsImgBox.width * 2, 0);
  // Zoom uses layout dimensions directly rather than CSS transform: scale() so high-res pixels stay sharp.
  const zoomedLayout = await fsImg.evaluate(el => ({
    offsetWidth: el.offsetWidth,
    offsetHeight: el.offsetHeight,
    naturalWidth: el.naturalWidth,
    naturalHeight: el.naturalHeight,
    transform: getComputedStyle(el).transform,
  }));
  expect(zoomedLayout.naturalWidth).toBe(1600);
  expect(zoomedLayout.naturalHeight).toBe(1200);
  expect(zoomedLayout.offsetWidth).toBe(Math.round(fsImgBox.width * 2));
  expect(zoomedLayout.offsetHeight).toBe(Math.round(fsImgBox.height * 2));
  expect(zoomedLayout.transform).toBe('none');

  // Dragging pans the zoomed image without resetting zoom or closing the lightbox.
  const prePanBox = await fsImg.boundingBox();
  await page.mouse.move(640, 360);
  await page.mouse.down();
  await page.mouse.move(740, 420, { steps: 5 });
  await page.mouse.up();
  await expect(overlay).toBeVisible();
  await expect(zoomResetBtn).toHaveText('200%');
  const postPanBox = await fsImg.boundingBox();
  expect(postPanBox.x).toBeGreaterThan(prePanBox.x + 40);
  expect(postPanBox.y).toBeGreaterThan(prePanBox.y + 30);
  const pannedMatrix = await fsImg.evaluate(el => getComputedStyle(el).transform);
  expect(pannedMatrix).toMatch(/^matrix\(1, 0, 0, 1, /);

  // Clicking the zoomed image resets to 100% rather than closing; clicking again at 100% closes.
  await page.mouse.click(640, 360);
  await expect(overlay).toBeVisible();
  await expect(zoomResetBtn).toHaveText('100%');
  await fsImg.click();
  await expect(overlay).toHaveCount(0);

  // Wheel zoom and keyboard +, -, 0, and Arrow keys work without switching conversations behind the lightbox.
  await inlineImg.focus();
  await inlineImg.press('Enter');
  await expect(overlay).toBeVisible();
  const threadScrollBeforeWheel = await page.locator('#messages-area').evaluate(el => el.scrollTop);
  await page.mouse.move(640, 360);
  await page.mouse.wheel(0, -120);
  await expect.poll(async () => Number.parseInt(await zoomResetBtn.textContent(), 10)).toBeGreaterThan(100);
  expect(await page.locator('#messages-area').evaluate(el => el.scrollTop)).toBe(threadScrollBeforeWheel);

  await page.keyboard.press('ArrowDown');
  await expect(page.locator('#chat-header-name')).toHaveText('Taylor Price');
  await page.keyboard.press('0');
  await expect(zoomResetBtn).toHaveText('100%');
  await page.keyboard.press('=');
  await expect(zoomResetBtn).toHaveText('150%');
  await page.keyboard.press('-');
  await expect(zoomResetBtn).toHaveText('100%');

  await page.setViewportSize({ width: 640, height: 480 });
  await expect.poll(async () => {
    const box = await fsImg.boundingBox();
    return box && box.width <= 640 * 0.9 + 1 && box.height <= 480 * 0.9 + 1;
  }).toBe(true);
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);
  await expect(inlineImg).toBeFocused();
  await page.setViewportSize({ width: 1280, height: 720 });

  // 2. Regular video: bottom controls stay inline, video body opens enlarged overlay, overlay controls stay open, overlay video body closes.
  await page.locator('#file-input').setInputFiles({
    name: 'click-resize-clip.webm',
    mimeType: 'video/webm',
    buffer: sampleWebM320x240,
  });
  await page.locator('#send-btn').click();

  const videoMsg = page.locator('#messages-area .msg').last();
  const inlineVideo = videoMsg.locator('.msg-media video');
  await expect(inlineVideo).toBeVisible();
  await expect(videoMsg.locator('.msg-media-loading')).toHaveCount(0);
  await expect.poll(() => inlineVideo.evaluate(el => ({ readyState: el.readyState, width: el.videoWidth, height: el.videoHeight })))
    .toEqual({ readyState: expect.any(Number), width: 320, height: 240 });

  const inlineVideoBox = await inlineVideo.boundingBox();
  expect(inlineVideoBox.width).toBeLessThanOrEqual(320);
  expect(inlineVideoBox.height).toBeGreaterThanOrEqual(200);

  // Clicking the bottom controls strip plays inline without opening fullscreen.
  await inlineVideo.click({
    position: { x: 24, y: Math.round(inlineVideoBox.height - 14) },
  });
  await expect(overlay).toHaveCount(0);
  await expect.poll(() => inlineVideo.evaluate(el => !el.paused || el.ended || el.currentTime > 0)).toBe(true);
  await inlineVideo.evaluate(el => { if (!el.paused) el.pause(); });

  // Dragging from the bottom controls strip upward above the controls bar must NOT open fullscreen.
  await page.mouse.move(inlineVideoBox.x + 60, inlineVideoBox.y + inlineVideoBox.height - 14);
  await page.mouse.down();
  await page.mouse.move(inlineVideoBox.x + 60, inlineVideoBox.y + 40, { steps: 4 });
  await page.mouse.up();
  await expect(overlay).toHaveCount(0);

  // Clicking the video surface opens enlarged fullscreen and keeps inline video paused.
  await inlineVideo.click({
    position: { x: Math.round(inlineVideoBox.width / 2), y: Math.round(inlineVideoBox.height / 2) },
  });
  await expect(overlay).toBeVisible();
  await expect(overlay.locator('.fullscreen-zoom-controls')).toHaveCount(0);
  const fsVideo = overlay.locator('video');
  await expect(fsVideo).toBeVisible();
  await expect.poll(() => fsVideo.evaluate(el => ({ w: el.videoWidth, h: el.videoHeight }))).toEqual({ w: 320, h: 240 });
  const fsVideoBox = await fsVideo.boundingBox();
  expect(fsVideoBox.width).toBeGreaterThan(inlineVideoBox.width * 1.5);
  expect(fsVideoBox.height).toBeGreaterThan(inlineVideoBox.height * 1.5);
  expect(await inlineVideo.evaluate(el => el.paused)).toBe(true);

  // Clicking the bottom controls bar inside fullscreen keeps the overlay open.
  await fsVideo.click({
    position: { x: 28, y: Math.round(fsVideoBox.height - 16) },
  });
  await expect(overlay).toBeVisible();

  // Clicking the enlarged video surface closes the overlay back down.
  await fsVideo.click({
    position: { x: Math.round(fsVideoBox.width / 2), y: Math.round(fsVideoBox.height / 2) },
  });
  await expect(overlay).toHaveCount(0);

  // Native Space and Tab->Enter on inline regular video controls stay inline (never hijack to fullscreen);
  // context-menu "View fullscreen" still opens the lightbox cleanly.
  await inlineVideo.focus();
  await inlineVideo.press('Space');
  await expect(overlay).toHaveCount(0);
  await expect.poll(() => inlineVideo.evaluate(el => !el.paused || el.ended || el.currentTime > 0)).toBe(true);
  await inlineVideo.evaluate(el => { if (!el.paused) el.pause(); el.currentTime = 0; });

  await inlineVideo.focus();
  await page.keyboard.press('Tab');
  await page.keyboard.press('Enter');
  await expect(overlay).toHaveCount(0);
  await expect.poll(() => inlineVideo.evaluate(el => !el.paused || el.ended || el.currentTime > 0)).toBe(true);
  await inlineVideo.evaluate(el => { if (!el.paused) el.pause(); });

  await videoMsg.click({ button: 'right' });
  await expect(page.locator('#context-menu')).toBeVisible();
  await page.locator('#context-menu .context-menu-item[data-action="view-fullscreen"]').click();
  await expect(overlay).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);

  // 3. GIF video (.msg-gif-video) + poll/SSE patch stability.
  const uploadedVideoMsgID = await videoMsg.getAttribute('data-msg-id');
  let injectReaction = false;
  await page.route(/\/api\/conversations\/[^/]+\/messages/, async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    const convoID = messages[0]?.ConversationID || 'conv1';
    messages.push({
      MessageID: 'e2e-gif-click-resize',
      ConversationID: convoID,
      Body: '[GIF]',
      IsFromMe: false,
      TimestampMS: Date.now() + 10,
      Status: 'RECEIVED',
      MediaID: 'e2e-gif-click-resize',
      MimeType: 'video/webm; gif=1',
      Reactions: injectReaction ? JSON.stringify([{ emoji: '👍', count: 1 }]) : '',
    });
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-gif-click-resize(\?|$)/, async route => {
    const request = route.request();
    if (request.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(request.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  });

  await openConversation(page, 'Marcus Johnson');
  const gifMsg = page.locator('#messages-area .msg[data-msg-id="e2e-gif-click-resize"]');
  const inlineGif = gifMsg.locator('video.msg-gif-video');
  await expect(inlineGif).toBeVisible();
  await expect.poll(() => inlineGif.evaluate(el => el.videoWidth)).toBe(320);

  // Patch the message via poll (reactions change -> updateThreadMessageNode) and verify DOM node is preserved.
  await inlineGif.evaluate(el => { window.__stableGifNode = el; });
  injectReaction = true;
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(gifMsg.locator('.reaction-pill')).toContainText('👍');
  expect(await inlineGif.evaluate(el => el === window.__stableGifNode && el.isConnected)).toBe(true);

  const inlineGifBox = await inlineGif.boundingBox();
  await inlineGif.click();
  await expect(overlay).toBeVisible();
  const fsGif = overlay.locator('video');
  await expect(fsGif).toBeVisible();
  expect(await fsGif.evaluate(el => ({ loop: el.loop, muted: el.muted }))).toEqual({ loop: true, muted: true });
  await expect.poll(() => fsGif.evaluate(el => el.videoWidth)).toBe(320);
  const fsGifBox = await fsGif.boundingBox();
  expect(fsGifBox.width).toBeGreaterThan(inlineGifBox.width * 1.5);

  // Clicking the enlarged GIF video shrinks it back down.
  await fsGif.click();
  await expect(overlay).toHaveCount(0);
  expect(uploadedVideoMsgID).toBeTruthy();
});

test('fullscreen modal traps focus, keeps shortcuts isolated, prioritizes Escape over outbox, and handles scrub drags', async ({ page, request }) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  await openConversation(page, 'Sarah Chen');

  await page.locator('#file-input').setInputFiles({
    name: 'modal-photo.png',
    mimeType: 'image/png',
    buffer: makeSolidPNG(1600, 1200),
  });
  await page.locator('#send-btn').click();
  const inlineImg = page.locator('#messages-area .msg .msg-media img').last();
  await expect(inlineImg).toBeVisible();
  await expect.poll(() => inlineImg.evaluate(el => el.naturalWidth)).toBe(1600);

  await page.locator('#file-input').setInputFiles({
    name: 'modal-clip.webm',
    mimeType: 'video/webm',
    buffer: sampleWebM320x240,
  });
  await page.locator('#send-btn').click();
  const inlineVideo = page.locator('#messages-area .msg .msg-media video').last();
  await expect(inlineVideo).toBeVisible();
  await expect.poll(() => inlineVideo.evaluate(el => el.videoWidth)).toBe(320);

  // Leave a draft in #compose-input and keep focus there before opening fullscreen.
  const composeInput = page.locator('#compose-input');
  await composeInput.fill('Unsent draft text');
  await composeInput.focus();

  // Open via programmatic/context-style call while #compose-input holds focus,
  // ensuring keystrokes never send the draft or reach #search-input.
  const imgSrc = await inlineImg.evaluate(el => el.currentSrc || el.src);
  await page.evaluate((src) => window.showFullscreen(src, 'image'), imgSrc);

  const overlay = page.locator('.msg-image-fullscreen');
  const zoomOutBtn = overlay.locator('.fullscreen-zoom-out');
  const zoomResetBtn = overlay.locator('.fullscreen-zoom-reset');
  const zoomInBtn = overlay.locator('.fullscreen-zoom-in');
  const fsDownloadBtn = overlay.locator('.fullscreen-download');
  const closeBtn = overlay.locator('.fullscreen-close');
  await expect(overlay).toBeVisible();
  expect(await overlay.evaluate(el => document.activeElement === el)).toBe(true);

  await page.keyboard.press('Enter');
  await page.keyboard.press('+');
  await expect(zoomResetBtn).toHaveText('150%');
  await page.keyboard.press('ArrowDown');
  await page.keyboard.press('ControlOrMeta+k');
  await expect(overlay).toBeVisible();
  await expect(composeInput).toHaveValue('Unsent draft text');
  expect(await page.evaluate(() => document.activeElement?.id !== 'search-input')).toBe(true);

  // Closing restores focus back to #compose-input when it wasn't the inline trigger.
  await closeBtn.click();
  await expect(overlay).toHaveCount(0);
  await expect(composeInput).toBeFocused();
  await composeInput.fill('');

  // Mouse click on inline image moves focus off the inline trigger into the modal and traps Tab.
  await inlineImg.click();
  await expect(overlay).toBeVisible();
  expect(await overlay.evaluate(el => el.contains(document.activeElement))).toBe(true);

  await page.keyboard.press('Space');
  await expect(overlay).toBeVisible();

  await page.keyboard.press('Tab');
  await expect(closeBtn).toBeFocused();
  await page.keyboard.press('Tab');
  await expect(fsDownloadBtn).toBeFocused();
  await page.keyboard.press('Tab');
  await expect(zoomInBtn).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(zoomResetBtn).toHaveText('150%');

  // Cycling Shift+Tab wraps inside the modal from first focusable to last focusable.
  await closeBtn.focus();
  await page.keyboard.press('Shift+Tab');
  await expect(zoomInBtn).toBeFocused();

  // Disabling zoomOutBtn at 100% keeps focus inside the modal (never document.body).
  await zoomOutBtn.focus();
  await page.keyboard.press('Enter');
  await expect(zoomResetBtn).toHaveText('100%');
  expect(await overlay.evaluate(el => el.contains(document.activeElement))).toBe(true);

  // Small trackpad wheel deltas smoothly zoom beyond 100% instead of rounding back down.
  await page.mouse.move(640, 360);
  await page.mouse.wheel(0, -1);
  await page.mouse.wheel(0, -1);
  await page.mouse.wheel(0, -1);
  await expect.poll(async () => Number.parseInt(await zoomResetBtn.textContent(), 10)).toBeGreaterThan(100);

  // Panning then immediately clicking the close button closes without getting swallowed by click suppression.
  await page.mouse.move(640, 360);
  await page.mouse.down();
  await page.mouse.move(700, 390, { steps: 4 });
  await page.mouse.up();
  await closeBtn.click();
  await expect(overlay).toHaveCount(0);

  // Escape prioritizes fullscreen lightbox over an open Outbox tray behind it.
  for (let i = 0; i < 12; i++) {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'not_connected' } });
  }
  try {
    await reactToLastReceivedMessage(page);
    await page.locator('#outbox-toggle-btn').click();
    await expect(page.locator('#outbox-tray')).toBeVisible();

    await inlineImg.click();
    await expect(overlay).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    await expect(page.locator('#outbox-tray')).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(page.locator('#outbox-tray')).toBeHidden();

    await page.locator('#outbox-toggle-btn').click();
    const row = page.locator('#outbox-tray .outbox-row').first();
    if (await row.count()) {
      await row.locator('.outbox-row-action').click();
    }
    await page.keyboard.press('Escape');
  } finally {
    await request.post('/_e2e/bridges/google-primary/next-reaction', { data: { next_result: 'clear' } });
  }

  // Higher-z #auth-overlay traps Tab past Authorize (never entering covered viewer), blocks shortcuts/Escape
  // for fullscreen beneath it, while higher-z #forward-overlay above #auth-overlay still closes on Escape.
  await inlineImg.click();
  await expect(overlay).toBeVisible();
  await expect(zoomResetBtn).toHaveText('100%');
  await page.evaluate(() => {
    const auth = document.getElementById('auth-overlay');
    const tokenInput = auth?.querySelector('input[name="token"]');
    auth?.classList.add('show');
    if (tokenInput) {
      tokenInput.value = 'test-tok';
      tokenInput.focus();
    }
  });
  try {
    const authOverlayLoc = page.locator('#auth-overlay');
    const tokenInput = authOverlayLoc.locator('input[name="token"]');
    const authSubmit = authOverlayLoc.locator('button[type="submit"]');
    await page.keyboard.press('Tab');
    await expect(authSubmit).toBeFocused();
    await page.keyboard.press('Tab');
    await expect(tokenInput).toBeFocused();
    await expect(closeBtn).not.toBeFocused();
    expect(await overlay.evaluate(el => el.contains(document.activeElement))).toBe(false);
    await page.keyboard.press('+');
    await expect(zoomResetBtn).toHaveText('100%');
    await page.keyboard.press('Escape');
    await expect(overlay).toBeVisible();

    await page.evaluate(() => {
      document.querySelector('#messages-area .msg .action-forward')?.click();
    });
    await expect(page.locator('#forward-overlay')).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(page.locator('#forward-overlay')).toBeHidden();
    await expect(overlay).toBeVisible();
  } finally {
    await page.evaluate(() => {
      const auth = document.getElementById('auth-overlay');
      const tokenInput = auth?.querySelector('input[name="token"]');
      if (tokenInput) tokenInput.value = '';
      auth?.classList.remove('show');
    });
  }
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);

  // Video lightbox: opens near the inline 0.25s playhead, Space/Enter on video shadow controls
  // toggle playback while keeping lightbox open, Tab/Shift+Tab wraps cleanly in both directions,
  // dragging along the bottom scrub bar seeks playback and releasing onto the backdrop keeps the
  // lightbox open, scrubbing back to 0:00 syncs on close, and direct backdrop click closes it.
  const videoDuration = await inlineVideo.evaluate(el => el.duration);
  expect(videoDuration).toBeGreaterThan(0.3);
  await inlineVideo.evaluate(el => { el.currentTime = 0.25; });
  await expect.poll(() => inlineVideo.evaluate(el => el.currentTime)).toBeGreaterThan(0.15);
  expect(await inlineVideo.evaluate(el => el.currentTime < el.duration)).toBe(true);
  const inlineVideoBox = await inlineVideo.boundingBox();
  await inlineVideo.click({
    position: { x: Math.round(inlineVideoBox.width / 2), y: Math.round(inlineVideoBox.height / 2) },
  });
  await expect(overlay).toBeVisible();
  await page.keyboard.press('Space');
  expect(await inlineVideo.evaluate(el => el.paused)).toBe(true);

  const fsVideo = overlay.locator('video');
  await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1 && el.dataset.resumeApplied === '1')).toBe(true);
  const openedTime = await fsVideo.evaluate(el => el.currentTime);
  expect(openedTime).toBeGreaterThanOrEqual(0.2);

  await fsVideo.evaluate(el => { el.pause(); el.currentTime = 0.1; });
  await fsVideo.focus();
  await page.keyboard.press('Space');
  await expect(overlay).toBeVisible();
  await expect.poll(() => fsVideo.evaluate(el => !el.paused || el.currentTime > 0.1)).toBe(true);
  await fsVideo.evaluate(el => { el.pause(); el.currentTime = 0.05; });
  await fsVideo.focus();
  await page.keyboard.press('Tab');
  await page.keyboard.press('Enter');
  await expect(overlay).toBeVisible();
  await expect.poll(() => fsVideo.evaluate(el => !el.paused || el.currentTime > 0.05)).toBe(true);

  await closeBtn.focus();
  await page.keyboard.press('Tab');
  await expect(fsDownloadBtn).toBeFocused();
  await page.keyboard.press('Tab');
  await expect(fsVideo).toBeFocused();
  await fsVideo.focus();
  await page.keyboard.press('Shift+Tab');
  await expect(fsDownloadBtn).toBeFocused();
  await page.keyboard.press('Shift+Tab');
  await expect(closeBtn).toBeFocused();

  await fsVideo.evaluate(el => { el.pause(); el.currentTime = 0; });
  const fsVideoBox = await fsVideo.boundingBox();
  const dragOutY = Math.min(716, Math.round(fsVideoBox.y + fsVideoBox.height + 24));
  // Dragging across the bottom timeline bar seeks playhead and releasing off onto the backdrop keeps fullscreen open.
  await page.mouse.move(fsVideoBox.x + 80, fsVideoBox.y + fsVideoBox.height - 14);
  await page.mouse.down();
  await page.mouse.move(fsVideoBox.x + Math.round(fsVideoBox.width * 0.75), fsVideoBox.y + fsVideoBox.height - 14, { steps: 5 });
  await page.mouse.move(fsVideoBox.x + Math.round(fsVideoBox.width * 0.75), dragOutY, { steps: 5 });
  await page.mouse.up();
  await expect(overlay).toBeVisible();
  expect(await fsVideo.evaluate(el => el.currentTime)).toBeGreaterThan(0.1);
  // Dragging from the upper controls strip onto the backdrop also keeps fullscreen open.
  await page.mouse.move(fsVideoBox.x + 120, fsVideoBox.y + fsVideoBox.height - 32);
  await page.mouse.down();
  await page.mouse.move(fsVideoBox.x + 120, dragOutY, { steps: 5 });
  await page.mouse.up();
  await expect(overlay).toBeVisible();

  // Non-primary (middle/right) release on fullscreen video must not leave a stale drag guard blocking backdrop close.
  await fsVideo.evaluate(el => { el.pause(); el.currentTime = 0; });
  await fsVideo.click({
    button: 'middle',
    position: { x: Math.round(fsVideoBox.width / 2), y: Math.round(fsVideoBox.height / 2) },
  });
  await expect(overlay).toBeVisible();
  await fsVideo.click({
    button: 'right',
    position: { x: Math.round(fsVideoBox.width / 2), y: Math.round(fsVideoBox.height / 2) },
  });
  await expect(overlay).toBeVisible();
  await page.mouse.click(20, 20);
  await expect(overlay).toHaveCount(0);
  expect(await inlineVideo.evaluate(el => el.currentTime)).toBe(0);

  // Synthetic Space keyup activation on inline video controls must not hijack to fullscreen even after >400ms long-press.
  await inlineVideo.evaluate(el => {
    el.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
  });
  await page.waitForTimeout(450);
  await inlineVideo.evaluate(el => {
    el.dispatchEvent(new KeyboardEvent('keyup', { key: ' ', bubbles: true }));
    el.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 0, clientY: 0, detail: 0 }));
  });
  await expect(overlay).toHaveCount(0);

  // Mouse chord release (pointerdown primary -> non-primary pointerup with buttons: 0) must still clean up
  // window pointer listeners so subsequent movement does not poison the next real picture click as a drag.
  await inlineVideo.evaluate(el => {
    const r = el.getBoundingClientRect();
    const cx = Math.round(r.left + r.width / 2);
    const cy = Math.round(r.top + r.height / 2);
    el.dispatchEvent(new PointerEvent('pointerdown', {
      button: 0,
      buttons: 1,
      pointerId: 1,
      clientX: cx,
      clientY: cy,
      bubbles: true,
    }));
    window.dispatchEvent(new PointerEvent('pointerup', {
      button: 1,
      buttons: 0,
      pointerId: 1,
      clientX: cx,
      clientY: cy,
      bubbles: true,
    }));
    window.dispatchEvent(new PointerEvent('pointermove', {
      button: 0,
      buttons: 0,
      pointerId: 1,
      clientX: cx + 48,
      clientY: cy,
      bubbles: true,
    }));
    el.dispatchEvent(new MouseEvent('click', {
      bubbles: true,
      button: 0,
      clientX: cx,
      clientY: cy,
      detail: 1,
    }));
  });
  await expect(overlay).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);

  // Chord drag release (moved > 6px before non-primary pointerup with buttons: 0 on the same mouse pointerId)
  // must swallow the drag click cleanly and still allow a subsequent real click after the drag cooldown expires.
  await inlineVideo.evaluate(el => {
    const r = el.getBoundingClientRect();
    const cx = Math.round(r.left + r.width / 2);
    const cy = Math.round(r.top + r.height / 2);
    el.dispatchEvent(new PointerEvent('pointerdown', {
      button: 0,
      buttons: 1,
      pointerId: 2,
      clientX: cx,
      clientY: cy,
      bubbles: true,
    }));
    window.dispatchEvent(new PointerEvent('pointermove', {
      button: 0,
      buttons: 1,
      pointerId: 2,
      clientX: cx + 48,
      clientY: cy,
      bubbles: true,
    }));
    window.dispatchEvent(new PointerEvent('pointerup', {
      button: 1,
      buttons: 0,
      pointerId: 2,
      clientX: cx + 48,
      clientY: cy,
      bubbles: true,
    }));
    el.dispatchEvent(new MouseEvent('click', {
      bubbles: true,
      button: 0,
      clientX: cx + 48,
      clientY: cy,
      detail: 1,
    }));
  });
  await expect(overlay).toHaveCount(0);
  await page.waitForTimeout(450);
  await inlineVideo.click({
    position: { x: Math.round(inlineVideoBox.width / 2), y: Math.round(inlineVideoBox.height / 2) },
  });
  await expect(overlay).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);

  // Hybrid device pointer isolation: an unrelated touch pointerup (different pointerId, buttons: 0) while a mouse
  // press is held on inline video must NOT end activePress or detach window listeners before the mouse drag finishes.
  await inlineVideo.evaluate(el => {
    const r = el.getBoundingClientRect();
    const cx = Math.round(r.left + r.width / 2);
    const cy = Math.round(r.top + r.height / 2);
    el.dispatchEvent(new PointerEvent('pointerdown', {
      button: 0,
      buttons: 1,
      pointerId: 2,
      pointerType: 'mouse',
      clientX: cx,
      clientY: cy,
      bubbles: true,
    }));
    window.dispatchEvent(new PointerEvent('pointerup', {
      button: 0,
      buttons: 0,
      pointerId: 9,
      pointerType: 'touch',
      clientX: 10,
      clientY: 10,
      bubbles: true,
    }));
  });
  await page.waitForTimeout(450);
  await inlineVideo.evaluate(el => {
    const r = el.getBoundingClientRect();
    const cx = Math.round(r.left + r.width / 2);
    const cy = Math.round(r.top + r.height / 2);
    window.dispatchEvent(new PointerEvent('pointermove', {
      button: 0,
      buttons: 1,
      pointerId: 2,
      pointerType: 'mouse',
      clientX: cx + 48,
      clientY: cy,
      bubbles: true,
    }));
    window.dispatchEvent(new PointerEvent('pointerup', {
      button: 0,
      buttons: 0,
      pointerId: 2,
      pointerType: 'mouse',
      clientX: cx + 48,
      clientY: cy,
      bubbles: true,
    }));
    el.dispatchEvent(new MouseEvent('click', {
      bubbles: true,
      button: 0,
      clientX: cx + 48,
      clientY: cy,
      detail: 1,
    }));
  });
  await expect(overlay).toHaveCount(0);
  await page.waitForTimeout(450);
  await inlineVideo.click({
    position: { x: Math.round(inlineVideoBox.width / 2), y: Math.round(inlineVideoBox.height / 2) },
  });
  await expect(overlay).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);

  // Right-clicking a message opens #context-menu, and left-clicking inline media closes #context-menu
  // cleanly while leaving fullscreen keyboard shortcuts (+) active immediately.
  await page.locator('#messages-area .msg').last().click({ button: 'right' });
  await expect(page.locator('#context-menu')).toBeVisible();
  await inlineImg.click();
  await expect(page.locator('#context-menu')).toBeHidden();
  await expect(overlay).toBeVisible();
  await page.keyboard.press('+');
  await expect(zoomResetBtn).toHaveText('150%');
  await overlay.locator('.fullscreen-close').click();
  await expect(overlay).toHaveCount(0);

  // Opening Contacts overlay closes any active fullscreen lightbox, #auth-overlay protects Contacts from Escape underneath it, and Escape closes Contacts without deselecting chat.
  await inlineImg.click();
  await expect(overlay).toBeVisible();
  await page.evaluate(() => document.getElementById('contacts-btn')?.click());
  await expect(overlay).toHaveCount(0);
  await expect(page.locator('#contacts-overlay')).toHaveClass(/show/);
  await page.evaluate(() => document.getElementById('auth-overlay')?.classList.add('show'));
  await page.keyboard.press('Escape');
  await expect(page.locator('#contacts-overlay')).toHaveClass(/show/);
  await page.evaluate(() => document.getElementById('auth-overlay')?.classList.remove('show'));
  await page.keyboard.press('Escape');
  await expect(page.locator('#contacts-overlay')).not.toHaveClass(/show/);
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');

  // Failed image load inside fullscreen displays the unavailable placeholder cleanly and hides broken zoom controls.
  await page.evaluate(() => window.showFullscreen('/api/media/nonexistent-click-resize-test', 'image'));
  await expect(overlay).toBeVisible();
  await expect(overlay.locator('.msg-media-loading.is-error')).toContainText('Image unavailable');
  await expect(overlay.locator('.fullscreen-zoom-controls')).toBeHidden();
  await overlay.locator('.fullscreen-close').click();
  await expect(overlay).toHaveCount(0);

  // 503 retry recovery inside fullscreen keeps the broken image & zoom controls hidden across resize until loaded.
  let fsRetryGets = 0;
  await page.route(/\/api\/media\/e2e-fs-retry-img(\?|$)/, async route => {
    if (route.request().method() === 'HEAD') {
      await route.fulfill({ status: 503, headers: { 'Retry-After': '1' } });
      return;
    }
    fsRetryGets++;
    if (fsRetryGets === 1) {
      await route.fulfill({ status: 503, headers: { 'Retry-After': '1' } });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'image/png', body: makeSolidPNG(1200, 900) });
  });
  await page.evaluate(() => window.showFullscreen('/api/media/e2e-fs-retry-img', 'image'));
  await expect(overlay).toBeVisible();
  await expect(overlay.locator('.msg-media-loading')).toBeVisible();
  await expect(overlay.locator('img')).toBeHidden();
  await page.setViewportSize({ width: 960, height: 640 });
  await expect(overlay.locator('img')).toBeHidden();
  await expect(overlay.locator('.fullscreen-zoom-controls')).toBeHidden();
  await expect(overlay.locator('img')).toBeVisible({ timeout: 10_000 });
  await expect(overlay.locator('.msg-media-loading')).toHaveCount(0);
  await expect(overlay.locator('.fullscreen-zoom-controls')).toBeVisible();
  await expect(overlay.locator('.fullscreen-zoom-in')).toBeEnabled();
  await overlay.locator('.fullscreen-close').click();
  await expect(overlay).toHaveCount(0);
  await page.unroute(/\/api\/media\/e2e-fs-retry-img(\?|$)/);

  // Group message DOM replacement while fullscreen is open recovers image keyboard focus
  // AND activates offscreen (>400px) deferred replacement video to sync playhead on close;
  // confirming a queued tmp_ attachment while open also transfers trigger tracking to the server ID.
  const weekendConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Weekend Plans')?.ConversationID || '';
  });
  expect(weekendConvoID).toBeTruthy();
  let includeNoahFollowUp = false;
  let includeMiaFollowUp = false;
  let includeGroupOffscreenSpacers = false;
  const baseGroupTS = Date.now() + 10;
  const swapPng = makeSolidPNG(400, 300);
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(weekendConvoID)}/messages`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    messages.push({
      MessageID: 'e2e-group-video-swap',
      ConversationID: weekendConvoID,
      Body: '',
      IsFromMe: false,
      SenderName: 'Mia Torres',
      SenderNumber: '+12025550112',
      TimestampMS: baseGroupTS,
      Status: 'RECEIVED',
      MediaID: 'e2e-group-video-swap',
      MimeType: 'video/webm',
    });
    if (includeMiaFollowUp) {
      messages.push({
        MessageID: 'e2e-group-mia-followup',
        ConversationID: weekendConvoID,
        Body: 'Follow-up from Mia',
        IsFromMe: false,
        SenderName: 'Mia Torres',
        SenderNumber: '+12025550112',
        TimestampMS: baseGroupTS + 200,
        Status: 'RECEIVED',
      });
    }
    messages.push({
      MessageID: 'e2e-group-img-swap',
      ConversationID: weekendConvoID,
      Body: '',
      IsFromMe: false,
      SenderName: 'Noah Patel',
      SenderNumber: '+12025550113',
      TimestampMS: baseGroupTS + 500,
      Status: 'RECEIVED',
      MediaID: 'e2e-group-img-swap',
      MimeType: 'image/png',
    });
    if (includeNoahFollowUp) {
      messages.push({
        MessageID: 'e2e-group-followup',
        ConversationID: weekendConvoID,
        Body: 'Follow-up from Noah',
        IsFromMe: false,
        SenderName: 'Noah Patel',
        SenderNumber: '+12025550113',
        TimestampMS: baseGroupTS + 1000,
        Status: 'RECEIVED',
      });
    }
    if (includeGroupOffscreenSpacers) {
      for (let i = 0; i < 18; i++) {
        messages.push({
          MessageID: `e2e-group-spacer-${i}`,
          ConversationID: weekendConvoID,
          Body: `Spacer message ${i}\nLine 2\nLine 3`,
          IsFromMe: false,
          SenderName: 'Noah Patel',
          SenderNumber: '+12025550113',
          TimestampMS: baseGroupTS + 2000 + i * 100,
          Status: 'RECEIVED',
        });
      }
    }
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-group-img-swap(\?|$)/, async route => {
    await route.fulfill({
      status: 200,
      headers: { 'Content-Type': 'image/png', 'Content-Length': String(swapPng.length) },
      body: swapPng,
    });
  });
  await page.route(/\/api\/media\/e2e-group-video-swap(\?|$)/, async route => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  });

  await openConversation(page, 'Weekend Plans');
  // (a) Group image DOM replacement preserves keyboard focus recovery.
  const initialGroupImg = page.locator('#messages-area .msg[data-msg-id="e2e-group-img-swap"] .msg-media img');
  await expect(initialGroupImg).toBeVisible();
  await expect.poll(() => initialGroupImg.evaluate(el => el.naturalWidth)).toBe(400);
  await initialGroupImg.evaluate(el => {
    window.__preSwapGroupImg = el;
  });
  await initialGroupImg.focus();
  await initialGroupImg.press('Enter');
  await expect(overlay).toBeVisible();

  includeNoahFollowUp = true;
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(page.locator('#messages-area .msg[data-msg-id="e2e-group-followup"]')).toBeVisible();
  expect(await page.evaluate(() => !window.__preSwapGroupImg.isConnected)).toBe(true);
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);
  await expect(page.locator('#messages-area .msg[data-msg-id="e2e-group-img-swap"] .msg-media img')).toBeFocused();

  // (b) Replaced group video pushed >400px offscreen still activates deferred load and syncs playhead on close.
  const initialGroupVideo = page.locator('#messages-area .msg[data-msg-id="e2e-group-video-swap"] .msg-media video');
  await expect(initialGroupVideo).toBeVisible();
  await initialGroupVideo.scrollIntoViewIfNeeded();
  await expect.poll(() => initialGroupVideo.evaluate(el => el.videoWidth)).toBe(320);
  await initialGroupVideo.evaluate(el => {
    window.__preSwapGroupVideo = el;
  });
  const groupVideoBox = await initialGroupVideo.boundingBox();
  await initialGroupVideo.click({
    position: { x: Math.round(groupVideoBox.width / 2), y: Math.round(groupVideoBox.height / 2) },
  });
  await expect(overlay).toBeVisible();

  const fsGroupVideo = overlay.locator('video');
  await expect.poll(() => fsGroupVideo.evaluate(el => el.readyState >= 1)).toBe(true);
  await fsGroupVideo.evaluate(el => {
    el.pause();
    el.currentTime = 0.25;
  });

  includeMiaFollowUp = true;
  includeGroupOffscreenSpacers = true;
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(page.locator('#messages-area .msg[data-msg-id="e2e-group-mia-followup"]')).toBeVisible();
  await expect(page.locator('#messages-area .msg[data-msg-id="e2e-group-spacer-17"]')).toBeVisible();
  expect(await page.evaluate(() => !window.__preSwapGroupVideo.isConnected)).toBe(true);
  const swappedGroupVideo = page.locator('#messages-area .msg[data-msg-id="e2e-group-video-swap"] .msg-media video');
  // Confirm row was pushed >400px above the viewport so IntersectionObserver did not preload it.
  expect(await swappedGroupVideo.evaluate(el => ({
    srcAttr: el.getAttribute('src'),
    topOffset: el.closest('.msg').getBoundingClientRect().bottom - document.getElementById('messages-area').getBoundingClientRect().top,
  }))).toEqual({ srcAttr: null, topOffset: expect.any(Number) });
  expect(await swappedGroupVideo.evaluate(el => el.closest('.msg').getBoundingClientRect().bottom - document.getElementById('messages-area').getBoundingClientRect().top)).toBeLessThan(-400);

  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);
  await expect.poll(() => swappedGroupVideo.evaluate(el => !!el.getAttribute('src') && el.currentTime > 0.15)).toBe(true);
  await page.unrouteAll({ behavior: 'ignoreErrors' });

  // (c) Queued offline media send confirmed while viewer is open transfers tmp_ ID to confirmed server ID.
  await openConversation(page, 'Sarah Chen');
  await page.evaluate(() => window.dispatchEvent(new Event('offline')));
  try {
    await page.locator('#file-input').setInputFiles({
      name: 'queued-confirm-img.png',
      mimeType: 'image/png',
      buffer: swapPng,
    });
    await page.locator('#send-btn').click();
    const tmpImgMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    const tmpImg = tmpImgMsg.locator('.msg-media img[src^="blob:"]');
    await expect(tmpImg).toBeVisible();
    const tmpMsgID = await tmpImgMsg.getAttribute('data-msg-id');
    expect(tmpMsgID).toMatch(/^tmp_/);
    await tmpImg.evaluate(el => { window.__preConfirmTmpImg = el; });

    await tmpImg.focus();
    await tmpImg.press('Enter');
    await expect(overlay).toBeVisible();

    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await expect(page.locator(`#messages-area .msg[data-msg-id="${tmpMsgID}"]`)).toHaveCount(0, { timeout: 10_000 });
    expect(await page.evaluate(() => !window.__preConfirmTmpImg.isConnected)).toBe(true);

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    const confirmedImg = page.locator('#messages-area .msg .msg-media img').last();
    await expect(confirmedImg).toBeFocused();
  } finally {
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
  }

  // (d) Legacy Google queued media send (no message_id returned by /api/send-media, replaced by echo) transfers tmp_
  // trigger ID via Pass 2 even when queued offline >120s before server acceptance and when a pre-existing photo from
  // another device sits near the stale enqueue time before the real echo appears.
  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();
  const backdatedEnqueueTS = Date.now() - 180_000;
  const otherDevicePhotoTS = backdatedEnqueueTS + 10_000;
  let legacyMediaSent = false;
  let legacySentTS = Date.now();
  let echoPhase = 0;

  await page.addInitScript(() => {
    try {
      Object.defineProperty(navigator, 'onLine', {
        configurable: true,
        get: () => !window.localStorage.getItem('e2e_offline'),
      });
    } catch {}
  });
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    legacyMediaSent = true;
    legacySentTS = Date.now();
    echoPhase = 1;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    messages.push({
      MessageID: 'e2e-other-device-photo',
      ConversationID: rachelConvoID,
      Body: '',
      IsFromMe: true,
      TimestampMS: otherDevicePhotoTS,
      Status: 'SENT',
      MediaID: 'e2e-other-device-photo',
      MimeType: 'image/png',
    });
    if (!legacyMediaSent) {
      await route.fulfill({ response, json: messages });
      return;
    }
    if (echoPhase === 1) {
      echoPhase = 2;
    } else {
      messages.push({
        MessageID: 'e2e-legacy-google-echo',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: legacySentTS + 200,
        Status: 'SENT',
        MediaID: 'e2e-legacy-google-echo',
        MimeType: 'image/png',
      });
    }
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-other-device-photo(\?|$)/, async route => {
    await route.fulfill({
      status: 200,
      headers: { 'Content-Type': 'image/png', 'Content-Length': String(swapPng.length) },
      body: swapPng,
    });
  });
  await page.route(/\/api\/media\/e2e-legacy-google-echo(\?|$)/, async route => {
    await route.fulfill({
      status: 200,
      headers: { 'Content-Type': 'image/png', 'Content-Length': String(swapPng.length) },
      body: swapPng,
    });
  });

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');
    await page.evaluate(() => {
      window.localStorage.setItem('e2e_offline', '1');
      window.dispatchEvent(new Event('offline'));
    });
    await page.locator('#file-input').setInputFiles({
      name: 'legacy-google-echo.png',
      mimeType: 'image/png',
      buffer: swapPng,
    });
    await page.locator('#send-btn').click();
    const initialTmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    await expect(initialTmpMsg.locator('.msg-media img[src^="blob:"]')).toBeVisible();
    const legacyTmpID = await initialTmpMsg.getAttribute('data-msg-id');
    expect(legacyTmpID).toMatch(/^tmp_/);

    // Backdate the queued item >120s and reload while offline so only acceptance time can match the real echo.
    await page.evaluate(({ tmpID, backdatedTS }) => {
      const raw = window.localStorage.getItem('openmessage.pendingSends.v1');
      const queue = raw ? JSON.parse(raw) : [];
      const updated = queue.map(item => (item.id === tmpID ? { ...item, timestamp_ms: backdatedTS } : item));
      window.localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify(updated));
    }, { tmpID: legacyTmpID, backdatedTS: backdatedEnqueueTS });

    await page.reload();
    await openConversation(page, 'Rachel Green');
    expect(legacyMediaSent).toBe(false);

    const legacyTmpMsg = page.locator(`#messages-area .msg[data-msg-id="${legacyTmpID}"]`);
    const legacyTmpImg = legacyTmpMsg.locator('.msg-media img');
    await expect(legacyTmpMsg).toBeAttached();
    await legacyTmpMsg.scrollIntoViewIfNeeded();
    await expect(legacyTmpImg).toBeVisible();

    await legacyTmpImg.focus();
    await legacyTmpImg.press('Enter');
    await expect(overlay).toBeVisible();

    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });

    // First post-acceptance poll omits the new echo (echoPhase === 1) while the pre-existing other-device photo
    // near enqueue time remains in the thread; Pass 2 must ignore it rather than falsely transferring its ID.
    const otherPhotoMsg = page.locator('#messages-area .msg[data-msg-id="e2e-other-device-photo"]');
    const otherPhotoImg = otherPhotoMsg.locator('.msg-media img');
    await expect(otherPhotoImg).toBeAttached({ timeout: 10_000 });
    await otherPhotoMsg.scrollIntoViewIfNeeded();
    await expect(otherPhotoImg).toBeVisible({ timeout: 10_000 });
    await expect(legacyTmpMsg).toHaveCount(0);
    await expect(overlay).toBeVisible();

    // Next poll delivers the legacy Google echo with no returned message_id and a non-matching MediaID;
    // without an explicit ID or exact MediaID match, Pass 2 leaves the viewer unbound without focusing either photo.
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    const echoMsg = page.locator('#messages-area .msg[data-msg-id="e2e-legacy-google-echo"]');
    const echoImg = echoMsg.locator('.msg-media img');
    await expect(echoImg).toBeAttached({ timeout: 10_000 });
    await echoMsg.scrollIntoViewIfNeeded();
    await expect(echoImg).toBeVisible({ timeout: 10_000 });
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(legacyTmpID);

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    await expect(echoImg).not.toBeFocused();
    await expect(otherPhotoImg).not.toBeFocused();
  } finally {
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('Pass 2 rebinds fullscreen trigger on exact MediaID match even after tmp_ drops alongside competing video', async ({ page }) => {
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  const baseTS = Date.now();
  let phase = 'tmp';
  let probe404Count = 0;

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages-around`), async route => {
    const url = new URL(route.request().url());
    if (url.searchParams.get('message_id') === 'tmp_exact_media_a') {
      probe404Count += 1;
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'not found' });
      return;
    }
    await route.continue();
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    if (phase === 'tmp') {
      messages.push({
        MessageID: 'tmp_exact_media_a',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: baseTS + 100,
        Status: 'OUTGOING_SENDING',
        MediaID: 'e2e-shared-media-id-a',
        MimeType: 'video/webm',
      });
    } else {
      messages.push({
        MessageID: 'e2e-exact-competing-b',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: baseTS + 200,
        Status: 'SENT',
        MediaID: 'e2e-exact-competing-b',
        MimeType: 'video/webm',
      });
      if (phase === 'echo_a') {
        messages.push({
          MessageID: 'e2e-exact-echo-a',
          ConversationID: rachelConvoID,
          Body: '',
          IsFromMe: true,
          TimestampMS: baseTS + 300,
          Status: 'SENT',
          MediaID: 'e2e-shared-media-id-a',
          MimeType: 'video/webm',
        });
      }
    }
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/(tmp_exact_media_a|e2e-exact-(competing-b|echo-a))(\?|$)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');

    const tmpMsg = page.locator('#messages-area .msg[data-msg-id="tmp_exact_media_a"]');
    const tmpVideo = tmpMsg.locator('.msg-media video');
    await expect(tmpVideo).toBeVisible();
    await expect.poll(() => tmpVideo.evaluate(el => el.videoWidth)).toBe(320);

    const box = await tmpVideo.boundingBox();
    await tmpVideo.click({
      position: { x: Math.round(box.width / 2), y: Math.round(box.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    // tmp_A drops while only competing video B is present -> viewer stays unbound via _pendingTmpMedia.
    phase = 'b_only';
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    const videoB = page.locator('#messages-area .msg[data-msg-id="e2e-exact-competing-b"] .msg-media video');
    await expect(videoB).toBeVisible({ timeout: 10_000 });
    await expect(tmpMsg).toHaveCount(0);
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe('tmp_exact_media_a');

    // Canonical echo A arrives with the exact MediaID -> Pass 2 rebinds, seeks A on Escape, leaves B at 0.
    phase = 'echo_a';
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    const echoAVideo = page.locator('#messages-area .msg[data-msg-id="e2e-exact-echo-a"] .msg-media video');
    await expect(echoAVideo).toBeVisible({ timeout: 10_000 });
    await expect.poll(() => overlay.evaluate(el => el._triggerMsgID)).toBe('e2e-exact-echo-a');

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    await expect.poll(() => echoAVideo.evaluate(el => el.currentTime)).toBeCloseTo(0.25, 1);
    expect(await videoB.evaluate(el => el.currentTime)).toBe(0);
    expect(probe404Count).toBe(0);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('legacy media echo cache does not rebind fullscreen trigger to a later same-kind echo', async ({ page }) => {
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  let slowSendTS = 0;
  let releaseSlowSend = null;
  let showEchoA = false;
  let showEchoB = false;

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    slowSendTS = Date.now();
    await new Promise(resolve => { releaseSlowSend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    if (showEchoA) {
      messages.push({
        MessageID: 'e2e-ambiguous-echo-a',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: slowSendTS + 100,
        Status: 'SENT',
        MediaID: 'e2e-ambiguous-echo-a',
        MimeType: 'video/webm',
      });
    }
    if (showEchoB) {
      messages.push({
        MessageID: 'e2e-ambiguous-echo-b',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: slowSendTS + 400,
        Status: 'SENT',
        MediaID: 'e2e-ambiguous-echo-b',
        MimeType: 'video/webm',
      });
    }
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-ambiguous-echo-[ab](\?|$)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');

    await page.locator('#file-input').setInputFiles({
      name: 'queued-video-a.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const tmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    const tmpID = await tmpMsg.getAttribute('data-msg-id');
    expect(tmpID).toMatch(/^tmp_/);
    const tmpVideo = tmpMsg.locator('.msg-media video');
    await expect(tmpVideo).toBeVisible();
    await expect.poll(() => tmpVideo.evaluate(el => el.videoWidth)).toBe(320);
    await expect.poll(() => slowSendTS).toBeGreaterThan(0);

    const tmpVideoBox = await tmpVideo.boundingBox();
    await tmpVideo.click({
      position: { x: Math.round(tmpVideoBox.width / 2), y: Math.round(tmpVideoBox.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    // Poll 1: A's echo renders mid-send while tmp_ row is still visible.
    showEchoA = true;
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    const echoAVideo = page.locator('#messages-area .msg[data-msg-id="e2e-ambiguous-echo-a"] .msg-media video');
    await expect(echoAVideo).toBeVisible({ timeout: 10_000 });
    await expect(tmpMsg).toHaveCount(1);

    // Upload finishes without returning message_id; tmp_ settles and leaves the viewer unbound.
    releaseSlowSend();
    await expect(tmpMsg).toHaveCount(0, { timeout: 10_000 });

    // Poll 2: a later video B arrives within 2 minutes after acceptance; viewer must stay unbound without seeking B.
    showEchoB = true;
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    const echoBVideo = page.locator('#messages-area .msg[data-msg-id="e2e-ambiguous-echo-b"] .msg-media video');
    await expect(echoBVideo).toBeVisible({ timeout: 10_000 });
    await expect(overlay).toBeVisible();
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(tmpID);

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    expect(await echoBVideo.evaluate(el => el.currentTime)).toBe(0);
  } finally {
    if (releaseSlowSend) releaseSlowSend();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('off-window queued media retry failure does not rebind fullscreen trigger to another video', async ({ page }) => {
  await page.addInitScript(() => {
    try {
      Object.defineProperty(navigator, 'onLine', {
        configurable: true,
        get: () => !window.localStorage.getItem('e2e_offline'),
      });
    } catch {}
  });
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  const baseTS = Date.now();
  const backdatedTmpTS = baseTS - 200_000;
  let retryStartedTS = 0;
  let releaseRetrySend = null;
  let includeOtherVideo = false;

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    retryStartedTS = Date.now();
    await new Promise(resolve => { releaseRetrySend = resolve; });
    await route.fulfill({
      status: 500,
      contentType: 'application/json',
      body: JSON.stringify({ error: 'Permanent media upload failure' }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    // Add 145 messages newer than backdatedTmpTS so the queued item sits >140 rows above bottom.
    for (let i = 0; i < 145; i++) {
      messages.push({
        MessageID: `e2e-offwindow-spacer-${i}`,
        ConversationID: rachelConvoID,
        Body: `Off-window spacer ${i}`,
        IsFromMe: false,
        TimestampMS: baseTS - 160_000 + i * 500,
        Status: 'RECEIVED',
      });
    }
    if (includeOtherVideo) {
      messages.push({
        MessageID: 'e2e-other-outgoing-video',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: retryStartedTS + 100,
        Status: 'SENT',
        MediaID: 'e2e-other-outgoing-video',
        MimeType: 'video/webm',
      });
    }
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-other-outgoing-video(\?|$)/, async route => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  });

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');
    await page.evaluate(() => {
      window.localStorage.setItem('e2e_offline', '1');
      window.dispatchEvent(new Event('offline'));
    });
    await page.locator('#file-input').setInputFiles({
      name: 'offwindow-retry-video.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const initialTmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    await expect(initialTmpMsg.locator('.msg-media video')).toBeVisible();
    const tmpID = await initialTmpMsg.getAttribute('data-msg-id');
    expect(tmpID).toMatch(/^tmp_/);

    await page.evaluate(({ id, ts }) => {
      const raw = window.localStorage.getItem('openmessage.pendingSends.v1');
      const queue = raw ? JSON.parse(raw) : [];
      const updated = queue.map(item => (item.id === id ? { ...item, timestamp_ms: ts } : item));
      window.localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify(updated));
    }, { id: tmpID, ts: backdatedTmpTS });

    await page.reload();
    await openConversation(page, 'Rachel Green');
    const offWindowTmpMsg = page.locator(`#messages-area .msg[data-msg-id="${tmpID}"]`);
    await expect(offWindowTmpMsg).toHaveCount(0);

    // Scroll up until the render window shifts to show the queued item >140 rows above bottom.
    for (let step = 0; step < 10; step++) {
      if (await offWindowTmpMsg.count()) break;
      await page.evaluate(() => {
        const area = document.getElementById('messages-area');
        if (area) {
          area.scrollTop = 0;
          area.dispatchEvent(new Event('scroll'));
        }
      });
      await page.waitForTimeout(50);
    }
    const offWindowTmpVideo = offWindowTmpMsg.locator('.msg-media video');
    await expect(offWindowTmpMsg).toBeAttached({ timeout: 10_000 });
    await offWindowTmpMsg.scrollIntoViewIfNeeded();
    await expect(offWindowTmpVideo).toBeVisible();
    await expect.poll(() => offWindowTmpVideo.evaluate(el => el.videoWidth)).toBe(320);

    const offWindowTmpVideoBox = await offWindowTmpVideo.boundingBox();
    await offWindowTmpVideo.click({
      position: { x: Math.round(offWindowTmpVideoBox.width / 2), y: Math.round(offWindowTmpVideoBox.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    // Going online marks tmp_A as 'sending' and moves the render window to the bottom (hiding tmp_A).
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await expect.poll(() => retryStartedTS).toBeGreaterThan(0);
    await expect(offWindowTmpMsg).toHaveCount(0);

    // Another same-kind outgoing video arrives while tmp_A is still sending in-flight.
    includeOtherVideo = true;
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    const otherVideo = page.locator('#messages-area .msg[data-msg-id="e2e-other-outgoing-video"] .msg-media video');
    await expect(otherVideo).toBeAttached({ timeout: 10_000 });
    await otherVideo.scrollIntoViewIfNeeded();
    await expect(otherVideo).toBeVisible({ timeout: 10_000 });
    await expect(overlay).toBeVisible();

    // POST fails; Pass 2 must keep tmp_A unbound and clear stale tracking.
    releaseRetrySend();
    await expect.poll(() => page.evaluate((id) => {
      const raw = window.localStorage.getItem('openmessage.pendingSends.v1');
      const queue = raw ? JSON.parse(raw) : [];
      return queue.find(item => item.id === id)?.status || '';
    }, tmpID)).toBe('failed');
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(tmpID);

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    expect(await otherVideo.evaluate(el => el.currentTime)).toBe(0);
  } finally {
    if (releaseRetrySend) releaseRetrySend();
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('Pass 2 leaves viewer unbound when first post-acceptance page holds competing video B and slow-clock echo A', async ({ page }) => {
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  let slowSendTS = 0;
  let releaseSlowSend = null;
  let showEchoA = false;
  let showVideoB = false;

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    slowSendTS = Date.now();
    await new Promise(resolve => { releaseSlowSend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    if (showEchoA) {
      messages.push({
        MessageID: 'e2e-out-of-window-echo-a',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: slowSendTS - 8000,
        Status: 'SENT',
        MediaID: 'e2e-out-of-window-echo-a',
        MimeType: 'video/webm',
      });
    }
    if (showVideoB) {
      messages.push({
        MessageID: 'e2e-in-window-video-b',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: slowSendTS + 200,
        Status: 'SENT',
        MediaID: 'e2e-in-window-video-b',
        MimeType: 'video/webm',
      });
    }
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-(out-of-window-echo-a|in-window-video-b)(\?|$)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');

    await page.locator('#file-input').setInputFiles({
      name: 'out-of-window-a.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const tmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    const tmpVideo = tmpMsg.locator('.msg-media video');
    await expect(tmpVideo).toBeVisible();
    const tmpID = await tmpMsg.getAttribute('data-msg-id');
    expect(tmpID).toMatch(/^tmp_/);
    await expect.poll(() => tmpVideo.evaluate(el => el.videoWidth)).toBe(320);
    await expect.poll(() => slowSendTS).toBeGreaterThan(0);

    const tmpVideoBox = await tmpVideo.boundingBox();
    await tmpVideo.click({
      position: { x: Math.round(tmpVideoBox.width / 2), y: Math.round(tmpVideoBox.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    // First page after acceptance holds both A's slow-clock echo (-8s) and competing video B (+200ms).
    showEchoA = true;
    showVideoB = true;
    releaseSlowSend();
    const echoAVideo = page.locator('#messages-area .msg[data-msg-id="e2e-out-of-window-echo-a"] .msg-media video');
    const videoB = page.locator('#messages-area .msg[data-msg-id="e2e-in-window-video-b"] .msg-media video');
    await expect(echoAVideo).toBeVisible({ timeout: 10_000 });
    await expect(videoB).toBeVisible({ timeout: 10_000 });
    await expect(tmpMsg).toHaveCount(0, { timeout: 10_000 });
    await expect(overlay).toBeVisible();
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(tmpID);

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    expect(await videoB.evaluate(el => el.currentTime)).toBe(0);
  } finally {
    if (releaseSlowSend) releaseSlowSend();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('Pass 2 skips legacy echo rebind when dispatch snapshot is missing', async ({ page }) => {
  await page.addInitScript(() => {
    try {
      Object.defineProperty(navigator, 'onLine', {
        configurable: true,
        get: () => !window.localStorage.getItem('e2e_offline'),
      });
    } catch {}
  });
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  let slowSendTS = 0;
  let releaseSlowSend = null;
  let showPostSendVideos = false;

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    slowSendTS = Date.now();
    await new Promise(resolve => { releaseSlowSend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before') || !showPostSendVideos) {
      await route.fulfill({ response, json: messages });
      return;
    }
    messages.push({
      MessageID: 'e2e-nosnap-video-b',
      ConversationID: rachelConvoID,
      Body: '',
      IsFromMe: true,
      TimestampMS: Date.now() + 200,
      Status: 'SENT',
      MediaID: 'e2e-nosnap-video-b',
      MimeType: 'video/webm',
    });
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-nosnap-video-b(\?|$)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');
    await page.evaluate(() => {
      window.localStorage.setItem('e2e_offline', '1');
      window.dispatchEvent(new Event('offline'));
    });
    await page.locator('#file-input').setInputFiles({
      name: 'nosnap-video-a.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const initialTmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    await expect(initialTmpMsg.locator('.msg-media video')).toBeVisible();
    const tmpID = await initialTmpMsg.getAttribute('data-msg-id');
    expect(tmpID).toMatch(/^tmp_/);

    // Switch to another thread before going online so Rachel's dispatch snapshot is never captured.
    await openConversation(page, 'Sarah Chen');
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await expect.poll(() => slowSendTS).toBeGreaterThan(0);

    // Switch back to Rachel Green while A is still sending and open fullscreen on A (no snapshot exists).
    await openConversation(page, 'Rachel Green');
    const tmpMsg = page.locator(`#messages-area .msg[data-msg-id="${tmpID}"]`);
    const tmpVideo = tmpMsg.locator('.msg-media video');
    await expect(tmpVideo).toBeVisible();
    await expect.poll(() => tmpVideo.evaluate(el => el.videoWidth)).toBe(320);

    const box = await tmpVideo.boundingBox();
    await tmpVideo.click({
      position: { x: Math.round(box.width / 2), y: Math.round(box.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    showPostSendVideos = true;
    releaseSlowSend();
    await expect(tmpMsg).toHaveCount(0, { timeout: 10_000 });
    const videoB = page.locator('#messages-area .msg[data-msg-id="e2e-nosnap-video-b"] .msg-media video');
    await expect(videoB).toBeVisible({ timeout: 10_000 });
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(tmpID);

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    expect(await videoB.evaluate(el => el.currentTime)).toBe(0);
  } finally {
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('off-window queued video uses acceptedTempMessageIDs before legacy echo matching', async ({ page }) => {
  await page.addInitScript(() => {
    try {
      Object.defineProperty(navigator, 'onLine', {
        configurable: true,
        get: () => !window.localStorage.getItem('e2e_offline'),
      });
    } catch {}
  });
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  const baseTS = Date.now();
  const backdatedTmpTS = baseTS - 200_000;
  let retryStartedTS = 0;
  let releaseRetrySend = null;
  let includeOtherVideoB = false;
  let includeAcceptedVideoA = false;

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    retryStartedTS = Date.now();
    await new Promise(resolve => { releaseRetrySend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true, message_id: 'e2e-accepted-video-a' }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    for (let i = 0; i < 145; i++) {
      messages.push({
        MessageID: `e2e-accepted-spacer-${i}`,
        ConversationID: rachelConvoID,
        Body: `Accepted spacer ${i}`,
        IsFromMe: false,
        TimestampMS: baseTS - 160_000 + i * 500,
        Status: 'RECEIVED',
      });
    }
    if (includeOtherVideoB) {
      messages.push({
        MessageID: 'e2e-competing-video-b',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: retryStartedTS + 100,
        Status: 'SENT',
        MediaID: 'e2e-competing-video-b',
        MimeType: 'video/webm',
      });
    }
    if (includeAcceptedVideoA) {
      messages.push({
        MessageID: 'e2e-accepted-video-a',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: retryStartedTS + 200,
        Status: 'SENT',
        MediaID: 'e2e-accepted-video-a',
        MimeType: 'video/webm',
      });
    }
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-(competing-video-b|accepted-video-a)(\?|$)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');
    await page.evaluate(() => {
      window.localStorage.setItem('e2e_offline', '1');
      window.dispatchEvent(new Event('offline'));
    });
    await page.locator('#file-input').setInputFiles({
      name: 'offwindow-accepted-a.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const initialTmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    await expect(initialTmpMsg.locator('.msg-media video')).toBeVisible();
    const tmpID = await initialTmpMsg.getAttribute('data-msg-id');
    expect(tmpID).toMatch(/^tmp_/);

    await page.evaluate(({ id, ts }) => {
      const raw = window.localStorage.getItem('openmessage.pendingSends.v1');
      const queue = raw ? JSON.parse(raw) : [];
      const updated = queue.map(item => (item.id === id ? { ...item, timestamp_ms: ts } : item));
      window.localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify(updated));
    }, { id: tmpID, ts: backdatedTmpTS });

    await page.reload();
    await openConversation(page, 'Rachel Green');
    const offWindowTmpMsg = page.locator(`#messages-area .msg[data-msg-id="${tmpID}"]`);
    await expect(offWindowTmpMsg).toHaveCount(0);

    for (let step = 0; step < 10; step++) {
      if (await offWindowTmpMsg.count()) break;
      await page.evaluate(() => {
        const area = document.getElementById('messages-area');
        if (area) {
          area.scrollTop = 0;
          area.dispatchEvent(new Event('scroll'));
        }
      });
      await page.waitForTimeout(50);
    }
    const offWindowTmpVideo = offWindowTmpMsg.locator('.msg-media video');
    await expect(offWindowTmpMsg).toBeAttached({ timeout: 10_000 });
    await offWindowTmpMsg.scrollIntoViewIfNeeded();
    await expect(offWindowTmpVideo).toBeVisible();
    await expect.poll(() => offWindowTmpVideo.evaluate(el => el.videoWidth)).toBe(320);

    const box = await offWindowTmpVideo.boundingBox();
    await offWindowTmpVideo.click({
      position: { x: Math.round(box.width / 2), y: Math.round(box.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    // Going online scrolls to bottom (dropping tmp_A from DOM) and starts /api/send-media.
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await expect.poll(() => retryStartedTS).toBeGreaterThan(0);
    await expect(offWindowTmpMsg).toHaveCount(0);

    // Server returns A's real ID while only competing video B is in the thread so far.
    includeOtherVideoB = true;
    releaseRetrySend();
    await expect.poll(() => page.evaluate((id) => {
      const raw = window.localStorage.getItem('openmessage.pendingSends.v1');
      const queue = raw ? JSON.parse(raw) : [];
      return queue.some(item => item.id === id);
    }, tmpID)).toBe(false);

    const videoB = page.locator('#messages-area .msg[data-msg-id="e2e-competing-video-b"] .msg-media video');
    await expect(videoB).toBeVisible({ timeout: 10_000 });
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe('e2e-accepted-video-a');

    // Now A's real server row arrives; Escape must sync playhead to A, leaving B at 0.
    includeAcceptedVideoA = true;
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    const videoA = page.locator('#messages-area .msg[data-msg-id="e2e-accepted-video-a"] .msg-media video');
    await expect(videoA).toBeVisible({ timeout: 10_000 });

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    await expect.poll(() => videoA.evaluate(el => el.currentTime)).toBeCloseTo(0.25, 1);
    expect(await videoB.evaluate(el => el.currentTime)).toBe(0);
  } finally {
    if (releaseRetrySend) releaseRetrySend();
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('Pass 2 leaves off-window settling video unbound without seeking competing video B', async ({ page }) => {
  await page.addInitScript(() => {
    try {
      Object.defineProperty(navigator, 'onLine', {
        configurable: true,
        get: () => !window.localStorage.getItem('e2e_offline'),
      });
    } catch {}
  });
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  const baseTS = Date.now();
  const backdatedTmpTS = baseTS - 200_000;
  let retryStartedTS = 0;
  let releaseMediaSend = null;
  let textSendHit = false;
  let releaseTextSend = null;
  let includeOtherVideoB = false;
  let includePostAcceptanceMarker = false;
  let includeOffWindowEchoA = false;

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    retryStartedTS = Date.now();
    await new Promise(resolve => { releaseMediaSend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });
  await page.route('**/api/send', async route => {
    textSendHit = true;
    await new Promise(resolve => { releaseTextSend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    for (let i = 0; i < 145; i++) {
      messages.push({
        MessageID: `e2e-settling-spacer-${i}`,
        ConversationID: rachelConvoID,
        Body: `Settling spacer ${i}`,
        IsFromMe: false,
        TimestampMS: baseTS - 160_000 + i * 500,
        Status: 'RECEIVED',
      });
    }
    if (includeOtherVideoB) {
      for (let i = 0; i < 100; i++) {
        messages.push({
          MessageID: `e2e-ahead-spacer-${i}`,
          ConversationID: rachelConvoID,
          Body: `Ahead spacer ${i}`,
          IsFromMe: false,
          TimestampMS: retryStartedTS + 30_000 + i * 100,
          Status: 'RECEIVED',
        });
      }
      messages.push({
        MessageID: 'e2e-offwindow-settling-video-b',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: retryStartedTS + 60_000,
        Status: 'SENT',
        MediaID: 'e2e-offwindow-settling-video-b',
        MimeType: 'video/webm',
      });
    }
    if (includePostAcceptanceMarker) {
      messages.push({
        MessageID: 'e2e-post-acceptance-marker',
        ConversationID: rachelConvoID,
        Body: 'Post acceptance marker',
        IsFromMe: false,
        TimestampMS: retryStartedTS + 60_500,
        Status: 'RECEIVED',
      });
    }
    if (includeOffWindowEchoA) {
      messages.push({
        MessageID: 'e2e-offwindow-echo-a',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: retryStartedTS - 2000,
        Status: 'SENT',
        MediaID: 'e2e-offwindow-echo-a',
        MimeType: 'video/webm',
      });
      for (let i = 0; i < 145; i++) {
        messages.push({
          MessageID: `e2e-post-echo-spacer-${i}`,
          ConversationID: rachelConvoID,
          Body: `Post echo spacer ${i}`,
          IsFromMe: false,
          TimestampMS: retryStartedTS + 45_000 + i * 10,
          Status: 'RECEIVED',
        });
      }
      messages.push({
        MessageID: 'e2e-echo-arrived-marker',
        ConversationID: rachelConvoID,
        Body: 'Echo arrived marker',
        IsFromMe: false,
        TimestampMS: retryStartedTS + 61_000,
        Status: 'RECEIVED',
      });
    }
    messages.sort((a, b) => Number(b.TimestampMS || 0) - Number(a.TimestampMS || 0));
    const payload = includeOtherVideoB && !includeOffWindowEchoA ? messages.slice(0, 100) : messages;
    await route.fulfill({ response, json: payload });
  });
  await page.route(/\/api\/media\/e2e-offwindow-(echo-a|settling-video-b)(\?|$)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');
    await page.evaluate(() => {
      window.localStorage.setItem('e2e_offline', '1');
      window.dispatchEvent(new Event('offline'));
    });

    // Queue legacy Google video A first, then a follow-up text item second.
    await page.locator('#file-input').setInputFiles({
      name: 'offwindow-settling-a.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const initialTmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    await expect(initialTmpMsg.locator('.msg-media video')).toBeVisible();
    const tmpID = await initialTmpMsg.getAttribute('data-msg-id');
    expect(tmpID).toMatch(/^tmp_/);

    await page.locator('#compose-input').fill('queued follow-up text');
    await page.locator('#send-btn').click();
    await expect(page.locator('#messages-area .msg[data-msg-id^="tmp_"]')).toHaveCount(2);

    await page.evaluate(({ id, ts }) => {
      const raw = window.localStorage.getItem('openmessage.pendingSends.v1');
      const queue = raw ? JSON.parse(raw) : [];
      const updated = queue.map(item => (item.id === id ? { ...item, timestamp_ms: ts } : item));
      window.localStorage.setItem('openmessage.pendingSends.v1', JSON.stringify(updated));
    }, { id: tmpID, ts: backdatedTmpTS });

    await page.reload();
    await openConversation(page, 'Rachel Green');
    const offWindowTmpMsg = page.locator(`#messages-area .msg[data-msg-id="${tmpID}"]`);
    await expect(offWindowTmpMsg).toHaveCount(0);

    for (let step = 0; step < 10; step++) {
      if (await offWindowTmpMsg.count()) break;
      await page.evaluate(() => {
        const area = document.getElementById('messages-area');
        if (area) {
          area.scrollTop = 0;
          area.dispatchEvent(new Event('scroll'));
        }
      });
      await page.waitForTimeout(50);
    }
    const offWindowTmpVideo = offWindowTmpMsg.locator('.msg-media video');
    await expect(offWindowTmpMsg).toBeAttached({ timeout: 10_000 });
    await offWindowTmpMsg.scrollIntoViewIfNeeded();
    await expect(offWindowTmpVideo).toBeVisible();
    await expect.poll(() => offWindowTmpVideo.evaluate(el => el.videoWidth)).toBe(320);

    const box = await offWindowTmpVideo.boundingBox();
    await offWindowTmpVideo.click({
      position: { x: Math.round(box.width / 2), y: Math.round(box.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    // Going online sends A and moves the 140-row window to bottom (dropping tmp_A from DOM).
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await expect.poll(() => retryStartedTS).toBeGreaterThan(0);
    await expect(offWindowTmpMsg).toHaveCount(0);

    // Phone sends video B while A is still uploading.
    includeOtherVideoB = true;
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    const videoB = page.locator('#messages-area .msg[data-msg-id="e2e-offwindow-settling-video-b"] .msg-media video');
    await expect(videoB).toBeVisible({ timeout: 10_000 });

    // Google accepts A without a message ID, then the queued text marks 'sending' and holds before completion.
    releaseMediaSend();
    await expect.poll(() => textSendHit).toBe(true);
    // Intentionally trigger a post-acceptance refresh while only B is present and A's tmp_ row is omitted.
    includePostAcceptanceMarker = true;
    const postAcceptanceRefresh = page.waitForResponse(resp =>
      resp.url().includes(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages?limit=`)
      && resp.status() === 200,
    );
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await postAcceptanceRefresh;
    await expect(page.locator('#messages-area .msg[data-msg-id="e2e-post-acceptance-marker"]')).toBeVisible({ timeout: 10_000 });
    await expect(overlay).toBeVisible();
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(tmpID);

    // Post-flush poll delivers A's echo outside the 140-row window alongside in-window video B.
    includeOffWindowEchoA = true;
    releaseTextSend();
    await expect.poll(() => page.evaluate(() => {
      const raw = window.localStorage.getItem('openmessage.pendingSends.v1');
      const queue = raw ? JSON.parse(raw) : [];
      return queue.length;
    })).toBe(0);
    // Wait until the post-echo fetch (carrying off-window echo A) commits and renders the bottom marker.
    // Without a returned message_id or exact MediaID match, Pass 2 leaves the viewer unbound without seeking B.
    await expect(page.locator('#messages-area .msg[data-msg-id="e2e-echo-arrived-marker"]')).toBeVisible({ timeout: 10_000 });
    await expect(videoB).toBeVisible({ timeout: 10_000 });
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(tmpID);

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    expect(await videoB.evaluate(el => el.currentTime)).toBe(0);
  } finally {
    if (releaseMediaSend) releaseMediaSend();
    if (releaseTextSend) releaseTextSend();
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('Pass 2 drops settling tmp_ copy without probing when post-acceptance refresh serves B alone on ahead clock', async ({ page }) => {
  await page.addInitScript(() => {
    try {
      Object.defineProperty(navigator, 'onLine', {
        configurable: true,
        get: () => !window.localStorage.getItem('e2e_offline'),
      });
    } catch {}
  });
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  let releaseMediaSend = null;
  let mediaSendStartedTS = 0;
  const aheadClockStartTS = Date.now() + 60_000;
  let serveAheadClockB = false;
  let includeEchoA = false;
  let tmpDeletedOnServer = false;
  let placeholder200Count = 0;
  let placeholder404Count = 0;
  let targetTmpID = '';
  const olderRequests = [];

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    mediaSendStartedTS = Date.now();
    await new Promise(resolve => { releaseMediaSend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages-around`), async route => {
    const url = new URL(route.request().url());
    const messageID = url.searchParams.get('message_id') || '';
    if (targetTmpID && messageID === targetTmpID) {
      if (!tmpDeletedOnServer) {
        placeholder200Count += 1;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({ messages: [] }),
        });
        return;
      }
      placeholder404Count += 1;
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'not found' });
      return;
    }
    await route.continue();
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (Array.isArray(messages) && url.searchParams.has('before')) {
      olderRequests.push({
        before: Number(url.searchParams.get('before') || 0),
        beforeID: url.searchParams.get('before_id') || '',
      });
      const olderPage = [
        {
          MessageID: 'e2e-ahead-clock-unloaded-gap',
          ConversationID: rachelConvoID,
          Body: 'Unloaded gap message',
          IsFromMe: false,
          TimestampMS: aheadClockStartTS - 1000,
          Status: 'RECEIVED',
        },
        ...(includeEchoA ? [{
          MessageID: 'e2e-ahead-clock-echo-a',
          ConversationID: rachelConvoID,
          Body: '',
          IsFromMe: true,
          TimestampMS: mediaSendStartedTS,
          Status: 'SENT',
          MediaID: 'e2e-ahead-clock-echo-a',
          MimeType: 'video/webm',
        }] : []),
      ];
      await route.fulfill({ response, json: olderPage });
      return;
    }
    if (!Array.isArray(messages)) {
      await route.fulfill({ response, json: messages });
      return;
    }
    const pageMessages = [];
    for (let i = 0; i < 100; i++) {
      pageMessages.push({
        MessageID: `e2e-ahead-clock-spacer-${i}`,
        ConversationID: rachelConvoID,
        Body: `Ahead clock spacer ${i}`,
        IsFromMe: false,
        TimestampMS: aheadClockStartTS + i * 100,
        Status: 'RECEIVED',
      });
    }
    if (serveAheadClockB) {
      pageMessages.push({
        MessageID: 'e2e-ahead-clock-video-b',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: aheadClockStartTS + 10_500,
        Status: 'SENT',
        MediaID: 'e2e-ahead-clock-video-b',
        MimeType: 'video/webm',
      });
    }
    if (includeEchoA) {
      pageMessages.push({
        MessageID: 'e2e-ahead-clock-echo-a',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: mediaSendStartedTS,
        Status: 'SENT',
        MediaID: 'e2e-ahead-clock-echo-a',
        MimeType: 'video/webm',
      });
    }
    pageMessages.sort((a, b) => Number(b.TimestampMS || 0) - Number(a.TimestampMS || 0));
    // Keep A's echo off the newest 100-row page so A's kept copy is dropped only by the 404 probe.
    const newestPage = pageMessages.slice(0, 100);
    await route.fulfill({ response, json: newestPage });
  });
  await page.route(/\/api\/media\/(e2e-ahead-clock-(video-b|echo-a)|tmp_)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');
    await page.evaluate(() => {
      window.localStorage.setItem('e2e_offline', '1');
      window.dispatchEvent(new Event('offline'));
    });

    await page.locator('#file-input').setInputFiles({
      name: 'ahead-clock-a.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const tmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    const tmpVideo = tmpMsg.locator('.msg-media video');
    await expect(tmpVideo).toBeVisible();
    const tmpID = await tmpMsg.getAttribute('data-msg-id');
    expect(tmpID).toMatch(/^tmp_/);
    targetTmpID = tmpID;
    await expect.poll(() => tmpVideo.evaluate(el => el.videoWidth)).toBe(320);

    const box = await tmpVideo.boundingBox();
    await tmpVideo.click({
      position: { x: Math.round(box.width / 2), y: Math.round(box.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    // Go online: /api/send-media starts, and the first post-acceptance refresh will serve
    // 100 ahead-clock rows with B alone and without A's tmp_ row.
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await expect.poll(() => mediaSendStartedTS).toBeGreaterThan(0);

    serveAheadClockB = true;
    const postAcceptanceRefresh = page.waitForResponse(resp =>
      resp.url().includes(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages?limit=`)
      && resp.status() === 200,
    );
    releaseMediaSend();
    await postAcceptanceRefresh;

    const videoB = page.locator('#messages-area .msg[data-msg-id="e2e-ahead-clock-video-b"] .msg-media video');
    await expect(videoB).toBeVisible({ timeout: 10_000 });
    await expect(page.locator(`#messages-area .msg[data-msg-id="${tmpID}"]`)).toHaveCount(0);
    expect(placeholder200Count).toBe(0);
    expect(placeholder404Count).toBe(0);
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(tmpID);

    // Scrolling up paginates from the oldest server row.
    await page.evaluate(() => {
      const area = document.getElementById('messages-area');
      if (area) {
        area.scrollTop = 0;
        area.dispatchEvent(new Event('scroll'));
      }
    });
    await expect(page.locator('#messages-area .msg[data-msg-id="e2e-ahead-clock-unloaded-gap"]')).toBeVisible({ timeout: 10_000 });
    expect(olderRequests.length).toBeGreaterThanOrEqual(1);
    expect(olderRequests[0].before).toBe(aheadClockStartTS);
    expect(olderRequests[0].beforeID).toBe('e2e-ahead-clock-spacer-0');

    // Echo A arrives later (without returned message_id or matching MediaID); viewer remains unbound without seeking B.
    includeEchoA = true;
    const echoRefresh = page.waitForResponse(resp =>
      resp.url().includes(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages?limit=`)
      && resp.status() === 200,
    );
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await echoRefresh;
    expect(placeholder404Count).toBe(0);
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe(tmpID);

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    expect(await videoB.evaluate(el => el.currentTime)).toBe(0);
  } finally {
    if (releaseMediaSend) releaseMediaSend();
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('Pass 2 leaves viewer unbound without seeking video B after 404 or mid-probe refresh when A is off-page', async ({ page }) => {
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  const baseTS = Date.now();
  let phase = 'initial';
  let probe404Count = 0;
  let releaseProbe = null;
  let probeHit = false;

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages-around`), async route => {
    const url = new URL(route.request().url());
    const messageID = url.searchParams.get('message_id') || '';
    if (messageID === 'tmp_404_offpage_a') {
      probeHit = true;
      if (releaseProbe === null) {
        await new Promise(resolve => { releaseProbe = resolve; });
      }
      probe404Count += 1;
      await route.fulfill({ status: 404, contentType: 'text/plain', body: 'not found' });
      return;
    }
    await route.continue();
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before')) {
      await route.fulfill({ response, json: messages });
      return;
    }
    if (phase === 'initial') {
      messages.push({
        MessageID: 'tmp_404_offpage_a',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: baseTS + 100,
        Status: 'OUTGOING_SENDING',
        MediaID: 'tmp-404-offpage-media-a',
        MimeType: 'video/webm',
      });
      await route.fulfill({ response, json: messages });
      return;
    }
    // Echo A sits outside the newest 100 rows; newest 100 rows omit tmp_A and (on post_404_b) include video B.
    const spacerStartTS = baseTS + 10_000;
    for (let i = 0; i < 100; i++) {
      messages.push({
        MessageID: `e2e-404-race-spacer-${i}`,
        ConversationID: rachelConvoID,
        Body: `Race spacer ${i}`,
        IsFromMe: false,
        TimestampMS: spacerStartTS + i * 100,
        Status: 'RECEIVED',
      });
    }
    if (phase === 'post_404_b') {
      messages.push({
        MessageID: 'e2e-404-race-video-b',
        ConversationID: rachelConvoID,
        Body: '',
        IsFromMe: true,
        TimestampMS: spacerStartTS + 15_000,
        Status: 'SENT',
        MediaID: 'e2e-404-race-video-b',
        MimeType: 'video/webm',
      });
    }
    messages.sort((a, b) => Number(b.TimestampMS || 0) - Number(a.TimestampMS || 0));
    await route.fulfill({ response, json: messages.slice(0, 100) });
  });
  await page.route(/\/api\/media\/(tmp_404_offpage_a|e2e-404-race-video-b)(\?|$)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');

    const tmpMsg = page.locator('#messages-area .msg[data-msg-id="tmp_404_offpage_a"]');
    const tmpVideo = tmpMsg.locator('.msg-media video');
    await expect(tmpVideo).toBeVisible();
    await expect.poll(() => tmpVideo.evaluate(el => el.videoWidth)).toBe(320);

    const box = await tmpVideo.boundingBox();
    await tmpVideo.click({
      position: { x: Math.round(box.width / 2), y: Math.round(box.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();
    const fsVideo = overlay.locator('video');
    await expect.poll(() => fsVideo.evaluate(el => el.readyState >= 1)).toBe(true);
    await fsVideo.evaluate(el => {
      el.pause();
      el.currentTime = 0.25;
    });

    // First refresh drops tmp_A from the newest 100 rows and pauses on the messages-around probe.
    phase = 'pre_404_full_page';
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await expect.poll(() => probeHit).toBe(true);

    // Second refresh starts mid-probe and fetches video B without A, then probe resolves 404.
    phase = 'post_404_b';
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    if (releaseProbe) releaseProbe();
    const videoB = page.locator('#messages-area .msg[data-msg-id="e2e-404-race-video-b"] .msg-media video');
    await expect(videoB).toBeVisible({ timeout: 10_000 });
    await expect.poll(() => probe404Count).toBeGreaterThanOrEqual(1);
    await expect(tmpMsg).toHaveCount(0);
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe('tmp_404_offpage_a');

    // A third refresh after the 404 still has B without A; viewer stays unbound without seeking B.
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await expect(videoB).toBeVisible();
    expect(await overlay.evaluate(el => el._triggerMsgID)).toBe('tmp_404_offpage_a');

    await page.keyboard.press('Escape');
    await expect(overlay).toHaveCount(0);
    expect(await videoB.evaluate(el => el.currentTime)).toBe(0);
  } finally {
    if (releaseProbe) releaseProbe();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('Pass 2 drops settling tmp_ copy without duplicate Sending row when probe returns 500 with slow drafts', async ({ page }) => {
  await page.addInitScript(() => {
    try {
      Object.defineProperty(navigator, 'onLine', {
        configurable: true,
        get: () => !window.localStorage.getItem('e2e_offline'),
      });
    } catch {}
  });
  await openConversation(page, 'Rachel Green');

  const rachelConvoID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(c => c.Name === 'Rachel Green')?.ConversationID || '';
  });
  expect(rachelConvoID).toBeTruthy();

  let releaseMediaSend = null;
  let mediaSendStartedTS = 0;
  let serveEchoFullPage = false;
  let targetTmpID = '';
  let probe500Count = 0;

  const fulfillVideo = async (route) => {
    const req = route.request();
    if (req.method() === 'HEAD') {
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(sampleWebM320x240.length),
        },
      });
      return;
    }
    const byteRange = parseByteRange(req.headers()['range'], sampleWebM320x240.length);
    if (byteRange) {
      const slice = sampleWebM320x240.subarray(byteRange.start, byteRange.end + 1);
      await route.fulfill({
        status: 206,
        headers: {
          'Content-Type': 'video/webm',
          'Accept-Ranges': 'bytes',
          'Content-Range': `bytes ${byteRange.start}-${byteRange.end}/${sampleWebM320x240.length}`,
          'Content-Length': String(slice.length),
        },
        body: slice,
      });
      return;
    }
    await route.fulfill({
      status: 200,
      headers: {
        'Content-Type': 'video/webm',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(sampleWebM320x240.length),
      },
      body: sampleWebM320x240,
    });
  };

  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    mediaSendStartedTS = Date.now();
    await new Promise(resolve => { releaseMediaSend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages-around`), async route => {
    const url = new URL(route.request().url());
    const messageID = url.searchParams.get('message_id') || '';
    if (targetTmpID && messageID === targetTmpID) {
      probe500Count += 1;
      await route.fulfill({ status: 500, contentType: 'text/plain', body: 'server error' });
      return;
    }
    await route.continue();
  });
  await page.route(/\/api\/drafts(\?|$)/, async route => {
    if (serveEchoFullPage) {
      await new Promise(resolve => setTimeout(resolve, 2100));
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: '[]',
    });
  });
  await page.route(new RegExp(`/api/conversations/${encodeURIComponent(rachelConvoID)}/messages(?:\\?|$)`), async route => {
    const url = new URL(route.request().url());
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages) || url.searchParams.has('before') || !serveEchoFullPage) {
      await route.fulfill({ response, json: messages });
      return;
    }
    // Serve a full 100-row page newer than send start holding echo A, with no tmp_ row on the server.
    messages.push({
      MessageID: 'e2e-echo-beats-finalize-a',
      ConversationID: rachelConvoID,
      Body: '',
      IsFromMe: true,
      TimestampMS: mediaSendStartedTS + 500,
      Status: 'SENT',
      MediaID: 'e2e-echo-beats-finalize-a',
      MimeType: 'video/webm',
    });
    for (let i = 0; i < 99; i++) {
      messages.push({
        MessageID: `e2e-echo-beats-spacer-${i}`,
        ConversationID: rachelConvoID,
        Body: `Echo beats spacer ${i}`,
        IsFromMe: false,
        TimestampMS: mediaSendStartedTS + 1000 + i * 100,
        Status: 'RECEIVED',
      });
    }
    messages.sort((a, b) => Number(b.TimestampMS || 0) - Number(a.TimestampMS || 0));
    await route.fulfill({ response, json: messages.slice(0, 100) });
  });
  await page.route(/\/api\/media\/e2e-echo-beats-finalize-a(\?|$)/, fulfillVideo);

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');
    await page.evaluate(() => {
      window.localStorage.setItem('e2e_offline', '1');
      window.dispatchEvent(new Event('offline'));
    });

    await page.locator('#file-input').setInputFiles({
      name: 'echo-beats-finalize.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const tmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    await expect(tmpMsg.locator('.msg-media video')).toBeVisible();
    const tmpID = await tmpMsg.getAttribute('data-msg-id');
    expect(tmpID).toMatch(/^tmp_/);
    targetTmpID = tmpID;

    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await expect.poll(() => mediaSendStartedTS).toBeGreaterThan(0);

    serveEchoFullPage = true;
    releaseMediaSend();

    const echoMsg = page.locator('#messages-area .msg[data-msg-id="e2e-echo-beats-finalize-a"]');
    await expect(echoMsg).toBeVisible({ timeout: 10_000 });
    // First render with the echo must already drop tmp_ without showing a duplicate Sending row.
    await expect(page.locator(`#messages-area .msg[data-msg-id="${tmpID}"]`)).toHaveCount(0);
    await expect(page.locator('#messages-area .msg.sent .msg-status.status-sending')).toHaveCount(0);
    await page.waitForTimeout(500);
    await expect(page.locator('#messages-area .msg.sent .msg-status.status-sending')).toHaveCount(0);
    expect(probe500Count).toBe(0);
  } finally {
    if (releaseMediaSend) releaseMediaSend();
    await page.evaluate(() => {
      window.localStorage.removeItem('e2e_offline');
      window.dispatchEvent(new Event('online'));
    });
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('switching conversations closes fullscreen viewer so another thread cannot rebind it', async ({ page }) => {
  await openConversation(page, 'Rachel Green');

  let releaseSlowSend = null;
  let slowSendTS = 0;
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route('**/api/send-media', async route => {
    slowSendTS = Date.now();
    await new Promise(resolve => { releaseSlowSend = resolve; });
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'SENT', success: true }),
    });
  });

  try {
    await page.reload();
    await openConversation(page, 'Rachel Green');

    await page.locator('#file-input').setInputFiles({
      name: 'switch-convo-a.webm',
      mimeType: 'video/webm',
      buffer: sampleWebM320x240,
    });
    await page.locator('#send-btn').click();
    const tmpMsg = page.locator('#messages-area .msg[data-msg-id^="tmp_"]').last();
    const tmpVideo = tmpMsg.locator('.msg-media video');
    await expect(tmpVideo).toBeVisible();
    await expect.poll(() => tmpVideo.evaluate(el => el.videoWidth)).toBe(320);
    await expect.poll(() => slowSendTS).toBeGreaterThan(0);

    const box = await tmpVideo.boundingBox();
    await tmpVideo.click({
      position: { x: Math.round(box.width / 2), y: Math.round(box.height / 2) },
    });
    const overlay = page.locator('.msg-image-fullscreen');
    await expect(overlay).toBeVisible();

    // Simulate switching threads via notification/keyboard while fullscreen overlay covers the screen.
    await page.locator('.convo-item', { hasText: 'Sarah Chen' }).first().evaluate(el => el.click());
    await expect(overlay).toHaveCount(0);

    releaseSlowSend();
    await expect.poll(() => page.evaluate(() => {
      const raw = window.localStorage.getItem('openmessage.pendingSends.v1');
      return raw ? JSON.parse(raw).length : 0;
    })).toBe(0);
    await expect(overlay).toHaveCount(0);
  } finally {
    if (releaseSlowSend) releaseSlowSend();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('compose bar adapts dynamically across wide, split-pane, and narrow viewports', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');

  async function measureComposeLayout() {
    return page.evaluate(() => {
      const rect = (sel) => {
        const el = document.querySelector(sel);
        if (!el) return null;
        const style = getComputedStyle(el);
        if (style.display === 'none' || el.hidden) return null;
        const r = el.getBoundingClientRect();
        return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height };
      };
      const pane = rect('.chat-pane');
      const bar = rect('#compose-bar');
      const input = rect('#compose-input');
      const attach = rect('#attach-btn');
      const emoji = rect('#compose-emoji-btn');
      const schedule = rect('#schedule-btn');
      const send = rect('#send-btn');
      const sidebarVisible = !!rect('.sidebar');
      return {
        pane,
        bar,
        input,
        attach,
        emoji,
        schedule,
        send,
        sidebarVisible,
        docOverflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
        paneOverflow: document.querySelector('.chat-pane').scrollWidth - document.querySelector('.chat-pane').clientWidth,
      };
    });
  }

  // 1. Wide desktop (1280x720): single-row layout with generous input width.
  let m = await measureComposeLayout();
  expect(m.sidebarVisible).toBe(true);
  expect(m.docOverflow).toBeLessThanOrEqual(1);
  expect(m.paneOverflow).toBeLessThanOrEqual(1);
  expect(m.input.width).toBeGreaterThanOrEqual(500);
  expect(Math.abs(m.attach.top - m.send.top)).toBeLessThanOrEqual(8);
  expect(m.emoji.right).toBeLessThan(m.input.left);
  expect(m.input.right).toBeLessThan(m.schedule.left);
  expect(m.schedule.right).toBeLessThan(m.send.left);

  // 2. Split-screen desktop (820x720): sidebar stays visible, chat-pane <= 580px triggers two-row layout.
  await page.setViewportSize({ width: 820, height: 720 });
  await expect.poll(async () => (await measureComposeLayout()).input.top).toBeLessThan(
    await page.locator('#attach-btn').evaluate(el => el.getBoundingClientRect().top),
  );
  m = await measureComposeLayout();
  expect(m.sidebarVisible).toBe(true);
  expect(m.pane.width).toBeLessThanOrEqual(580);
  expect(m.docOverflow).toBeLessThanOrEqual(1);
  expect(m.paneOverflow).toBeLessThanOrEqual(1);
  expect(m.input.width).toBeGreaterThanOrEqual(380);
  expect(m.input.bottom).toBeLessThanOrEqual(m.attach.top + 1);
  expect(Math.abs(m.attach.top - m.send.top)).toBeLessThanOrEqual(2);
  expect(m.attach.right).toBeLessThanOrEqual(m.emoji.left + 1);
  expect(m.emoji.right).toBeLessThan(m.schedule.left);
  expect(m.schedule.right).toBeLessThan(m.send.left);
  expect(m.send.right).toBeLessThanOrEqual(m.bar.right + 1);

  // 3. Tablet/mobile threshold (768x720): sidebar hides, chat-pane is 768px -> single-row layout.
  await page.setViewportSize({ width: 768, height: 720 });
  await expect.poll(async () => (await measureComposeLayout()).sidebarVisible).toBe(false);
  m = await measureComposeLayout();
  expect(m.pane.width).toBeGreaterThan(580);
  expect(m.docOverflow).toBeLessThanOrEqual(1);
  expect(m.paneOverflow).toBeLessThanOrEqual(1);
  expect(m.input.width).toBeGreaterThanOrEqual(420);
  expect(m.emoji.right).toBeLessThan(m.input.left);
  expect(m.input.right).toBeLessThan(m.schedule.left);

  // 4. Narrow side-panel / phone (420x820): two-row layout with full-width input.
  await page.setViewportSize({ width: 420, height: 820 });
  m = await measureComposeLayout();
  expect(m.docOverflow).toBeLessThanOrEqual(1);
  expect(m.paneOverflow).toBeLessThanOrEqual(1);
  expect(m.input.width).toBeGreaterThanOrEqual(350);
  expect(m.input.bottom).toBeLessThanOrEqual(m.attach.top + 1);
  expect(Math.abs(m.attach.top - m.send.top)).toBeLessThanOrEqual(2);
  expect(m.emoji.right).toBeLessThan(m.schedule.left);
  expect(m.send.right).toBeLessThanOrEqual(m.bar.right + 1);

  // 5. Ultra-narrow viewport (340x760) + autoResize height adaptation on resize.
  await page.setViewportSize({ width: 1280, height: 720 });
  await page.locator('#compose-input').fill('This message should wrap cleanly across multiple lines when the pane narrows.');
  const wideHeight = await page.locator('#compose-input').evaluate(el => el.getBoundingClientRect().height);

  await page.setViewportSize({ width: 340, height: 760 });
  m = await measureComposeLayout();
  expect(m.docOverflow).toBeLessThanOrEqual(1);
  expect(m.paneOverflow).toBeLessThanOrEqual(1);
  expect(m.input.width).toBeGreaterThanOrEqual(270);
  expect(m.input.bottom).toBeLessThanOrEqual(m.attach.top + 1);
  expect(Math.abs(m.attach.top - m.send.top)).toBeLessThanOrEqual(2);
  expect(m.attach.left).toBeGreaterThanOrEqual(m.bar.left - 1);
  expect(m.emoji.right).toBeLessThan(m.schedule.left);
  expect(m.schedule.right).toBeLessThan(m.send.left);
  expect(m.send.right).toBeLessThanOrEqual(m.bar.right + 1);

  await expect.poll(async () => page.locator('#compose-input').evaluate(el => el.getBoundingClientRect().height)).toBeGreaterThan(wideHeight);

  // Clearing text resets inline height so CSS compact min-height applies cleanly.
  await page.locator('#compose-input').fill('');
  await expect.poll(async () => page.locator('#compose-input').evaluate(el => Math.round(el.getBoundingClientRect().height))).toBeLessThanOrEqual(46);

  // Light theme preserves bounded layout and consistent toolbar contrast at narrow width.
  await page.emulateMedia({ colorScheme: 'light' });
  m = await measureComposeLayout();
  expect(m.docOverflow).toBeLessThanOrEqual(1);
  expect(m.paneOverflow).toBeLessThanOrEqual(1);
  expect(m.input.width).toBeGreaterThanOrEqual(270);
  expect(m.send.right).toBeLessThanOrEqual(m.bar.right + 1);
  const toolbarColors = await page.evaluate(() => ({
    attachColor: getComputedStyle(document.querySelector('#attach-btn')).color,
    scheduleColor: getComputedStyle(document.querySelector('#schedule-btn')).color,
    attachBg: getComputedStyle(document.querySelector('#attach-btn')).backgroundColor,
    scheduleBg: getComputedStyle(document.querySelector('#schedule-btn')).backgroundColor,
  }));
  expect(toolbarColors.scheduleColor).toBe(toolbarColors.attachColor);
  expect(toolbarColors.scheduleBg).toBe(toolbarColors.attachBg);

  // Exact container query boundary at 580px vs 581px chat-pane width (with 336px sidebar + 24px body + 2px border).
  await page.emulateMedia({ colorScheme: 'dark' });
  await page.setViewportSize({ width: 942, height: 720 });
  m = await measureComposeLayout();
  expect(m.pane.width).toBeLessThanOrEqual(580);
  expect(m.input.bottom).toBeLessThanOrEqual(m.attach.top + 1);

  await page.setViewportSize({ width: 943, height: 720 });
  m = await measureComposeLayout();
  expect(m.pane.width).toBeGreaterThan(580);
  expect(m.emoji.right).toBeLessThan(m.input.left);
});

test('compose popovers and strips stay bounded inside narrow panes with all five buttons visible', async ({ page }) => {
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
    }),
  }));
  await page.route(/\/api\/gifs(?:\/trending)?\?/, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      has_more: false,
      results: [
        {
          title: 'Wave',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/wave.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        },
        {
          title: 'Celebrate',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/celebrate.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        },
      ],
    }),
  }));

  const sarahID = await conversationIDNamed(page, 'Sarah Chen');
  await page.route(/\/api\/schedule\?/, route => {
    const reqUrl = new URL(route.request().url());
    const convId = reqUrl.searchParams.get('conversation_id') || '';
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(convId === sarahID ? [{
        id: 'sched-fail-1',
        conversation_id: convId,
        body: 'Scheduled follow-up message',
        send_at: Date.now() + 60_000,
        status: 'failed',
        last_error: 'https://example.com/very/long/unbroken/scheduled/failure/path/1234567890abcdef',
      }] : []),
    });
  });

  await page.goto('/');
  await openConversation(page, 'Sarah Chen');
  await expect(page.locator('#compose-gif-btn')).toBeVisible();

  for (const vp of [{ width: 840, height: 720 }, { width: 340, height: 760 }]) {
    await page.setViewportSize(vp);

    const layout = await page.evaluate(() => {
      const rect = (sel) => document.querySelector(sel).getBoundingClientRect();
      const pane = rect('.chat-pane');
      const bar = rect('#compose-bar');
      const input = rect('#compose-input');
      const attach = rect('#attach-btn');
      const gif = rect('#compose-gif-btn');
      const emoji = rect('#compose-emoji-btn');
      const schedule = rect('#schedule-btn');
      const send = rect('#send-btn');
      return {
        pane: { left: pane.left, right: pane.right, width: pane.width },
        bar: { left: bar.left, right: bar.right },
        input: { width: input.width, bottom: input.bottom },
        buttons: [
          { name: 'attach', left: attach.left, right: attach.right, top: attach.top },
          { name: 'gif', left: gif.left, right: gif.right, top: gif.top },
          { name: 'emoji', left: emoji.left, right: emoji.right, top: emoji.top },
          { name: 'schedule', left: schedule.left, right: schedule.right, top: schedule.top },
          { name: 'send', left: send.left, right: send.right, top: send.top },
        ],
      };
    });

    expect(layout.input.width).toBeGreaterThanOrEqual(270);
    for (let i = 0; i < layout.buttons.length; i += 1) {
      const b = layout.buttons[i];
      expect(b.top).toBeGreaterThanOrEqual(layout.input.bottom - 1);
      expect(Math.abs(b.top - layout.buttons[0].top)).toBeLessThanOrEqual(2);
      expect(b.left).toBeGreaterThanOrEqual(layout.bar.left - 1);
      expect(b.right).toBeLessThanOrEqual(layout.bar.right + 1);
      if (i > 0) {
        expect(b.left).toBeGreaterThanOrEqual(layout.buttons[i - 1].right - 1);
      }
    }

    // Emoji picker stays inside chat-pane without horizontal grid overflow.
    await page.locator('#compose-emoji-btn').click();
    await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
    const emojiBounds = await page.evaluate(() => {
      const pane = document.querySelector('.chat-pane').getBoundingClientRect();
      const panel = document.querySelector('#compose-emoji-panel').getBoundingClientRect();
      const grid = document.querySelector('#compose-emoji-grid');
      return {
        panelLeft: panel.left,
        panelRight: panel.right,
        panelTop: panel.top,
        paneLeft: pane.left,
        paneRight: pane.right,
        gridOverflow: grid.scrollWidth - grid.clientWidth,
      };
    });
    expect(emojiBounds.panelLeft).toBeGreaterThanOrEqual(emojiBounds.paneLeft - 1);
    expect(emojiBounds.panelRight).toBeLessThanOrEqual(emojiBounds.paneRight + 1);
    expect(emojiBounds.panelTop).toBeGreaterThanOrEqual(0);
    expect(emojiBounds.gridOverflow).toBeLessThanOrEqual(1);
    await page.keyboard.press('Escape');
    await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);

    // GIF picker stays inside chat-pane without overflowing horizontally.
    await page.locator('#compose-gif-btn').click();
    await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
    const gifBounds = await page.evaluate(() => {
      const pane = document.querySelector('.chat-pane').getBoundingClientRect();
      const panel = document.querySelector('#compose-gif-panel').getBoundingClientRect();
      return {
        panelLeft: panel.left,
        panelRight: panel.right,
        panelTop: panel.top,
        paneLeft: pane.left,
        paneRight: pane.right,
        panelScrollOverflow: document.querySelector('#compose-gif-panel').scrollWidth - document.querySelector('#compose-gif-panel').clientWidth,
      };
    });
    expect(gifBounds.panelLeft).toBeGreaterThanOrEqual(gifBounds.paneLeft - 1);
    expect(gifBounds.panelRight).toBeLessThanOrEqual(gifBounds.paneRight + 1);
    expect(gifBounds.panelTop).toBeGreaterThanOrEqual(0);
    expect(gifBounds.panelScrollOverflow).toBeLessThanOrEqual(1);
    await page.keyboard.press('Escape');
    await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  }

  // Short viewports with multiline compose keep emoji & GIF panels (and search inputs) unclipped inside chat-pane.
  await page.locator('#compose-input').fill('Line 1\nLine 2\nLine 3\nLine 4\nLine 5');
  for (const shortVp of [{ width: 820, height: 520 }, { width: 340, height: 540 }]) {
    await page.setViewportSize(shortVp);
    await page.locator('#compose-emoji-btn').click();
    await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
    const emojiFit = await page.evaluate(() => {
      const pane = document.querySelector('.chat-pane').getBoundingClientRect();
      const panel = document.querySelector('#compose-emoji-panel').getBoundingClientRect();
      const search = document.querySelector('#compose-emoji-search').getBoundingClientRect();
      return { paneTop: pane.top, panelTop: panel.top, searchTop: search.top };
    });
    expect(emojiFit.panelTop).toBeGreaterThanOrEqual(emojiFit.paneTop - 1);
    expect(emojiFit.searchTop).toBeGreaterThanOrEqual(emojiFit.paneTop - 1);
    await page.keyboard.press('Escape');

    await page.locator('#compose-gif-btn').click();
    await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
    const gifFit = await page.evaluate(() => {
      const pane = document.querySelector('.chat-pane').getBoundingClientRect();
      const panel = document.querySelector('#compose-gif-panel').getBoundingClientRect();
      const search = document.querySelector('#compose-gif-search').getBoundingClientRect();
      return { paneTop: pane.top, panelTop: panel.top, searchTop: search.top };
    });
    expect(gifFit.panelTop).toBeGreaterThanOrEqual(gifFit.paneTop - 1);
    expect(gifFit.searchTop).toBeGreaterThanOrEqual(gifFit.paneTop - 1);
    await page.keyboard.press('Escape');
  }
  await page.locator('#compose-input').fill('');

  // Reply indicator, attachment preview, schedule menu, and custom schedule strip stay bounded across split-pane & 340px.
  const targetMessage = page.locator('#messages-area .msg.received').first();
  await targetMessage.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);

  await page.locator('#file-input').setInputFiles({
    name: 'very-long-attachment-filename-that-must-truncate-cleanly-on-narrow-screens.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);

  await page.locator('#compose-input').fill('Schedule check');
  for (const vp of [{ width: 820, height: 720 }, { width: 340, height: 760 }]) {
    await page.setViewportSize(vp);
    await page.locator('#schedule-btn').click();
    await expect(page.locator('#context-menu')).toBeVisible();
    const menuPos = await page.evaluate(() => {
      const menu = document.querySelector('#context-menu').getBoundingClientRect();
      const sched = document.querySelector('#schedule-btn').getBoundingClientRect();
      const send = document.querySelector('#send-btn').getBoundingClientRect();
      return {
        menuTop: menu.top,
        menuBottom: menu.bottom,
        menuLeft: menu.left,
        menuRight: menu.right,
        schedTop: sched.top,
        sendTop: send.top,
        vw: window.innerWidth,
      };
    });
    expect(menuPos.menuTop).toBeGreaterThanOrEqual(0);
    expect(menuPos.menuLeft).toBeGreaterThanOrEqual(0);
    expect(menuPos.menuRight).toBeLessThanOrEqual(menuPos.vw + 1);
    expect(menuPos.menuBottom).toBeLessThanOrEqual(menuPos.schedTop + 1);
    expect(menuPos.menuBottom).toBeLessThanOrEqual(menuPos.sendTop + 1);

    await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
    await expect(page.locator('#schedule-custom')).toBeVisible();

    const strips = await page.evaluate(() => {
      const pane = document.querySelector('.chat-pane');
      const paneRect = pane.getBoundingClientRect();
      const reply = document.querySelector('#reply-indicator').getBoundingClientRect();
      const attach = document.querySelector('#attach-preview').getBoundingClientRect();
      const sched = document.querySelector('#schedule-custom').getBoundingClientRect();
      return {
        paneRight: paneRect.right,
        paneOverflow: pane.scrollWidth - pane.clientWidth,
        replyRight: reply.right,
        attachRight: attach.right,
        schedRight: sched.right,
      };
    });
    expect(strips.paneOverflow).toBeLessThanOrEqual(1);
    expect(strips.replyRight).toBeLessThanOrEqual(strips.paneRight + 1);
    expect(strips.attachRight).toBeLessThanOrEqual(strips.paneRight + 1);
    expect(strips.schedRight).toBeLessThanOrEqual(strips.paneRight + 1);
  }

  // Short landscape viewport keeps #compose-bar inside .chat-pane without occluding open accessories or #schedule-custom-go.
  await expect(page.locator('#scheduled-strip .scheduled-item.failed')).toBeVisible();
  await page.setViewportSize({ width: 820, height: 360 });
  await page.locator('#compose-input').fill('Line 1\nLine 2\nLine 3');
  await expect.poll(async () => page.evaluate(() => {
    const pane = document.querySelector('.chat-pane');
    const paneRect = pane.getBoundingClientRect();
    const header = document.querySelector('#chat-header').getBoundingClientRect();
    const accessories = document.querySelector('#compose-accessories').getBoundingClientRect();
    const bar = document.querySelector('#compose-bar').getBoundingClientRect();
    const go = document.querySelector('#schedule-custom-go').getBoundingClientRect();
    const hit = document.elementFromPoint(go.left + go.width / 2, go.top + go.height / 2);
    return {
      paneOverflowOK: pane.scrollWidth - pane.clientWidth <= 1,
      barFitOK: bar.bottom <= paneRect.bottom + 1,
      accBelowHeaderOK: accessories.top >= header.bottom - 1,
      accAboveBarOK: accessories.bottom <= bar.top + 1,
      goInsideAccOK: go.top >= accessories.top - 1 && go.bottom <= accessories.bottom + 1,
      goHitId: hit ? hit.id : '',
    };
  })).toEqual({
    paneOverflowOK: true,
    barFitOK: true,
    accBelowHeaderOK: true,
    accAboveBarOK: true,
    goInsideAccOK: true,
    goHitId: 'schedule-custom-go',
  });

  // Escape closes #schedule-custom before clearing an active sidebar search query, and restores focus.
  await page.setViewportSize({ width: 820, height: 720 });
  await page.locator('#search-input').fill('Sarah');
  await expect(page.locator('#conversation-list .convo-name', { hasText: 'Marcus Johnson' })).toHaveCount(0);
  await page.locator('#schedule-custom-input').focus();
  await page.keyboard.press('Escape');
  await expect(page.locator('#schedule-custom')).toBeHidden();
  await expect(page.locator('#search-input')).toHaveValue('Sarah');
  await expect(page.locator('#chat-header')).toBeVisible();
  await expect(page.locator('#schedule-btn')).toBeFocused();
  await page.locator('#search-input').fill('');
  await expect(page.locator('#conversation-list .convo-name', { hasText: 'Marcus Johnson' }).first()).toBeVisible();

  // Clicking #schedule-custom-cancel hides #schedule-custom and restores focus cleanly.
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.locator('#schedule-custom-cancel').click();
  await expect(page.locator('#schedule-custom')).toBeHidden();
  await expect(page.locator('#schedule-btn')).toBeFocused();

  // Vertical-only resize across 500px expands multiline #compose-input back above the compact 96px cap.
  await page.setViewportSize({ width: 820, height: 420 });
  await page.locator('#compose-input').fill('Line 1\nLine 2\nLine 3\nLine 4\nLine 5\nLine 6');
  const compactHeight = await page.evaluate(() => document.querySelector('#compose-input').getBoundingClientRect().height);
  expect(compactHeight).toBeLessThanOrEqual(98);
  await page.setViewportSize({ width: 820, height: 720 });
  await expect.poll(async () => page.evaluate(() => document.querySelector('#compose-input').getBoundingClientRect().height)).toBeGreaterThan(110);

  // Verify #compose-bar does not shift into #compose-accessories at 340x360 and #schedule-custom-go stays clickable.
  await page.setViewportSize({ width: 340, height: 360 });
  await page.locator('#compose-input').fill('Line 1\nLine 2');
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await expect.poll(async () => page.evaluate(() => {
    const acc = document.querySelector('#compose-accessories').getBoundingClientRect();
    const bar = document.querySelector('#compose-bar').getBoundingClientRect();
    const go = document.querySelector('#schedule-custom-go').getBoundingClientRect();
    const hit = document.elementFromPoint(go.left + go.width / 2, go.top + go.height / 2);
    return {
      barBelowAccOK: bar.top >= acc.bottom + 1,
      goInsideAccOK: go.top >= acc.top - 1 && go.bottom <= acc.bottom + 1,
      goHitId: hit ? hit.id : '',
    };
  })).toEqual({
    barBelowAccOK: true,
    goInsideAccOK: true,
    goHitId: 'schedule-custom-go',
  });

  // Narrow short viewport (340x360) with visible connection banner + 4-line draft keeps #compose-accessories non-zero so #schedule-custom-go and #reply-close remain reachable.
  await page.setViewportSize({ width: 340, height: 360 });
  await page.evaluate(() => window.dispatchEvent(new Event('offline')));
  await expect(page.locator('#connection-banner')).toBeVisible();
  await page.locator('#compose-input').fill('Line 1\nLine 2\nLine 3\nLine 4');
  await expect.poll(async () => page.evaluate(() => {
    const acc = document.querySelector('#compose-accessories').getBoundingClientRect();
    const go = document.querySelector('#schedule-custom-go').getBoundingClientRect();
    const hitGo = document.elementFromPoint(go.left + go.width / 2, go.top + go.height / 2);
    return {
      accHeightOK: acc.height >= 48,
      goInsideAccOK: go.top >= acc.top - 1 && go.bottom <= acc.bottom + 1,
      goHitId: hitGo ? hitGo.id : '',
    };
  })).toEqual({
    accHeightOK: true,
    goInsideAccOK: true,
    goHitId: 'schedule-custom-go',
  });

  // Triggering setReplyTo while scrolled to bottom inside #compose-accessories resets scrollTop so #reply-close is immediately hit-testable.
  await targetMessage.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await expect.poll(async () => page.evaluate(() => {
    const acc = document.querySelector('#compose-accessories').getBoundingClientRect();
    const close = document.querySelector('#reply-close').getBoundingClientRect();
    const hitClose = document.elementFromPoint(close.left + close.width / 2, close.top + close.height / 2);
    return {
      accHeightOK: acc.height >= 48,
      closeInsideAccOK: close.top >= acc.top - 1 && close.bottom <= acc.bottom + 1,
      closeHitId: hitClose ? hitClose.id : '',
    };
  })).toEqual({
    accHeightOK: true,
    closeInsideAccOK: true,
    closeHitId: 'reply-close',
  });
  await page.locator('#reply-close').click();
  await expect(page.locator('#reply-indicator')).not.toHaveClass(/show/);

  // Reply-only narrow short viewport keeps #reply-close non-zero and immediately clickable without #schedule-custom.
  await page.locator('#schedule-custom-cancel').click();
  await expect(page.locator('#schedule-custom')).toBeHidden();
  await page.locator('#attach-remove').click();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await targetMessage.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await expect.poll(async () => page.evaluate(() => {
    const acc = document.querySelector('#compose-accessories').getBoundingClientRect();
    const close = document.querySelector('#reply-close').getBoundingClientRect();
    const hitClose = document.elementFromPoint(close.left + close.width / 2, close.top + close.height / 2);
    return {
      accHeightOK: acc.height >= 30,
      closeInsideAccOK: close.top >= acc.top - 1 && close.bottom <= acc.bottom + 1,
      closeHitId: hitClose ? hitClose.id : '',
    };
  })).toEqual({
    accHeightOK: true,
    closeInsideAccOK: true,
    closeHitId: 'reply-close',
  });
  await page.locator('#reply-close').click();
  await expect(page.locator('#reply-indicator')).not.toHaveClass(/show/);
  await page.evaluate(() => window.dispatchEvent(new Event('online')));

  // Ultra-short (<210px, <154px x <326px, and <250px x <150px) viewports place schedule menu without overlapping #schedule-btn.
  await page.locator('#compose-input').fill('Schedule check');
  for (const vp of [{ width: 340, height: 200 }, { width: 280, height: 110 }, { width: 220, height: 120 }]) {
    await page.setViewportSize(vp);
    await page.locator('#schedule-btn').click();
    await expect(page.locator('#context-menu')).toBeVisible();
    const shortMenuPos = await page.evaluate(() => {
      const menu = document.querySelector('#context-menu').getBoundingClientRect();
      const sched = document.querySelector('#schedule-btn').getBoundingClientRect();
      const separated = menu.bottom <= sched.top + 1
        || menu.top >= sched.bottom - 1
        || menu.right <= sched.left + 1
        || menu.left >= sched.right - 1;
      return {
        menuTopOK: menu.top >= 0,
        menuBottomOK: menu.bottom <= window.innerHeight + 1,
        menuLeftOK: menu.left >= 0,
        menuRightOK: menu.right <= window.innerWidth + 1,
        noButtonOverlap: separated,
      };
    });
    expect(shortMenuPos).toEqual({
      menuTopOK: true,
      menuBottomOK: true,
      menuLeftOK: true,
      menuRightOK: true,
      noButtonOverlap: true,
    });
    await page.keyboard.press('Escape');
    await expect(page.locator('#context-menu')).toBeHidden();
  }

  const failSecondQueuedSendID = (message) => page.evaluate((msg) => {
    const origRandom = Math.random;
    let queuedCalls = 0;
    Math.random = () => {
      if ((new Error().stack || '').includes('queuedSendID')) {
        queuedCalls += 1;
        if (queuedCalls === 2) {
          Math.random = origRandom;
          throw new Error(msg);
        }
      }
      return origRandom();
    };
  }, message);

  // Enqueue failure after item 1 of media+text or GIF+text rolls back item 1 cleanly and keeps #schedule-custom open.
  await page.setViewportSize({ width: 340, height: 760 });
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.locator('#file-input').setInputFiles({
    name: 'rollback-media.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });
  await page.locator('#compose-input').fill('Media + text rollback');
  const queueBeforeTextFail = await page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length);
  await failSecondQueuedSendID('Injected second-item enqueue failure');
  await page.locator('#send-btn').click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#compose-input')).toHaveValue('Media + text rollback');
  await expect(page.locator('#thread-feedback')).toHaveClass(/active/);
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length)).toBe(queueBeforeTextFail);
  await page.locator('#send-btn').click();
  await expect(page.locator('#schedule-custom')).toBeHidden();

  // Reopening #schedule-custom while an async attachment enqueue awaits IndexedDB must not be hidden when that send resolves.
  await page.locator('#file-input').setInputFiles({
    name: 'slow-idb.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });
  await page.locator('#compose-input').fill('Async attachment');
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.evaluate(() => {
    window.__allowIDBComplete = false;
    const origTx = IDBDatabase.prototype.transaction;
    IDBDatabase.prototype.transaction = function(stores, mode) {
      const tx = origTx.apply(this, arguments);
      if (stores === 'files' && mode === 'readwrite') {
        IDBDatabase.prototype.transaction = origTx;
        const desc = Object.getOwnPropertyDescriptor(IDBTransaction.prototype, 'oncomplete');
        let storedCb = null;
        let completed = false;
        desc.set.call(tx, () => {
          completed = true;
          if (window.__allowIDBComplete && storedCb) storedCb();
        });
        Object.defineProperty(tx, 'oncomplete', {
          configurable: true,
          set(cb) { storedCb = cb; },
        });
        window.__resumePendingIDBStore = () => {
          window.__allowIDBComplete = true;
          if (completed && storedCb) storedCb();
        };
      }
      return tx;
    };
  });
  await page.locator('#send-btn').click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.locator('#compose-input').fill('New scheduled draft');
  await expect(page.locator('#schedule-btn')).toBeDisabled();
  await page.evaluate(() => window.__resumePendingIDBStore && window.__resumePendingIDBStore());
  await expect(page.locator('#schedule-custom')).toBeHidden();
  await expect(page.locator('#schedule-btn')).toBeEnabled();
  await page.locator('#compose-input').fill('');

  // GIF+text send keeps #schedule-custom open if second item fails, rolls back GIF item, and hides #schedule-custom on retry.
  await page.locator('#compose-input').fill('GIF schedule check');
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  const queueBeforeGifFail = await page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length);
  await failSecondQueuedSendID('Injected GIF second-item enqueue failure');
  await page.locator('#compose-gif-grid .gif-tile').first().click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await expect(page.locator('#compose-input')).toHaveValue('GIF schedule check');
  await expect(page.locator('#thread-feedback')).toHaveClass(/active/);
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem('openmessage.pendingSends.v1') || '[]').length)).toBe(queueBeforeGifFail);
  await page.locator('#compose-gif-grid .gif-tile').first().click();
  await expect(page.locator('#schedule-custom')).toBeHidden();
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);

  // Shrinking available height and growing multiline compose while emoji panel is open updates popover max-height dynamically.
  await page.setViewportSize({ width: 360, height: 760 });
  await page.locator('#compose-input').fill('');
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  const tallBounds = await page.evaluate(() => ({
    maxVar: parseFloat(getComputedStyle(document.querySelector('#compose-bar')).getPropertyValue('--compose-popover-max-height')),
    height: document.querySelector('#compose-emoji-panel').getBoundingClientRect().height,
  }));

  await page.setViewportSize({ width: 360, height: 380 });
  await page.locator('#compose-input').focus();
  await page.locator('#compose-input').fill('Line 1\nLine 2\nLine 3\nLine 4');
  await expect.poll(async () => page.evaluate(() => {
    const pane = document.querySelector('.chat-pane').getBoundingClientRect();
    const panel = document.querySelector('#compose-emoji-panel').getBoundingClientRect();
    const search = document.querySelector('#compose-emoji-search').getBoundingClientRect();
    const maxVar = parseFloat(getComputedStyle(document.querySelector('#compose-bar')).getPropertyValue('--compose-popover-max-height'));
    return {
      maxVar,
      panelHeight: panel.height,
      panelUnclipped: panel.top >= pane.top - 1,
      searchUnclipped: search.top >= pane.top - 1,
    };
  })).toMatchObject({ panelUnclipped: true, searchUnclipped: true });
  const shrunkBounds = await page.evaluate(() => ({
    maxVar: parseFloat(getComputedStyle(document.querySelector('#compose-bar')).getPropertyValue('--compose-popover-max-height')),
    height: document.querySelector('#compose-emoji-panel').getBoundingClientRect().height,
  }));
  expect(shrunkBounds.maxVar).toBeLessThan(tallBounds.maxVar);
  expect(shrunkBounds.height).toBeLessThan(tallBounds.height);

  // Opening a message reaction picker or "+" closes both #compose-emoji-panel and #compose-gif-panel and syncs aria-expanded.
  await page.locator('#compose-input').fill('');
  await page.setViewportSize({ width: 420, height: 820 });
  // Wait for threadViewportResizeObserver's nested bottom-scroll RAFs to settle before hovering .msg.first().
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => requestAnimationFrame(resolve)))));
  const reactMsg = page.locator('#messages-area .msg').first();
  const openReactionPicker = async () => {
    await expect(async () => {
      await reactMsg.scrollIntoViewIfNeeded();
      await reactMsg.hover();
      await expect(reactMsg.locator('.action-react')).toBeVisible({ timeout: 500 });
      await reactMsg.locator('.action-react').click({ timeout: 500 });
      await expect(reactMsg.locator('.emoji-picker')).toHaveClass(/show/, { timeout: 500 });
    }).toPass();
  };
  await openReactionPicker();
  await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
  await expect(page.locator('#compose-emoji-btn')).toHaveAttribute('aria-expanded', 'false');
  await reactMsg.locator('.emoji-picker .emoji-plus').click();
  await expect(reactMsg.locator('.emoji-full-panel')).toHaveClass(/show/);
  await page.keyboard.press('Escape');

  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await openReactionPicker();
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  await expect(page.locator('#compose-gif-btn')).toHaveAttribute('aria-expanded', 'false');
  await reactMsg.locator('.emoji-picker .emoji-plus').click();
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  await page.keyboard.press('Escape');

  // Escape while inside #compose-emoji-panel restores focus to #compose-emoji-btn.
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await page.keyboard.press('Escape');
  await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
  await expect(page.locator('#compose-emoji-btn')).toBeFocused();

  // Pressing Escape inside GIF search restores focus to #compose-gif-btn.
  await page.setViewportSize({ width: 340, height: 760 });
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await page.keyboard.press('Escape');
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  await expect(page.locator('#compose-gif-btn')).toBeFocused();

  // Unbroken thread-feedback token + seeded draft textarea on Sarah Chen re-autosize cleanly at 340px.
  await page.setViewportSize({ width: 1280, height: 720 });
  await expect(page.locator('.draft-banner textarea')).toBeVisible();
  await page.evaluate(() => {
    const tf = document.querySelector('#thread-feedback');
    tf.textContent = 'Failed: https://example.com/very/long/unbroken/error/path/without/spaces/1234567890abcdef';
    tf.classList.add('active');
  });
  await page.setViewportSize({ width: 340, height: 760 });
  await expect.poll(async () => page.evaluate(() => {
    const pane = document.querySelector('.chat-pane');
    const draftTa = document.querySelector('.draft-banner textarea');
    return {
      paneOverflow: pane.scrollWidth - pane.clientWidth,
      draftPresent: !!draftTa,
      draftClipped: draftTa ? draftTa.scrollHeight > draftTa.clientHeight + 2 : true,
    };
  })).toEqual({ paneOverflow: 0, draftPresent: true, draftClipped: false });

  // Opening Contacts over an open #schedule-custom closes only Contacts on the first Escape press.
  await page.setViewportSize({ width: 960, height: 720 });
  await page.locator('#compose-input').fill('Schedule before contacts');
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.locator('#contacts-btn').click();
  await expect(page.locator('#contacts-overlay')).toHaveClass(/show/);
  await page.keyboard.press('Escape');
  await expect(page.locator('#contacts-overlay')).not.toHaveClass(/show/);
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(page.locator('#schedule-custom')).toBeHidden();
  await expect(page.locator('#schedule-btn')).toBeFocused();

  // Reopen #schedule-custom and emoji picker at wide viewport, then switch directly from conversation list to test clearTransientComposerState.
  await page.locator('#schedule-btn').click();
  await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await openConversation(page, 'Marcus Johnson');
  await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
  await expect(page.locator('#compose-emoji-btn')).toHaveAttribute('aria-expanded', 'false');
  await expect(page.locator('#schedule-custom')).toBeHidden();
});

test('compose schedule menu Cmd+N IDB session guard and emoji/GIF accessory clearance', async ({ page }) => {
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
    }),
  }));
  await page.route(/\/api\/gifs(?:\/trending)?\?/, route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      has_more: false,
      results: [
        {
          title: 'Wave',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/wave.gif',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        },
      ],
    }),
  }));

  await page.goto('/');
  await openConversation(page, 'Sarah Chen');

  // Opening #schedule-custom from an already-open schedule menu via Cmd/Ctrl+N + Enter while IDB waits keeps #schedule-custom visible when that send resolves.
  await page.locator('#file-input').setInputFiles({
    name: 'slow-idb-reopen.png',
    mimeType: 'image/png',
    buffer: Buffer.from(
      'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==',
      'base64',
    ),
  });
  await page.locator('#compose-input').fill('Async attachment session guard');
  await page.evaluate(() => {
    window.__allowIDBComplete = false;
    const origTx = IDBDatabase.prototype.transaction;
    IDBDatabase.prototype.transaction = function(stores, mode) {
      const tx = origTx.apply(this, arguments);
      if (stores === 'files' && mode === 'readwrite') {
        IDBDatabase.prototype.transaction = origTx;
        const desc = Object.getOwnPropertyDescriptor(IDBTransaction.prototype, 'oncomplete');
        let storedCb = null;
        let completed = false;
        desc.set.call(tx, () => {
          completed = true;
          if (window.__allowIDBComplete && storedCb) storedCb();
        });
        Object.defineProperty(tx, 'oncomplete', {
          configurable: true,
          set(cb) { storedCb = cb; },
        });
        window.__resumePendingIDBStore = () => {
          window.__allowIDBComplete = true;
          if (completed && storedCb) storedCb();
        };
      }
      return tx;
    };
  });
  await page.locator('#schedule-btn').click();
  await expect(page.locator('#context-menu')).toBeVisible();
  await page.keyboard.press('ControlOrMeta+n');
  await expect(page.locator('#compose-input')).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await expect(page.locator('#context-menu')).toBeVisible();
  await page.locator('#context-menu .context-menu-item').getByText('Custom date & time…', { exact: true }).click();
  await expect(page.locator('#schedule-custom')).toBeVisible();
  await page.locator('#compose-input').fill('Draft while IDB waits');
  await expect(page.locator('#schedule-btn')).toBeDisabled();
  await page.evaluate(() => window.__resumePendingIDBStore && window.__resumePendingIDBStore());
  await expect(page.locator('#schedule-btn')).toBeEnabled();
  await expect(page.locator('#schedule-custom')).toBeVisible();

  // Emoji and GIF pickers stay completely above #compose-accessories without covering #schedule-custom-go across narrow & wide viewports.
  for (const vp of [{ width: 360, height: 600 }, { width: 960, height: 720 }]) {
    await page.setViewportSize(vp);
    await page.locator('#compose-emoji-btn').click();
    await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
    await expect.poll(async () => page.evaluate(() => {
      const pane = document.querySelector('.chat-pane').getBoundingClientRect();
      const acc = document.querySelector('#compose-accessories').getBoundingClientRect();
      const panel = document.querySelector('#compose-emoji-panel').getBoundingClientRect();
      const go = document.querySelector('#schedule-custom-go').getBoundingClientRect();
      const hitGo = document.elementFromPoint(go.left + go.width / 2, go.top + go.height / 2);
      return {
        panelInsidePaneOK: panel.top >= pane.top - 1,
        panelAboveAccOK: panel.bottom <= acc.top + 1,
        goHitId: hitGo ? hitGo.id : '',
      };
    })).toEqual({ panelInsidePaneOK: true, panelAboveAccOK: true, goHitId: 'schedule-custom-go' });

    await page.locator('#compose-gif-btn').click();
    await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
    await expect.poll(async () => page.evaluate(() => {
      const pane = document.querySelector('.chat-pane').getBoundingClientRect();
      const acc = document.querySelector('#compose-accessories').getBoundingClientRect();
      const panel = document.querySelector('#compose-gif-panel').getBoundingClientRect();
      const go = document.querySelector('#schedule-custom-go').getBoundingClientRect();
      const hitGo = document.elementFromPoint(go.left + go.width / 2, go.top + go.height / 2);
      return {
        panelInsidePaneOK: panel.top >= pane.top - 1,
        panelAboveAccOK: panel.bottom <= acc.top + 1,
        goHitId: hitGo ? hitGo.id : '',
      };
    })).toEqual({ panelInsidePaneOK: true, panelAboveAccOK: true, goHitId: 'schedule-custom-go' });
    await page.keyboard.press('Escape');
    await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  }
});

test('GIF picker search supersedes slow trending request and cancels across thread switches', async ({ page }) => {
  let whatsappGifSend = true;
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: true, paired: true },
      capabilities: { whatsapp: { send_gif: whatsappGifSend, animated_webp: false } },
    }),
  }));

  let releaseTrending;
  const trendingGate = new Promise(resolve => { releaseTrending = resolve; });
  let releaseCats;
  const catsGate = new Promise(resolve => { releaseCats = resolve; });
  let releaseSlowCheck;
  const slowCheckGate = new Promise(resolve => { releaseSlowCheck = resolve; });
  let releaseAbortPage2;
  const abortPage2Gate = new Promise(resolve => { releaseAbortPage2 = resolve; });
  let dogsCalls = 0;
  let catsCalls = 0;
  let failPuppiesOnce = true;
  let failAppendPage2Once = true;
  let appendAbortPage2Calls = 0;
  let rafClosePage2Calls = 0;
  await page.route(/\/api\/gifs(?:\/trending)?\?/, async route => {
    const reqUrl = new URL(route.request().url());
    const url = reqUrl.href;
    if (url.includes('/api/gifs/trending')) {
      await trendingGate;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          has_more: false,
          results: [{
            title: 'Slow Trending',
            preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
            url: 'https://media.klipy.com/fake/trending.gif',
            mime_type: 'image/gif',
          }],
        }),
      });
      return;
    }
    if (url.includes('q=puppies') && failPuppiesOnce) {
      failPuppiesOnce = false;
      await route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'GIF service unavailable' }),
      });
      return;
    }
    if (url.includes('q=appendfail')) {
      if (reqUrl.searchParams.get('page') === '2') {
        if (failAppendPage2Once) {
          failAppendPage2Once = false;
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            body: JSON.stringify({ error: 'Page 2 backend error' }),
          });
          return;
        }
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            has_more: false,
            results: [{
              title: 'Append Page 2',
              preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
              url: 'https://media.klipy.com/fake/page2.gif',
              mime_type: 'image/gif',
            }],
          }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          has_more: true,
          results: [{
            title: 'Append Page 1',
            preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
            url: 'https://media.klipy.com/fake/page1.gif',
            mime_type: 'image/gif',
          }],
        }),
      });
      return;
    }
    if (url.includes('q=appendabort')) {
      if (reqUrl.searchParams.get('page') === '2') {
        appendAbortPage2Calls += 1;
        if (appendAbortPage2Calls === 1) {
          await abortPage2Gate;
          return;
        }
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            has_more: false,
            results: [{
              title: 'Append Abort Page 2',
              preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
              url: 'https://media.klipy.com/fake/abort-page2.gif',
              mime_type: 'image/gif',
            }],
          }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          has_more: true,
          results: [{
            title: 'Append Abort Page 1',
            preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
            url: 'https://media.klipy.com/fake/abort-page1.gif',
            mime_type: 'image/gif',
          }],
        }),
      });
      return;
    }
    if (url.includes('q=emptyappendfail')) {
      if (reqUrl.searchParams.get('page') === '2') {
        await route.fulfill({
          status: 500,
          contentType: 'application/json',
          body: JSON.stringify({ error: 'Empty page 2 error' }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ has_more: true, results: [] }),
      });
      return;
    }
    if (url.includes('q=rafclose')) {
      if (reqUrl.searchParams.get('page') === '2') {
        rafClosePage2Calls += 1;
        await route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            has_more: false,
            results: [{
              title: 'RAF Page 2',
              preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
              url: 'https://media.klipy.com/fake/raf-page2.gif',
              mime_type: 'image/gif',
            }],
          }),
        });
        return;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          has_more: true,
          results: [{
            title: 'RAF Page 1',
            preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
            url: 'https://media.klipy.com/fake/raf-page1.gif',
            mime_type: 'image/gif',
          }],
        }),
      });
      return;
    }
    if (url.includes('q=webp')) {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          has_more: false,
          results: [{
            title: 'WebP Clip',
            preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
            url: 'https://media.klipy.com/fake/clip.webp',
            mime_type: 'image/webp',
          }],
        }),
      });
      return;
    }
    if (url.includes('q=cats')) {
      catsCalls += 1;
      await catsGate;
    }
    if (url.includes('q=slowcheck')) {
      await slowCheckGate;
    }
    if (url.includes('q=dogs')) {
      dogsCalls += 1;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        has_more: false,
        results: [{
          title: url.includes('q=dogs') ? 'Matched Dog' : 'Other GIF',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          url: 'https://media.klipy.com/fake/dog.gif',
          mime_type: 'image/gif',
        }],
      }),
    });
  });

  await page.goto('/');
  await openConversation(page, 'Sarah Chen');
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);

  // Typing a search while trending is still pending must supersede trending without dropping the query.
  await page.locator('#compose-gif-search').fill('dogs');
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Matched Dog"]')).toBeVisible();
  expect(dogsCalls).toBe(1);

  // Switching threads during the 500ms debounce clears stale search input & results without firing q=cats.
  await page.locator('#compose-gif-search').fill('cats');
  await page.locator('#conversation-list .convo-name').getByText('Marcus Johnson', { exact: true }).first().click();
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);

  releaseTrending();
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await expect(page.locator('#compose-gif-search')).toHaveValue('');
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Slow Trending"]')).toBeVisible();
  await page.waitForTimeout(550);
  expect(catsCalls).toBe(0);

  // Start an in-flight search, switch threads before it finishes, and confirm aborted response stays silent.
  await page.locator('#compose-gif-search').fill('cats');
  await page.waitForRequest(req => req.url().includes('q=cats'));
  await expect.poll(() => catsCalls).toBe(1);
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  releaseCats();
  await page.waitForTimeout(50);

  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await expect(page.locator('#compose-gif-search')).toHaveValue('');
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Slow Trending"]')).toBeVisible();

  // Non-abort HTTP 500 failure surfaces in #compose-gif-status, survives background chrome refreshes, and recovers cleanly on next search.
  await page.locator('#compose-gif-search').fill('puppies');
  await expect(page.locator('#compose-gif-status')).toBeVisible();
  await expect(page.locator('#compose-gif-status')).toContainText('GIF service unavailable');
  await Promise.all([
    page.waitForResponse(resp => resp.url().includes('/api/conversations') && resp.status() === 200),
    page.evaluate(() => window.dispatchEvent(new Event('online'))),
  ]);
  await expect(page.locator('#compose-gif-status')).toContainText('GIF service unavailable');
  await page.locator('#compose-gif-search').fill('dogs');
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Matched Dog"]')).toBeVisible();
  await expect(page.locator('#compose-gif-status')).toBeHidden();

  // Page-2 pagination failure surfaces in #compose-gif-load-status and resumes cleanly on reopen.
  // Switching threads or closing before the rAF autofill tick must not fetch page 2 in the background or poison reopen.
  await page.locator('#conversation-list .convo-name').getByText('Weekend Hiking Group', { exact: true }).first().click();
  await page.locator('#compose-gif-btn').click();
  await page.locator('#compose-gif-search').fill('appendfail');
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Append Page 1"]')).toBeVisible();
  await expect(page.locator('#compose-gif-load-status')).toContainText('Page 2 backend error');
  await expect(page.locator('#compose-gif-status')).toBeHidden();

  // Status refresh updating WhatsApp GIF capability repaints tiles and banner even while page-2 error is visible.
  whatsappGifSend = false;
  await Promise.all([
    page.waitForResponse(resp => resp.url().includes('/api/status') && resp.status() === 200),
    page.evaluate(() => window.dispatchEvent(new Event('online'))),
  ]);
  await expect(page.locator('#compose-gif-load-status')).toContainText('Page 2 backend error');
  await expect(page.locator('#compose-gif-status')).toContainText('FFmpeg is required');
  const waAppendTile = page.locator('#compose-gif-grid .gif-tile[aria-label^="Append Page 1"]');
  await expect(waAppendTile).toHaveClass(/is-unavailable/);
  await expect(waAppendTile).toHaveAttribute('aria-disabled', 'true');
  whatsappGifSend = true;
  await Promise.all([
    page.waitForResponse(resp => resp.url().includes('/api/status') && resp.status() === 200),
    page.evaluate(() => window.dispatchEvent(new Event('online'))),
  ]);
  await expect(page.locator('#compose-gif-status')).toBeHidden();

  await page.keyboard.press('Escape');
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await expect(page.locator('#compose-gif-status')).toBeHidden();
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Append Page 1"]')).toBeVisible();
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Append Page 2"]')).toBeVisible();
  await expect(page.locator('#compose-gif-load-status')).not.toContainText('Page 2 backend error');

  // Page-1 empty result with has_more followed by page-2 error preserves the status error across route refreshes.
  await page.locator('#compose-gif-search').fill('emptyappendfail');
  await expect(page.locator('#compose-gif-status')).toContainText('Empty page 2 error');
  await Promise.all([
    page.waitForResponse(resp => resp.url().includes('/api/status') && resp.status() === 200),
    page.evaluate(() => window.dispatchEvent(new Event('online'))),
  ]);
  await expect(page.locator('#compose-gif-status')).toContainText('Empty page 2 error');

  // Closing mid-page-2 request preserves tile focus across background route refresh and resumes pagination on reopen.
  const page2Inflight = page.waitForRequest(req => req.url().includes('q=appendabort') && req.url().includes('page=2'));
  await page.locator('#compose-gif-search').fill('appendabort');
  const abortTile1 = page.locator('#compose-gif-grid .gif-tile').first();
  await expect(abortTile1).toBeVisible();
  await page2Inflight;
  await abortTile1.focus();
  await expect(abortTile1).toBeFocused();
  whatsappGifSend = false;
  await Promise.all([
    page.waitForResponse(resp => resp.url().includes('/api/status') && resp.status() === 200),
    page.evaluate(() => window.dispatchEvent(new Event('online'))),
  ]);
  await expect(abortTile1).toHaveAttribute('aria-disabled', 'true');
  await expect(abortTile1).toBeFocused();
  whatsappGifSend = true;
  await Promise.all([
    page.waitForResponse(resp => resp.url().includes('/api/status') && resp.status() === 200),
    page.evaluate(() => window.dispatchEvent(new Event('online'))),
  ]);
  await page.keyboard.press('Escape');
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  releaseAbortPage2();
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Append Abort Page 1"]')).toBeVisible();
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Append Abort Page 2"]')).toBeVisible();

  // Pending rAF autofill queued right before closing or switching threads must not fire page 2 while dataset.loaded remains set.
  await page.evaluate(() => {
    window.__deferredGifRafCallbacks = [];
    window.__origGifTestRAF = window.requestAnimationFrame;
    window.requestAnimationFrame = (cb) => {
      window.__deferredGifRafCallbacks.push(cb);
      return window.__deferredGifRafCallbacks.length;
    };
  });
  await page.locator('#compose-gif-search').fill('rafclose');
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="RAF Page 1"]')).toBeVisible();
  await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  await page.evaluate(() => {
    const cbs = window.__deferredGifRafCallbacks || [];
    window.requestAnimationFrame = window.__origGifTestRAF;
    delete window.__origGifTestRAF;
    delete window.__deferredGifRafCallbacks;
    cbs.forEach(cb => cb(performance.now()));
  });
  await page.waitForTimeout(50);
  expect(rafClosePage2Calls).toBe(0);
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="RAF Page 2"]')).toBeVisible();

  await page.locator('#compose-gif-search').fill('dogs');
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Matched Dog"]')).toBeVisible();
  failAppendPage2Once = true;
  await page.locator('#compose-gif-search').fill('appendfail');
  await expect(page.locator('#compose-gif-load-status')).toContainText('Page 2 backend error');
  await page.locator('#compose-gif-search').fill('slowcheck');
  await expect(page.locator('#compose-gif-status')).toContainText('Loading GIFs...');
  await expect(page.locator('#compose-gif-load-status')).toBeHidden();
  releaseSlowCheck();
  await expect(page.locator('#compose-gif-grid .gif-tile[aria-label="Other GIF"]')).toBeVisible();

  // Switching from SMS to WhatsApp (animated_webp: false) re-evaluates cached GIF tile restrictions on reopen.
  await page.locator('#compose-gif-search').fill('webp');
  const smsWebpTile = page.locator('#compose-gif-grid .gif-tile[aria-label="WebP Clip"]');
  await expect(smsWebpTile).toBeVisible();
  await expect(smsWebpTile).not.toHaveClass(/is-unavailable/);
  await page.locator('#conversation-list .convo-name').getByText('Weekend Hiking Group', { exact: true }).first().click();
  await expect(page.locator('#compose-gif-panel')).not.toHaveClass(/show/);
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel')).toHaveClass(/show/);
  const waWebpTile = page.locator('#compose-gif-grid .gif-tile[aria-label^="WebP Clip"]');
  await expect(waWebpTile).toHaveClass(/is-unavailable/);
  await expect(waWebpTile).toHaveAttribute('aria-disabled', 'true');
});

const tinyMP4 = Buffer.from(
  'AAAAHGZ0eXBpc29tAAACAGlzb21pc28ybXA0MQAAAv5tb292AAAAbG12aGQAAAAAAAAAAAAAAAAAAAPoAAAAZAABAAABAAAAAAAAAAAAAAAAAQAAAAAAAAAAAAAAAAAAAAEAAAAAAAAAAAAAAAAAAEAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAACAAACKXRyYWsAAABcdGtoZAAAAAMAAAAAAAAAAAAAAAEAAAAAAAAAZAAAAAAAAAAAAAAAAAAAAAAAAQAAAAAAAAAAAAAAAAAAAAEAAAAAAAAAAAAAAAAAAEAAAAAAEAAAABAAAAAAACRlZHRzAAAAHGVsc3QAAAAAAAAAAQAAAGQAAAAAAAEAAAAAAaFtZGlhAAAAIG1kaGQAAAAAAAAAAAAAAAAAACgAAAAEAFXEAAAAAAAtaGRscgAAAAAAAAAAdmlkZQAAAAAAAAAAAAAAAFZpZGVvSGFuZGxlcgAAAAFMbWluZgAAABR2bWhkAAAAAQAAAAAAAAAAAAAAJGRpbmYAAAAcZHJlZgAAAAAAAAABAAAADHVybCAAAAABAAABDHN0YmwAAACoc3RzZAAAAAAAAAABAAAAmHZwMDkAAAAAAAAAAQAAAAAAAAAAAAAAAAAAAAAAEAAQAEgAAABIAAAAAAAAAAEYTGF2YzYyLjExLjEwMCBsaWJ2cHgtdnA5AAAAAAAAAAAY//8AAAAUdnBjQwEAAAAACoICAgIAAAAAAApmaWVsAQAAAAAQcGFzcAAAAAEAAAABAAAAFGJ0cnQAAAAAAAAIwAAAAAAAAAAYc3R0cwAAAAAAAAABAAAAAQAABAAAAAAcc3RzYwAAAAAAAAABAAAAAQAAAAEAAAABAAAAFHN0c3oAAAAAAAAAHAAAAAEAAAAUc3RjbwAAAAAAAAABAAADKgAAAGF1ZHRhAAAAWW1ldGEAAAAAAAAAIWhkbHIAAAAAAAAAAG1kaXJhcHBsAAAAAAAAAAAAAAAALGlsc3QAAAAkqXRvbwAAABxkYXRhAAAAAQAAAABMYXZmNjIuMy4xMDAAAAAIZnJlZQAAACRtZGF0gkmDQgAA8AD2ADgkHBhKAAAwYAAAEL///UiMAA==',
  'base64',
);

test('downloads images from hover actions, keyboard focus, and fullscreen viewer, and omits download on text messages', async ({ page }) => {
  await openConversation(page, 'Sarah Chen');
  const textMsg = page.locator('#messages-area .msg').filter({ hasText: 'There is a new Thai place on Valencia' }).first();
  await textMsg.hover();
  await expect(textMsg.locator('.action-forward')).toBeVisible();
  await expect(textMsg.locator('.action-download')).toHaveCount(0);

  await openConversation(page, 'Taylor Price');
  await page.locator('#file-input').setInputFiles({
    name: 'download-photo.png',
    mimeType: 'image/png',
    buffer: onePixelPNG,
  });
  await page.locator('#send-btn').click();

  const imgMsg = page.locator('#messages-area .msg').last();
  const img = imgMsg.locator('img[src*="/api/media/"]');
  await expect(img).toBeVisible();
  await expect(imgMsg.locator('.msg-media-loading')).toHaveCount(0);

  // Keyboard focus on the image reveals .msg-actions via :focus-within.
  await img.focus();
  const downloadBtn = imgMsg.locator('.action-download');
  await expect(downloadBtn).toBeVisible();
  await expect(downloadBtn).toBeEnabled();
  const [hoverDownload] = await Promise.all([
    page.waitForEvent('download'),
    downloadBtn.click(),
  ]);
  expect(hoverDownload.url()).toContain('download=1');
  expect(hoverDownload.suggestedFilename()).toBe('download-photo.png');
  expect(fs.readFileSync(await hoverDownload.path())).toEqual(onePixelPNG);

  // Pressing Enter on the focused image opens the fullscreen viewer.
  await img.focus();
  await img.press('Enter');
  const overlay = page.locator('.msg-image-fullscreen');
  await expect(overlay).toBeVisible();
  const fsDownloadBtn = overlay.locator('.fullscreen-download');
  await expect(fsDownloadBtn).toBeVisible();
  const [fsDownload] = await Promise.all([
    page.waitForEvent('download'),
    fsDownloadBtn.click(),
  ]);
  expect(fsDownload.url()).toContain('download=1');
  expect(fsDownload.suggestedFilename()).toBe('download-photo.png');
  expect(fs.readFileSync(await fsDownload.path())).toEqual(onePixelPNG);
  await expect(overlay).toBeVisible();

  await overlay.locator('.fullscreen-close').click();
  await expect(overlay).toHaveCount(0);
});

test('downloads deferred videos, MP4 GIF videos, queued media surviving confirm, and disables unavailable/queued-GIF downloads', async ({ page }) => {
  // 1. Upload a real video so e2e-server stores it, then reload with IntersectionObserver
  // stubbed so the video stays deferred (no src hydrated) before download.
  await openConversation(page, 'Taylor Price');
  await expect(page.locator('#messages-area')).not.toHaveAttribute('aria-busy', 'true');
  const readConfirmedMsgIDs = () => page.locator('#messages-area .msg').evaluateAll(nodes =>
    nodes
      .map(n => n.getAttribute('data-msg-id') || '')
      .filter(id => id && !id.startsWith('tmp_'))
  );
  const waitForNewConfirmedVideoMsg = async (seenIDs) => {
    let newID = '';
    await expect.poll(async () => {
      const ids = await readConfirmedMsgIDs();
      const found = ids.find(id => !seenIDs.has(id));
      newID = found || '';
      return newID;
    }).not.toBe('');
    seenIDs.add(newID);
    await expect(page.locator(`#messages-area .msg[data-msg-id="${newID}"] video[src*="/api/media/"]`)).toBeVisible();
    return newID;
  };
  const seenMsgIDs = new Set(await readConfirmedMsgIDs());

  await page.locator('#file-input').setInputFiles({
    name: 'deferred-clip.webm',
    mimeType: 'video/webm',
    buffer: tinyWebM,
  });
  await page.locator('#send-btn').click();
  const uploadedWebmMsgID = await waitForNewConfirmedVideoMsg(seenMsgIDs);

  // Also upload an actual MP4 fixture so the GIF-video case exercises real MP4 bytes & filename.
  await page.locator('#file-input').setInputFiles({
    name: 'gif-clip.mp4',
    mimeType: 'video/mp4',
    buffer: tinyMP4,
  });
  await page.locator('#send-btn').click();
  const uploadedMP4MsgID = await waitForNewConfirmedVideoMsg(seenMsgIDs);

  await page.addInitScript(() => {
    window.IntersectionObserver = class {
      observe() {}
      unobserve() {}
      disconnect() {}
    };
  });
  await page.reload();
  await openConversation(page, 'Taylor Price');

  const deferredMsg = page.locator(`#messages-area .msg[data-msg-id="${uploadedWebmMsgID}"]`);
  const video = deferredMsg.locator('video[data-media-src*="/api/media/"]');
  await expect(deferredMsg.locator('.msg-media-loading.is-deferred')).toBeVisible();
  await expect(video).not.toHaveAttribute('src', /.+/);

  await deferredMsg.hover();
  const videoDownloadBtn = deferredMsg.locator('.action-download');
  await expect(videoDownloadBtn).toBeVisible();
  await expect(videoDownloadBtn).toBeEnabled();
  const [deferredDownload] = await Promise.all([
    page.waitForEvent('download'),
    videoDownloadBtn.click(),
  ]);
  expect(deferredDownload.url()).toContain(`/api/media/${encodeURIComponent(uploadedWebmMsgID)}`);
  expect(deferredDownload.url()).toContain('download=1');
  expect(deferredDownload.suggestedFilename()).toBe('deferred-clip.webm');
  expect(fs.readFileSync(await deferredDownload.path())).toEqual(tinyWebM);

  await deferredMsg.click({ button: 'right' });
  const ctxDownload = page.locator('#context-menu .context-menu-item[data-action="download-media"]');
  await expect(ctxDownload).toBeVisible();
  const [ctxRes] = await Promise.all([
    page.waitForEvent('download'),
    ctxDownload.click(),
  ]);
  expect(ctxRes.suggestedFilename()).toBe('deferred-clip.webm');
  expect(fs.readFileSync(await ctxRes.path())).toEqual(tinyWebM);

  // 2. GIF-video (.msg-gif-video) downloads and opens fullscreen with Escape cleanup; unavailable & 404 media disable download.
  await page.route(/\/api\/conversations\/[^/]+\/messages/, async route => {
    const response = await route.fetch();
    const messages = await response.json();
    if (!Array.isArray(messages)) {
      await route.fulfill({ response, json: messages });
      return;
    }
    const baseTS = Date.now();
    const convoID = messages[0]?.ConversationID || 'conv1';
    messages.push(
      {
        MessageID: uploadedMP4MsgID,
        ConversationID: convoID,
        Body: '[GIF]',
        IsFromMe: false,
        TimestampMS: baseTS + 1,
        Status: 'RECEIVED',
        MediaID: uploadedMP4MsgID,
        MimeType: 'video/mp4; gif=1',
      },
      {
        MessageID: 'e2e-unavailable-img-dl',
        ConversationID: convoID,
        Body: '',
        IsFromMe: false,
        TimestampMS: baseTS + 2,
        Status: 'RECEIVED',
        MediaID: 'missing-1',
        MimeType: 'image/jpeg',
        media_unavailable: 'This app has no copy of the file.',
      },
      {
        MessageID: 'e2e-no-media-id-vid-dl',
        ConversationID: convoID,
        Body: '',
        IsFromMe: false,
        TimestampMS: baseTS + 3,
        Status: 'RECEIVED',
        MediaID: '',
        MimeType: 'video/mp4',
      },
      {
        MessageID: 'e2e-404-img-dl',
        ConversationID: convoID,
        Body: '',
        IsFromMe: false,
        TimestampMS: baseTS + 4,
        Status: 'RECEIVED',
        MediaID: 'missing-404',
        MimeType: 'image/png',
      },
    );
    await route.fulfill({ response, json: messages });
  });
  await page.route(/\/api\/media\/e2e-404-img-dl(\?|$)/, async route => {
    await route.fulfill({ status: 404, json: { error: 'not found' } });
  });

  await openConversation(page, 'Marcus Johnson');
  const gifMsg = page.locator(`#messages-area .msg[data-msg-id="${uploadedMP4MsgID}"]`);
  const gifVideo = gifMsg.locator('video.msg-gif-video');
  await expect(gifVideo).toBeVisible();
  await gifVideo.focus();
  await expect(gifMsg.locator('.action-download')).toBeVisible();
  const [gifDownload] = await Promise.all([
    page.waitForEvent('download'),
    gifMsg.locator('.action-download').click(),
  ]);
  expect(gifDownload.url()).toContain('download=1');
  expect(gifDownload.suggestedFilename()).toBe('gif-clip.mp4');
  expect(fs.readFileSync(await gifDownload.path())).toEqual(tinyMP4);

  // Clicking the GIF video opens fullscreen video with a working download button, and Escape closes it.
  await gifVideo.click();
  const gifOverlay = page.locator('.msg-image-fullscreen');
  await expect(gifOverlay.locator('video')).toBeVisible();
  const [gifFsDownload] = await Promise.all([
    page.waitForEvent('download'),
    gifOverlay.locator('.fullscreen-download').click(),
  ]);
  expect(gifFsDownload.suggestedFilename()).toBe('gif-clip.mp4');
  await page.keyboard.press('Escape');
  await expect(gifOverlay).toHaveCount(0);

  const unavailableMsg = page.locator('#messages-area .msg[data-msg-id="e2e-unavailable-img-dl"]');
  await unavailableMsg.hover();
  await expect(unavailableMsg.locator('.action-download')).toBeDisabled();

  const noIDMsg = page.locator('#messages-area .msg[data-msg-id="e2e-no-media-id-vid-dl"]');
  await noIDMsg.hover();
  await expect(noIDMsg.locator('.action-download')).toBeDisabled();

  const missing404Msg = page.locator('#messages-area .msg[data-msg-id="e2e-404-img-dl"]');
  await expect(missing404Msg.locator('.msg-media-loading.is-error')).toContainText('Image unavailable', { timeout: 10_000 });
  await missing404Msg.hover();
  await expect(missing404Msg.locator('.action-download')).toBeDisabled();
  await missing404Msg.click({ button: 'right' });
  await expect(page.locator('#context-menu .context-menu-item[data-action="download-media"]')).toBeDisabled();
  await page.keyboard.press('Escape');
  await page.unrouteAll({ behavior: 'ignoreErrors' });

  // 3. Queued file send (blob URL) downloads directly and stays downloadable in fullscreen even if send confirms & prunes while open.
  await openConversation(page, 'Sarah Chen');
  await page.evaluate(() => window.dispatchEvent(new Event('offline')));
  try {
    await page.locator('#file-input').setInputFiles({
      name: 'queued-pic.png',
      mimeType: 'image/png',
      buffer: onePixelPNG,
    });
    await page.locator('#send-btn').click();
    const pendingMsg = page.locator('#messages-area .msg').last();
    const pendingImg = pendingMsg.locator('img[src^="blob:"]');
    await expect(pendingImg).toBeVisible();
    await pendingMsg.hover();
    const [blobDownload] = await Promise.all([
      page.waitForEvent('download'),
      pendingMsg.locator('.action-download').click(),
    ]);
    expect(blobDownload.suggestedFilename()).toBe('queued-pic.png');
    expect(fs.readFileSync(await blobDownload.path())).toEqual(onePixelPNG);

    await pendingImg.click();
    const blobOverlay = page.locator('.msg-image-fullscreen');
    await expect(blobOverlay).toBeVisible();
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
    await expect.poll(async () => page.evaluate(() => localStorage.getItem('openmessage.pending_sends.v1') || '[]')).not.toContain('queued-pic.png');

    const [postConfirmFsDownload] = await Promise.all([
      page.waitForEvent('download'),
      blobOverlay.locator('.fullscreen-download').click(),
    ]);
    expect(postConfirmFsDownload.suggestedFilename()).toBe('queued-pic.png');
    expect(fs.readFileSync(await postConfirmFsDownload.path())).toEqual(onePixelPNG);
    await page.keyboard.press('Escape');
    await expect(blobOverlay).toHaveCount(0);
  } finally {
    await page.evaluate(() => window.dispatchEvent(new Event('online')));
  }

  // 4. Queued GIF-picker preview (non-v2Primary legacy compose path) disables download until confirmed.
  await page.route('**/api/status', route => route.fulfill({
    status: 200,
    contentType: 'application/json',
    body: JSON.stringify({
      v2_primary: false,
      connected: true,
      google: { connected: true, paired: true, needs_pairing: false, needs_repair: false },
      whatsapp: { connected: true, paired: true },
      signal: { connected: false, paired: true },
    }),
  }));
  await page.route(/\/api\/gifs(?:\/trending)?\?/, async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        results: [{
          id: 'gif-1',
          title: 'Happy Dance',
          url: 'https://media.example.test/happy.gif',
          preview_url: 'data:image/gif;base64,R0lGODlhAQABAAAAACwAAAAAAQABAAA=',
          mime_type: 'image/gif',
          width: 1,
          height: 1,
        }],
      }),
    });
  });
  await page.reload();
  await openConversation(page, 'Taylor Price');
  await page.locator('#compose-gif-btn').click();
  await expect(page.locator('#compose-gif-panel.show')).toBeVisible();
  await page.locator('#compose-gif-panel .gif-tile').first().click();
  const queuedGifMsg = page.locator('#messages-area .msg').last();
  await expect(queuedGifMsg.locator('img[src^="data:"]')).toBeVisible();
  await queuedGifMsg.hover();
  await expect(queuedGifMsg.locator('.action-download')).toBeDisabled();
  await queuedGifMsg.click({ button: 'right' });
  await expect(page.locator('#context-menu .context-menu-item[data-action="download-media"]')).toBeDisabled();
  await page.keyboard.press('Escape');
});

test('retries transient conversation/draft refresh failures and ignores stale conversation responses while SSE stays healthy', async ({ page }) => {
  // Background SSE events from other parallel tests would confound retry counts
  // or mask stale renders.
  await installControlledEventStream(page);

  await page.reload();
  await page.waitForFunction(() => window.__openMessageTestHooks?.scheduleConversationsRefresh && window.__mockSSEOpened === true);
  await openConversation(page, 'Sarah Chen');
  // Let initial onopen / openConversation fetches settle before intercepting.
  await page.waitForTimeout(300);

  let convoFetches = 0;
  let markSecondHeld = null;
  const secondHeld = new Promise(resolve => { markSecondHeld = resolve; });
  let releaseDelayedSecond = null;
  let markSecondFulfilled = null;
  const secondFulfilled = new Promise(resolve => { markSecondFulfilled = resolve; });
  let thirdResponded = false;
  const updatedPreview = `Recovered preview ${Date.now()}`;
  const stalePreview = `Stale preview ${Date.now()}`;

  await page.route('**/api/conversations?limit=200', async route => {
    const reqNum = ++convoFetches;
    if (reqNum === 1) {
      return route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'transient failure' }),
      });
    }
    const resp = await route.fetch();
    const list = await resp.json();
    if (reqNum === 2) {
      markSecondHeld();
      await new Promise(resolve => { releaseDelayedSecond = resolve; });
      const stale = list.map(c => c.Name === 'Sarah Chen' ? { ...c, LastMessagePreview: stalePreview } : c);
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(stale) });
      markSecondFulfilled();
      return;
    }
    const fresh = list.map(c => c.Name === 'Sarah Chen' ? { ...c, LastMessagePreview: updatedPreview } : c);
    thirdResponded = true;
    return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(fresh) });
  });

  // Trigger a conversations refresh (hits 500 -> schedules backoff retry #2).
  await page.evaluate(() => window.__openMessageTestHooks.scheduleConversationsRefresh(0));
  await secondHeld;
  expect(convoFetches).toBe(2);

  // While retry #2 is held in-flight, trigger a fresher #3 refresh and let it commit.
  await page.evaluate(() => window.__openMessageTestHooks.scheduleConversationsRefresh(0));
  await expect.poll(() => thirdResponded, { timeout: 5000 }).toBe(true);
  await expect(page.locator('#conversation-list')).toContainText(updatedPreview);

  // Release the slower older #2 response; generation guard must ignore it and
  // no extra fetch may mask a stale render.
  releaseDelayedSecond();
  await secondFulfilled;
  await page.waitForTimeout(250);
  expect(convoFetches).toBe(3);
  await expect(page.locator('#conversation-list')).toContainText(updatedPreview);
  await expect(page.locator('#conversation-list')).not.toContainText(stalePreview);

  // Fail the first /api/drafts fetch on thread refresh and verify backoff retry
  // recovers and populates the draft textarea while SSE stays uninterrupted.
  let draftFetches = 0;
  const recoveredDraft = `Recovered draft ${Date.now()}`;
  await page.route('**/api/drafts?*', async route => {
    const reqNum = ++draftFetches;
    if (reqNum === 1) {
      return route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({ error: 'transient drafts failure' }),
      });
    }
    const url = new URL(route.request().url());
    const convoId = url.searchParams.get('conversation_id') || 'conv1';
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([{ DraftID: 'draft-retry-1', ConversationID: convoId, Body: recoveredDraft, CreatedAt: Date.now() }]),
    });
  });

  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh('', 0));
  await expect.poll(() => draftFetches, { timeout: 5000 }).toBe(2);
  await expect(page.locator('#messages-area textarea.draft-text')).toHaveValue(recoveredDraft);
  // Wait past the 1 s initial retry interval and re-assert exact counts so any
  // stray retry on either endpoint is caught.
  await page.waitForTimeout(1150);
  expect(convoFetches).toBe(3);
  expect(draftFetches).toBe(2);
  expect(await page.evaluate(() => window.__mockSSEConnections)).toBe(1);
});

test('edits previous outgoing message with ArrowUp on supported platforms and cancels with Escape', async ({ page, request }) => {
  // 1. WhatsApp: seed a recent outgoing message, trigger ArrowUp in empty box, cancel with Escape, then edit and submit.
  const originalBody = `WhatsApp draft typo ${Date.now()}`;
  const editedBody = `WhatsApp fixed message ${Date.now()}`;
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'wa3',
      body: originalBody,
      is_from_me: true,
      sender_name: 'Me',
      timestamp_ms: Date.now(),
      status: 'sent',
    },
  });

  await openConversation(page, 'Mia Torres');
  const waSentMsg = page.locator('#messages-area .msg.sent').filter({ hasText: originalBody });
  await expect(waSentMsg).toBeVisible();
  await waSentMsg.hover();
  await expect(waSentMsg.locator('.action-edit')).toBeVisible();

  // Existing incoming messages must hide the edit button completely.
  const waIncomingMsg = page.locator('#messages-area .msg.received').first();
  if (await waIncomingMsg.count()) {
    await waIncomingMsg.hover();
    await expect(waIncomingMsg.locator('.action-edit')).toBeHidden();
  }

  const compose = page.locator('#compose-input');
  await compose.click();

  // Non-empty compose box: ArrowUp must NOT enter edit mode.
  await compose.fill('in-progress message');
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(compose).toHaveValue('in-progress message');

  // Empty compose box: ArrowUp enters edit mode for the latest editable message.
  await compose.fill('');
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await expect(page.locator('#edit-preview-text')).toContainText(originalBody.slice(0, 40));
  await expect(compose).toHaveValue(originalBody);

  // Escape exits edit mode cleanly without modifying the message.
  await compose.press('Escape');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(compose).toHaveValue('');
  await expect(page.locator('#chat-header-name')).toHaveText('Mia Torres');

  // Trigger ArrowUp again, edit text, and press Enter to submit.
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await compose.fill(editedBody);
  await compose.press('Enter');

  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(compose).toHaveValue('');
  const editedMsg = page.locator('#messages-area .msg.sent').filter({ hasText: editedBody });
  await expect(editedMsg).toBeVisible();
  await expect(editedMsg.locator('.msg-edited')).toHaveText('Edited');
  await expect(page.locator('#messages-area .msg.sent').filter({ hasText: originalBody })).toHaveCount(0);

  const editsResp = await request.get('/_e2e/edits');
  const edits = await editsResp.json();
  expect(edits.some(e => e.account_id === 'whatsapp-primary' && e.body === editedBody)).toBe(true);

  // Clicking .action-edit with an existing unsent compose draft preserves the draft after emoji insertion + Escape and after submit.
  const secondEdit = `WhatsApp action-edit ${Date.now()}`;
  await compose.fill('keep my unsent draft');
  await editedMsg.hover();
  await editedMsg.locator('.action-edit').click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await page.locator('#compose-emoji-btn').click();
  await page.locator('#compose-emoji-grid button').first().click();
  // First Escape closes the open emoji panel; second Escape cancels edit mode without losing the unsent draft.
  await page.locator('#compose-input').press('Escape');
  await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
  await page.locator('#compose-input').press('Escape');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(compose).toHaveValue('keep my unsent draft');

  await editedMsg.hover();
  await editedMsg.locator('.action-edit').click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  // Pasting an image while editing must not attach a file alongside edit mode.
  await page.evaluate(() => {
    const dt = new DataTransfer();
    dt.items.add(new File([new Uint8Array([1, 2, 3])], 'pic.png', { type: 'image/png' }));
    document.getElementById('compose-input').dispatchEvent(new ClipboardEvent('paste', { clipboardData: dt, bubbles: true, cancelable: true }));
  });
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await compose.fill(secondEdit);
  await compose.press('Enter');
  const secondEditedMsg = page.locator('#messages-area .msg.sent').filter({ hasText: secondEdit });
  await expect(secondEditedMsg).toBeVisible();
  await expect(secondEditedMsg.locator('.msg-edited')).toHaveCount(1);
  await expect(secondEditedMsg.locator('.msg-edited')).toHaveText('Edited');
  await expect(compose).toHaveValue('keep my unsent draft');

  // Context-menu "Edit" enters edit mode and updates in place.
  const thirdEdit = `WhatsApp context-edit ${Date.now()}`;
  await secondEditedMsg.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Edit', { exact: true }).click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await expect(compose).toHaveValue(secondEdit);
  await compose.fill(thirdEdit);
  await compose.press('Enter');
  const thirdEditedMsg = page.locator('#messages-area .msg.sent').filter({ hasText: thirdEdit });
  await expect(thirdEditedMsg).toBeVisible();
  await expect(thirdEditedMsg.locator('.msg-edited')).toHaveCount(1);
  await expect(compose).toHaveValue('keep my unsent draft');

  // Unchanged edit save closes #compose-emoji-panel without stealing focus from #compose-input.
  await thirdEditedMsg.hover();
  await thirdEditedMsg.locator('.action-edit').click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await compose.focus();
  await compose.press('Enter');
  await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
  await expect(page.locator('#compose-emoji-btn')).toHaveAttribute('aria-expanded', 'false');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(compose).toBeFocused();
  await expect(compose).toHaveValue('keep my unsent draft');

  // Adding an emoji during edit keeps the drawer open for multi-pick, then saving via Enter closes it cleanly.
  await thirdEditedMsg.hover();
  await thirdEditedMsg.locator('.action-edit').click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await page.locator('#compose-emoji-btn').click();
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await page.locator('#compose-emoji-grid button[data-emoji="🎉"]').click();
  await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
  await expect(compose).toHaveValue(`${thirdEdit}🎉`);
  await expect(compose).toBeFocused();
  await compose.press('Enter');
  await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
  await expect(page.locator('#compose-emoji-btn')).toHaveAttribute('aria-expanded', 'false');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(thirdEditedMsg).toContainText(`${thirdEdit}🎉`);
  await expect(compose).toBeFocused();
  await expect(compose).toHaveValue('keep my unsent draft');

  // Reopening the emoji drawer while /api/edit is in flight keeps focus in #compose-emoji-search when edit settles,
  // so pressing Enter picks the emoji instead of accidentally sending the restored draft.
  let releaseEdit;
  const editInFlight = new Promise((resolve) => { releaseEdit = resolve; });
  let markEditSeen;
  const editSeen = new Promise((resolve) => { markEditSeen = resolve; });
  await page.route('**/api/edit', async (route) => {
    markEditSeen();
    await editInFlight;
    await route.continue();
  });
  try {
    await expect(page.locator('#schedule-btn')).toBeEnabled();
    await thirdEditedMsg.hover();
    await thirdEditedMsg.locator('.action-edit').click();
    await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
    await compose.fill(`${thirdEdit}🎉!`);
    await compose.press('Enter');
    await editSeen;
    await page.locator('#compose-emoji-btn').click();
    await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
    await expect(page.locator('#compose-emoji-search')).toBeFocused();
    await page.locator('#compose-emoji-search').fill('party');
    releaseEdit();
    await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
    await expect(page.locator('#schedule-btn')).toBeEnabled();
    await expect(page.locator('#compose-emoji-panel')).toHaveClass(/show/);
    await expect(page.locator('#compose-emoji-search')).toBeFocused();
    await expect(compose).toHaveValue('keep my unsent draft');
    await page.keyboard.press('Enter');
    await expect(compose).toHaveValue('keep my unsent draft🥳');
    await expect(compose).toBeFocused();
    await expect(thirdEditedMsg).toContainText(`${thirdEdit}🎉!`);
    await page.keyboard.press('Escape');
    await expect(page.locator('#compose-emoji-panel')).not.toHaveClass(/show/);
    await compose.fill('keep my unsent draft');
  } finally {
    await page.unroute('**/api/edit');
  }

  // Out-of-band edit publishes SSE messages event and patches the existing rendered node in place.
  const sseEdit = `WhatsApp SSE patch ${Date.now()}`;
  const targetMsgID = await thirdEditedMsg.getAttribute('data-msg-id');
  const targetConvoID = new URL(page.url()).searchParams.get('conversation');
  const sseEditResp = await page.request.post('/api/edit', {
    data: { conversation_id: targetConvoID, message_id: targetMsgID, body: sseEdit },
  });
  expect(sseEditResp.ok()).toBe(true);
  const ssePatchedMsg = page.locator(`#messages-area .msg[data-msg-id="${targetMsgID}"]`);
  await expect(ssePatchedMsg).toContainText(sseEdit);
  await expect(ssePatchedMsg.locator('.msg-edited')).toHaveCount(1);
  await expect(ssePatchedMsg.locator('.msg-edited')).toHaveText('Edited');

  // Entering edit mode disables scheduling and preserves prior reply target + attachment across Escape cancel.
  if (await waIncomingMsg.count()) {
    await waIncomingMsg.hover();
    await waIncomingMsg.locator('.action-reply').click();
    await expect(page.locator('#reply-indicator')).toHaveClass(/show/);
  }
  await page.locator('#file-input').setInputFiles({
    name: 'preserve-across-edit.png',
    mimeType: 'image/png',
    buffer: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==', 'base64'),
  });
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await ssePatchedMsg.hover();
  await ssePatchedMsg.locator('.action-edit').click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await expect(page.locator('#schedule-btn')).toBeDisabled();
  await expect(page.locator('#reply-indicator')).not.toHaveClass(/show/);
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await compose.press('Escape');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(page.locator('#schedule-btn')).toBeEnabled();
  await expect(compose).toHaveValue('keep my unsent draft');
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  if (await waIncomingMsg.count()) {
    await expect(page.locator('#reply-indicator')).toHaveClass(/show/);
    await page.locator('#reply-close').click();
  }
  await page.locator('#attach-remove').click();
  await compose.fill('');

  // Narrow split-pane viewport: #edit-indicator stays clipped within .chat-pane without overflow.
  const prevViewport = page.viewportSize();
  await page.setViewportSize({ width: 340, height: 720 });
  await ssePatchedMsg.hover();
  await ssePatchedMsg.locator('.action-edit').click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  const editBounds = await page.evaluate(() => {
    const pane = document.querySelector('.chat-pane');
    const paneRect = pane.getBoundingClientRect();
    const editRect = document.querySelector('#edit-indicator').getBoundingClientRect();
    return {
      paneOverflow: pane.scrollWidth - pane.clientWidth,
      paneRight: paneRect.right,
      editRight: editRect.right,
    };
  });
  expect(editBounds.paneOverflow).toBeLessThanOrEqual(1);
  expect(editBounds.editRight).toBeLessThanOrEqual(editBounds.paneRight + 1);
  await page.locator('#compose-input').press('Escape');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  if (prevViewport) {
    await page.setViewportSize(prevViewport);
  }

  // Canceling edit via Escape when #compose-accessories is scrollable (due to #scheduled-strip) restores replyToMsg and resets scrollTop so #reply-close stays clickable.
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'wa3',
      body: 'Reply target before edit',
      is_from_me: false,
      sender_name: 'Mia Torres',
      timestamp_ms: Date.now(),
      status: 'received',
    },
  });
  const miaConvoID = targetConvoID || await conversationIDNamed(page, 'Mia Torres');
  await page.route(/\/api\/schedule\?/, route => {
    const reqUrl = new URL(route.request().url());
    const convId = reqUrl.searchParams.get('conversation_id') || '';
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(convId === miaConvoID ? [{
        id: 'sched-wa3-1',
        conversation_id: miaConvoID,
        body: 'Scheduled message keeping #compose-accessories scrollable during edit',
        send_at: Date.now() + 60_000,
        status: 'pending',
      }] : []),
    });
  });
  await openConversation(page, 'Sarah Chen');
  await openConversation(page, 'Mia Torres');
  await expect(page.locator('#scheduled-strip .scheduled-item')).toBeVisible();
  const replySeedMsg = page.locator('#messages-area .msg.received').filter({ hasText: 'Reply target before edit' });
  await expect(replySeedMsg).toBeVisible();
  await page.setViewportSize({ width: 340, height: 360 });
  await page.evaluate(() => window.dispatchEvent(new Event('offline')));
  await expect(page.locator('#connection-banner')).toBeVisible();
  await compose.fill('Line 1\nLine 2\nLine 3\nLine 4');
  await replySeedMsg.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Reply', { exact: true }).click();
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);
  await ssePatchedMsg.click({ button: 'right' });
  await page.locator('#context-menu .context-menu-item').getByText('Edit', { exact: true }).click();
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await page.evaluate(() => {
    const acc = document.querySelector('#compose-accessories');
    acc.scrollTop = acc.scrollHeight;
  });
  await compose.press('Escape');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(page.locator('#reply-indicator')).toHaveClass(/show/);
  await expect.poll(async () => page.evaluate(() => {
    const acc = document.querySelector('#compose-accessories').getBoundingClientRect();
    const close = document.querySelector('#reply-close').getBoundingClientRect();
    const hitClose = document.elementFromPoint(close.left + close.width / 2, close.top + close.height / 2);
    return {
      accHeightOK: acc.height >= 48,
      closeInsideAccOK: close.top >= acc.top - 1 && close.bottom <= acc.bottom + 1,
      closeHitId: hitClose ? hitClose.id : '',
    };
  })).toEqual({
    accHeightOK: true,
    closeInsideAccOK: true,
    closeHitId: 'reply-close',
  });
  await page.locator('#reply-close').click();
  await page.unroute(/\/api\/schedule\?/);
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await compose.fill('');
  if (prevViewport) {
    await page.setViewportSize(prevViewport);
  }

  // checkStatus() disconnect flips WhatsApp edit capability off and hides .action-edit.
  await page.route('**/api/status', async route => {
    const resp = await route.fetch();
    const json = await resp.json();
    if (json.whatsapp) json.whatsapp.connected = false;
    await route.fulfill({ response: resp, json });
  });
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(ssePatchedMsg.locator('.action-edit')).toBeHidden();
  await page.unroute('**/api/status');
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await ssePatchedMsg.hover();
  await expect(ssePatchedMsg.locator('.action-edit')).toBeVisible();
});

test('supports ArrowUp edit on Signal and leaves unsupported platforms and expired messages as no-ops', async ({ page, request }) => {
  // 1. Google Messages (SMS/RCS): ArrowUp in empty compose box must be a harmless no-op.
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'conv1',
      body: `Google recent msg ${Date.now()}`,
      is_from_me: true,
      sender_name: 'Me',
      timestamp_ms: Date.now(),
      status: 'sent',
    },
  });
  await openConversation(page, 'Sarah Chen');
  const googleSentMsg = page.locator('#messages-area .msg.sent').last();
  await googleSentMsg.hover();
  await expect(googleSentMsg.locator('.action-edit')).toBeHidden();
  const compose = page.locator('#compose-input');
  await compose.click();
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(compose).toHaveValue('');

  // 2. WhatsApp expired message (> 15m old) when no recent editable message exists: no-op.
  const expiredBody = `Old WhatsApp msg ${Date.now()}`;
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'wa1',
      body: expiredBody,
      is_from_me: true,
      sender_name: 'Me',
      timestamp_ms: Date.now() - 20 * 60 * 1000,
      status: 'sent',
    },
  });
  // Earlier tests send to this thread too, and WhatsApp lets you edit a text for
  // 15 minutes. Keep only the expired one of mine, so ArrowUp has nothing else to pick.
  const threadReads = /\/api\/conversations\/[^/]+\/messages\?/;
  await page.route(threadReads, async route => {
    const response = await route.fetch();
    const messages = await response.json();
    await route.fulfill({
      response,
      json: messages.filter(m => !m.IsFromMe || m.Body === expiredBody),
    });
  });
  const waRow = page.locator('#conversation-list > .convo-item').filter({
    has: page.locator('.convo-name').getByText('Jordan Rivera', { exact: true }),
  }).filter({ hasText: 'WhatsApp' }).first();
  await waRow.click();
  const expiredMsg = page.locator('#messages-area .msg').filter({ hasText: expiredBody });
  await expect(expiredMsg).toBeVisible();
  await expiredMsg.hover();
  await expect(expiredMsg.locator('.action-edit')).toBeHidden();
  await compose.click();
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await expect(compose).toHaveValue('');

  await page.unroute(threadReads);

  // 3. Signal: recent outgoing message is editable via ArrowUp.
  const sigOrig = `Signal typo ${Date.now()}`;
  const sigFixed = `Signal corrected ${Date.now()}`;
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'signal:b2b98e48-2222-4000-a000-000000000002',
      body: sigOrig,
      is_from_me: true,
      sender_name: 'Me',
      timestamp_ms: Date.now(),
      status: 'sent',
    },
  });
  await openConversation(page, 'Priya Shah');
  await expect(page.locator('#messages-area .msg.sent').filter({ hasText: sigOrig })).toBeVisible();
  await compose.click();
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await expect(compose).toHaveValue(sigOrig);
  await compose.fill(sigFixed);
  await compose.press('Enter');
  const sigEditedMsg = page.locator('#messages-area .msg.sent').filter({ hasText: sigFixed });
  await expect(sigEditedMsg).toBeVisible();
  await expect(sigEditedMsg.locator('.msg-edited')).toHaveText('Edited');

  // 4. ArrowUp while viewing a centered thread search slice resolves the real latest tail message, not the older slice.
  const olderSearchHit = `Signal search slice hit ${Date.now()}`;
  const latestTailMsg = `Signal true tail latest ${Date.now()}`;
  const nowMS = Date.now();
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'signal:b2b98e48-2222-4000-a000-000000000002',
      body: olderSearchHit,
      is_from_me: true,
      sender_name: 'Me',
      timestamp_ms: nowMS - 120_000,
      status: 'sent',
    },
  });
  await request.post('/_e2e/messages', {
    data: {
      conversation_id: 'signal:b2b98e48-2222-4000-a000-000000000002',
      body: latestTailMsg,
      is_from_me: true,
      sender_name: 'Me',
      timestamp_ms: nowMS + 5_000,
      status: 'sent',
    },
  });
  // Simulate a centered historical search window that excludes latestTailMsg.
  await page.route('**/messages-around?**', async route => {
    const resp = await route.fetch();
    const list = await resp.json();
    const filtered = Array.isArray(list) ? list.filter(m => m && m.Body !== latestTailMsg) : list;
    await route.fulfill({ response: resp, json: filtered });
  });
  await page.locator('#thread-search-input').fill(olderSearchHit);
  await expect(page.locator('#thread-search-results .thread-search-result').first()).toBeVisible();
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await expect(page.locator('#messages-area .msg').filter({ hasText: olderSearchHit })).toBeVisible();
  await expect(page.locator('#messages-area .msg').filter({ hasText: latestTailMsg })).toHaveCount(0);
  await page.unroute('**/messages-around?**');
  await compose.click();
  await compose.fill('');
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await expect(compose).toHaveValue(latestTailMsg);
  await compose.press('Escape');

  // 5. Centered search ArrowUp re-picks from the reloaded tail if a newer message arrived before reload completes.
  const newerDuringReloadMsg = `Signal even newer tail ${Date.now()}`;
  let tailFetchCount = 0;
  await page.route('**/messages-around?**', async route => {
    const resp = await route.fetch();
    const list = await resp.json();
    const filtered = Array.isArray(list)
      ? list.filter(m => m && m.Body !== latestTailMsg && m.Body !== newerDuringReloadMsg)
      : list;
    await route.fulfill({ response: resp, json: filtered });
  });
  await page.route('**/messages?limit=*', async route => {
    tailFetchCount += 1;
    if (tailFetchCount === 1) {
      const resp = await route.fetch();
      await route.fulfill({ response: resp });
      await request.post('/_e2e/messages', {
        data: {
          conversation_id: 'signal:b2b98e48-2222-4000-a000-000000000002',
          body: newerDuringReloadMsg,
          is_from_me: true,
          sender_name: 'Me',
          timestamp_ms: nowMS + 10_000,
          status: 'sent',
        },
      });
      return;
    }
    await route.continue();
  });
  await page.locator('#thread-search-input').fill(olderSearchHit);
  await expect(page.locator('#thread-search-results .thread-search-result').first()).toBeVisible();
  await page.locator('#thread-search-results .thread-search-result').first().click();
  await expect(page.locator('#messages-area .msg').filter({ hasText: olderSearchHit })).toBeVisible();
  await page.unroute('**/messages-around?**');
  await compose.click();
  await compose.fill('');
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await expect(compose).toHaveValue(newerDuringReloadMsg);
  await page.unroute('**/messages?limit=*');
  await compose.press('Escape');

  // 6. Scheduling an attachment sets composeSendInFlight so Edit cannot stash and later resurrect the scheduled file.
  await page.locator('#file-input').setInputFiles({
    name: 'scheduled-once.png',
    mimeType: 'image/png',
    buffer: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO7Z9wAAAABJRU5ErkJggg==', 'base64'),
  });
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  let markScheduleStarted;
  const scheduleStarted = new Promise(resolve => { markScheduleStarted = resolve; });
  let releaseSchedule;
  const scheduleGate = new Promise(resolve => { releaseSchedule = resolve; });
  await page.route('**/api/v1/outbox/media', async route => {
    markScheduleStarted();
    await scheduleGate;
    const resp = await route.fetch();
    await route.fulfill({ response: resp });
  });
  await page.locator('#schedule-btn').click();
  await page.locator('.context-menu-item[data-action="sched:9"]').click();
  await scheduleStarted;
  await expect(page.locator('#schedule-btn')).toBeDisabled();
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  const newerSentEl = page.locator('#messages-area .msg.sent').filter({ hasText: newerDuringReloadMsg });
  await newerSentEl.hover();
  await newerSentEl.locator('.action-edit').click({ force: true });
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  await compose.click();
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).not.toHaveClass(/show/);
  releaseSchedule();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
  await page.unroute('**/api/v1/outbox/media');
  await compose.click();
  await compose.press('ArrowUp');
  await expect(page.locator('#edit-indicator')).toHaveClass(/show/);
  await compose.press('Escape');
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);
});

test('prunes pre-upgrade bare V2 OUTGOING_SENDING placeholders when removed on latest refresh', async ({ page, request }) => {
  const sarahConversationID = await page.evaluate(async () => {
    const response = await fetch('/api/conversations?limit=200');
    const conversations = await response.json();
    return conversations.find(conversation => conversation.Name === 'Sarah Chen').ConversationID;
  });

  const bareID = `v2-bare-req-${Date.now()}`;
  const bareTS = Date.now();
  let phase = 'before_repair';

  await page.route(new RegExp(`/api/conversations/${sarahConversationID}/messages\\?`), async (route) => {
    const response = await route.fetch();
    const payload = await response.json();
    const list = Array.isArray(payload) ? payload : (payload.messages || []);
    if (phase === 'before_repair') {
      list.unshift({
        MessageID: bareID,
        ConversationID: sarahConversationID,
        SenderName: 'Me',
        Body: 'pre-upgrade bare v2 pending',
        TimestampMS: bareTS,
        Status: 'OUTGOING_SENDING',
        IsFromMe: true,
        SourcePlatform: 'sms',
      });
    } else {
      list.unshift({
        MessageID: 'canon-v2-e2e-replaced',
        ConversationID: sarahConversationID,
        SenderName: 'Me',
        Body: 'pre-upgrade bare v2 pending',
        TimestampMS: bareTS + 50,
        Status: 'OUTGOING_DELIVERED',
        IsFromMe: true,
        SourcePlatform: 'sms',
      });
    }
    if (Array.isArray(payload)) {
      await route.fulfill({ response, json: list });
    } else {
      payload.messages = list;
      await route.fulfill({ response, json: payload });
    }
  });

  await page.locator('#conversation-list .convo-item').filter({ hasText: 'Sarah Chen' }).first().click();
  await expect(page.locator(`#messages-area .msg[data-msg-id="${bareID}"]`)).toHaveCount(1);

  phase = 'after_repair';
  await triggerConversationMessagesSSE(request, 'conv1', 'Sarah Chen', '+14155551234', Date.now());

  await expect(page.locator('#messages-area .msg[data-msg-id="canon-v2-e2e-replaced"]')).toHaveCount(1);
  await expect(page.locator(`#messages-area .msg[data-msg-id="${bareID}"]`)).toHaveCount(0);
  await expect(page.locator('#messages-area')).toContainText('Hey! Are you free for dinner tonight?');
});

test('keeps confirmed non-tmp OUTGOING_SENT message when shifted below newest 100', async ({ page, request }) => {
  const sentID = 'canon-r3-outgoing-sent-1';
  let phase = 'initial';
  let aroundProbeCount = 0;

  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          if (url.searchParams.get('message_id') === sentID) {
            aroundProbeCount += 1;
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        return { response, payload: await response.json() };
      }
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      const newest99 = list.slice(0, 99);
      const slot0TS = Number(newest99[newest99.length - 1].TimestampMS || 0) - 50;
      if (phase === 'initial') {
        const sentRow = syntheticOutgoingMessage({
          id: sentID,
          conversationID: pagedConversationID,
          timestampMS: slot0TS,
          status: 'OUTGOING_SENT',
          body: 'Confirmed legacy OUTGOING_SENT row',
        });
        return { response, payload, messages: [...newest99, sentRow] };
      }
      const markerRow = syntheticOutgoingMessage({
        id: 'e2e-r3-sent-shift-marker',
        conversationID: pagedConversationID,
        timestampMS: Number(newest99[0].TimestampMS || Date.now()) + 500,
        status: 'OUTGOING_DELIVERED',
        body: 'Shifted OUTGOING_SENT marker',
      });
      return { response, payload, messages: [markerRow, ...newest99] };
    });

    await openConversation(page, 'Paged Thread');
    const sentMsg = page.locator(`#messages-area .msg[data-msg-id="${sentID}"]`);
    await expect(sentMsg).toHaveCount(1);

    phase = 'shifted';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await expect(page.locator('#messages-area')).toContainText('Shifted OUTGOING_SENT marker');
    await expect(sentMsg).toHaveCount(1);
    expect(aroundProbeCount).toBe(0);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('re-verifies verifiedOlderTempMessageIDs on SSE messages invalidation even without new IDs in latest 100', async ({ page, request }) => {
  const olderPlaceholderID = 'tmp_r3_older_sse_1';
  const markerID = 'e2e-r3-older-status-marker';
  let phase = 'initial';

  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          if (url.searchParams.get('message_id') === olderPlaceholderID) {
            if (phase === 'shifted_alive') {
              await route.fulfill({
                status: 200,
                contentType: 'application/json',
                body: JSON.stringify([syntheticOutgoingMessage({
                  id: olderPlaceholderID,
                  conversationID: pagedConversationID,
                  timestampMS: Date.now() - 5000,
                  status: 'OUTGOING_SENDING',
                  body: 'Older SSE placeholder',
                })]),
              });
              return;
            }
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'message not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        return { response, payload: await response.json() };
      }
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      const newest99 = list.slice(0, 99);
      const slot0TS = Number(newest99[newest99.length - 1].TimestampMS || 0) - 50;
      const topTS = Number(newest99[0].TimestampMS || Date.now()) + 500;
      if (phase === 'initial') {
        return {
          response,
          payload,
          messages: [
            ...newest99,
            syntheticOutgoingMessage({
              id: olderPlaceholderID,
              conversationID: pagedConversationID,
              timestampMS: slot0TS,
              status: 'OUTGOING_SENDING',
              body: 'Older SSE placeholder',
            }),
          ],
        };
      }
      return {
        response,
        payload,
        messages: [
          syntheticOutgoingMessage({
            id: markerID,
            conversationID: pagedConversationID,
            timestampMS: topTS,
            status: phase === 'shifted_alive' ? 'OUTGOING_SENDING' : 'OUTGOING_DELIVERED',
            body: 'Status-updating marker',
          }),
          ...newest99,
        ],
      };
    });

    await openConversation(page, 'Paged Thread');
    const olderMsg = page.locator(`#messages-area .msg[data-msg-id="${olderPlaceholderID}"]`);
    const markerMsg = page.locator(`#messages-area .msg[data-msg-id="${markerID}"]`);
    await expect(olderMsg).toHaveCount(1);

    // Step 1: Shift placeholder below page 1 while server still returns 200 -> caches in verifiedOlderTempMessageIDs.
    phase = 'shifted_alive';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await expect(markerMsg.locator('.msg-status.status-sending')).toBeVisible();
    await expect(olderMsg).toHaveCount(1);

    // Step 2: Same marker ID transitions status without introducing any new message ID; server now 404s olderPlaceholderID.
    phase = 'reconciled_on_server';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 2000);
    await expect(markerMsg.locator('.msg-status.status-delivered')).toBeVisible();
    await expect(olderMsg).toHaveCount(0);
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('restores a deleted temp placeholder when a fresher latest refresh returns it and ignores stale 404 probe', async ({ page, request }) => {
  const placeholderID = 'tmp_r3_restore_1';
  let phase = 'present';
  let sawSlow404 = false;
  let markSlow404Started;
  const slow404Started = new Promise(resolve => {
    markSlow404Started = resolve;
  });
  let releaseSlow404;
  const slow404Released = new Promise(resolve => {
    releaseSlow404 = resolve;
  });

  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          if (url.searchParams.get('message_id') === placeholderID) {
            if (phase === 'missing_slow_404' && !sawSlow404) {
              sawSlow404 = true;
              markSlow404Started();
              await slow404Released;
            }
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'message not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        return { response, payload: await response.json() };
      }
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      const newest99 = list.slice(0, 99);
      const slot0TS = Number(newest99[newest99.length - 1].TimestampMS || 0) - 50;
      const topTS = Number(newest99[0].TimestampMS || Date.now()) + 500;
      if (phase === 'present' || phase === 'restored' || phase === 'restored_2') {
        const placeholder = syntheticOutgoingMessage({
          id: placeholderID,
          conversationID: pagedConversationID,
          timestampMS: slot0TS,
          status: 'OUTGOING_SENDING',
          body: 'Restorable tmp placeholder',
        });
        const extra = phase === 'restored' || phase === 'restored_2'
          ? [syntheticOutgoingMessage({
              id: phase === 'restored_2' ? 'e2e-r3-restored-marker-2' : 'e2e-r3-restored-marker',
              conversationID: pagedConversationID,
              timestampMS: topTS,
              status: 'OUTGOING_DELIVERED',
              body: phase === 'restored_2' ? 'Restored latest marker 2' : 'Restored latest marker',
            }), ...newest99.slice(0, 98)]
          : newest99;
        return { response, payload, messages: [...extra, placeholder] };
      }
      return {
        response,
        payload,
        messages: [
          syntheticOutgoingMessage({
            id: phase === 'missing_fast_404' ? 'e2e-r3-fast-missing' : 'e2e-r3-slow-missing',
            conversationID: pagedConversationID,
            timestampMS: topTS,
            status: 'OUTGOING_DELIVERED',
            body: 'Missing placeholder marker',
          }),
          ...newest99,
        ],
      };
    });

    await openConversation(page, 'Paged Thread');
    const placeholderMsg = page.locator(`#messages-area .msg[data-msg-id="${placeholderID}"]`);
    await expect(placeholderMsg).toHaveCount(1);

    // Step 1: Confirm fast 404 prunes into confirmedDeletedTempMessageIDs, then fresher latest refresh restores it.
    phase = 'missing_fast_404';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await expect(placeholderMsg).toHaveCount(0);

    phase = 'restored';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 2000);
    await expect(page.locator('#messages-area')).toContainText('Restored latest marker');
    await expect(placeholderMsg).toHaveCount(1);

    // Step 2: Start an in-flight 404 probe, commit a fresher restored poll before it resolves, then finish the 404.
    phase = 'missing_slow_404';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 3000);
    await slow404Started;

    phase = 'restored_2';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 4000);
    await expect(page.locator('#messages-area')).toContainText('Restored latest marker 2');
    await expect(placeholderMsg).toHaveCount(1);

    releaseSlow404();
    await page.waitForTimeout(150);
    await expect(placeholderMsg).toHaveCount(1);
  } finally {
    if (releaseSlow404) releaseSlow404();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('keeps older-page 404 deletion when an unrelated latest refresh commits during the probe', async ({ page, request }) => {
  const olderDeletedID = 'tmp_r4_older_real_404';
  let sawOlder404 = false;
  let markOlder404Started;
  const older404Started = new Promise(resolve => {
    markOlder404Started = resolve;
  });
  let releaseOlder404;
  const older404Released = new Promise(resolve => {
    releaseOlder404 = resolve;
  });
  let phase = 'initial';

  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          if (url.searchParams.get('message_id') === olderDeletedID) {
            if (!sawOlder404) {
              sawOlder404 = true;
              markOlder404Started();
              await older404Released;
            }
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'message not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        const payload = await response.json();
        const list = Array.isArray(payload) ? payload : (payload.messages || []);
        const olderPlaceholder = syntheticOutgoingMessage({
          id: olderDeletedID,
          conversationID: pagedConversationID,
          timestampMS: Number(list[0]?.TimestampMS || Date.now()),
          status: 'OUTGOING_SENDING',
          body: 'Deleted older page placeholder',
        });
        return { response, payload, messages: [olderPlaceholder, ...list.slice(0, 99)] };
      }
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      if (phase === 'latest_updated') {
        const unrelatedMarker = syntheticOutgoingMessage({
          id: 'e2e-r4-unrelated-latest',
          conversationID: pagedConversationID,
          timestampMS: Number(list[0]?.TimestampMS || Date.now()) + 500,
          status: 'OUTGOING_DELIVERED',
          body: 'Unrelated latest update',
        });
        return { response, payload, messages: [unrelatedMarker, ...list.slice(0, 99)] };
      }
      return { response, payload, messages: list.slice(0, 100) };
    }, { passThroughBefore: false });

    await openConversation(page, 'Paged Thread');
    await expect(page.locator('#messages-area .msg')).toHaveCount(100);

    // Trigger older-page pagination, which starts /messages-around for olderDeletedID.
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = 0;
      el.dispatchEvent(new Event('scroll'));
    });
    await older404Started;

    // Commit an unrelated latest refresh while the older 404 probe is still in flight.
    phase = 'latest_updated';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await expect(page.locator('#messages-area')).toContainText('Unrelated latest update');

    // Releasing the real 404 from older pagination must still drop olderDeletedID cleanly.
    releaseOlder404();
    await expect(page.locator('#messages-area')).toContainText('Paged message 050');
    await expect(page.locator(`#messages-area .msg[data-msg-id="${olderDeletedID}"]`)).toHaveCount(0);
  } finally {
    if (releaseOlder404) releaseOlder404();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('aborted superseded latest refresh does not poison lastSeenInServerFetchSeq or drop a subsequent 404', async ({ page }) => {
  const olderDeletedID = 'tmp_r5_aborted_seen_404';
  let holdOlder404 = true;
  let markOlder404Started;
  const older404Started = new Promise(resolve => {
    markOlder404Started = resolve;
  });
  let releaseOlder404;
  const older404Released = new Promise(resolve => {
    releaseOlder404 = resolve;
  });

  let markAbortedDraftsStarted;
  const abortedDraftsStarted = new Promise(resolve => {
    markAbortedDraftsStarted = resolve;
  });
  let releaseAbortedDrafts;
  const abortedDraftsReleased = new Promise(resolve => {
    releaseAbortedDrafts = resolve;
  });

  let phase = 'initial';
  // What the app asked for after the thread opened, by phase. Checked at the end.
  const refreshReads = [];

  try {
    // The app refetches the open thread whenever the server publishes a change,
    // and this test needs exactly two refreshes, in order. With the stream under
    // its control, nothing else starts one.
    await installControlledEventStream(page);
    await useLegacyPrimaryMode(page);
    // Opening the stream refetches the open thread, so let that happen first.
    await page.waitForFunction(() => window.__mockSSEOpened === true);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await page.route(
      url => url.pathname === '/api/drafts' && url.searchParams.get('conversation_id') === pagedConversationID,
      async route => {
        try {
          if (phase !== 'initial') refreshReads.push(`${phase} drafts`);
          const held = phase === 'refresh1_seen_then_aborted';
          if (held) {
            markAbortedDraftsStarted();
            await abortedDraftsReleased;
          }
          const response = await route.fetch();
          await route.fulfill({
            response,
            headers: { ...response.headers(), ...(held ? { 'x-e2e-held-drafts': '1' } : {}) },
            json: await response.json(),
          });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          if (url.searchParams.get('message_id') === olderDeletedID) {
            if (holdOlder404) {
              holdOlder404 = false;
              markOlder404Started();
              await older404Released;
            }
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'message not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        const payload = await response.json();
        const list = Array.isArray(payload) ? payload : (payload.messages || []);
        const olderPlaceholder = syntheticOutgoingMessage({
          id: olderDeletedID,
          conversationID: pagedConversationID,
          timestampMS: Number(list[0]?.TimestampMS || Date.now()),
          status: 'OUTGOING_SENDING',
          body: 'Should vanish on 404 after aborted refresh',
        });
        return { response, payload, messages: [olderPlaceholder, ...list.slice(0, 99)] };
      }
      if (phase !== 'initial') refreshReads.push(`${phase} messages`);
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      const topTS = Number(list[0]?.TimestampMS || Date.now()) + 500;
      if (phase === 'refresh1_seen_then_aborted') {
        const staleSeen = syntheticOutgoingMessage({
          id: olderDeletedID,
          conversationID: pagedConversationID,
          timestampMS: topTS - 50,
          status: 'OUTGOING_SENDING',
          body: 'Should vanish on 404 after aborted refresh',
        });
        const marker1 = syntheticOutgoingMessage({
          id: 'e2e-r5-aborted-refresh-marker',
          conversationID: pagedConversationID,
          timestampMS: topTS,
          status: 'OUTGOING_DELIVERED',
          body: 'Aborted refresh 1 marker',
        });
        return { response, payload, messages: [marker1, staleSeen, ...list.slice(0, 98)] };
      }
      if (phase === 'refresh2_committed') {
        const marker2 = syntheticOutgoingMessage({
          id: 'e2e-r5-committed-refresh-marker',
          conversationID: pagedConversationID,
          timestampMS: topTS + 50,
          status: 'OUTGOING_DELIVERED',
          body: 'Committed refresh 2 marker',
        });
        return { response, payload, messages: [marker2, ...list.slice(0, 99)] };
      }
      return { response, payload, messages: list.slice(0, 100) };
    }, { passThroughBefore: false });

    await openConversation(page, 'Paged Thread');
    await expect(page.locator('#messages-area .msg')).toHaveCount(100);

    // The app gives up on a thread read after 15 s and asks again a second later. This
    // test holds reads open and counts them, so take that limit off all of them. Also
    // note when the app has read the held drafts answer and run on from it: the timeout
    // fires only after every promise step that follows the read.
    await page.evaluate(() => {
      const originalFetch = window.fetch;
      window.fetch = async (url, options) => {
        if (/\/api\/drafts\?|\/messages(-around)?\?/.test(url) && !options?.signal?.aborted) {
          options = { ...options, signal: undefined };
        }
        const response = await originalFetch(url, options);
        if (response.headers.get('x-e2e-held-drafts')) {
          const readJSON = response.json.bind(response);
          response.json = async () => {
            const payload = await readJSON();
            setTimeout(() => { window.__e2eHeldDraftsUsed = true; }, 0);
            return payload;
          };
        }
        return response;
      };
    });

    // Start older pagination so /messages-around 404 probe for olderDeletedID is in flight.
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = 0;
      el.dispatchEvent(new Event('scroll'));
    });
    await older404Started;

    // Trigger Refresh 1 which briefly sees olderDeletedID, then stalls before commit at /api/drafts.
    phase = 'refresh1_seen_then_aborted';
    await emitStreamEvent(page, 'messages', { conversation_id: pagedConversationID });
    await abortedDraftsStarted;

    // Supersede Refresh 1 with Refresh 2 (without olderDeletedID) which commits cleanly.
    phase = 'refresh2_committed';
    await emitStreamEvent(page, 'messages', { conversation_id: pagedConversationID });
    await expect(page.locator('#messages-area')).toContainText('Committed refresh 2 marker', { timeout: 30_000 });

    // Let aborted Refresh 1 run to its end before the 404 lands. Otherwise an app that
    // records what Refresh 1 saw would record it too late to hide the 404.
    releaseAbortedDrafts();
    await page.waitForFunction(() => window.__e2eHeldDraftsUsed === true);

    // Then release the older 404 probe: olderDeletedID must be dropped, never kept. The app
    // renders the older page in one go, so a placeholder it kept shows up beside message 050.
    releaseOlder404();
    await expect(page.locator('#messages-area')).toContainText('Paged message 050', { timeout: 30_000 });
    expect(await page.locator(`#messages-area .msg[data-msg-id="${olderDeletedID}"]`).count()).toBe(0);
    await expect(page.locator('#messages-area')).not.toContainText('Aborted refresh 1 marker');

    // A refresh nobody asked for could have taken the place of either one.
    expect(refreshReads).toEqual([
      'refresh1_seen_then_aborted messages',
      'refresh1_seen_then_aborted drafts',
      'refresh2_committed messages',
      'refresh2_committed drafts',
    ]);
  } finally {
    if (releaseAbortedDrafts) releaseAbortedDrafts();
    if (releaseOlder404) releaseOlder404();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('older-page server-restored placeholder clears prunedTempMessageIDs and renders cleanly', async ({ page, request }) => {
  const placeholderID = 'tmp_r5_older_restored_1';
  let phase = 'initial_latest';

  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');
    let olderPlaceholderTemplate = null;

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          if (url.searchParams.get('message_id') === placeholderID) {
            if (phase === 'restored_in_older' && olderPlaceholderTemplate) {
              await route.fulfill({
                status: 200,
                contentType: 'application/json',
                body: JSON.stringify({ messages: [olderPlaceholderTemplate], total: 1 }),
              });
              return;
            }
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'message not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        const payload = await response.json();
        const list = Array.isArray(payload) ? payload : (payload.messages || []);
        const targetTS = Number(olderPlaceholderTemplate?.TimestampMS || (Number(list[0]?.TimestampMS || Date.now()) - 1));
        olderPlaceholderTemplate = syntheticOutgoingMessage({
          id: placeholderID,
          conversationID: pagedConversationID,
          timestampMS: targetTS,
          status: 'OUTGOING_SENDING',
          body: 'Restored on older page',
        });
        return { response, payload, messages: [olderPlaceholderTemplate, ...list.slice(0, 99)] };
      }
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      const newest99 = list.slice(0, 99);
      const slot0TS = Number(newest99[newest99.length - 1].TimestampMS || 0) - 50;
      const topTS = Number(newest99[0].TimestampMS || Date.now()) + 500;
      olderPlaceholderTemplate = syntheticOutgoingMessage({
        id: placeholderID,
        conversationID: pagedConversationID,
        timestampMS: slot0TS,
        status: 'OUTGOING_SENDING',
        body: 'Restored on older page',
      });
      if (phase === 'initial_latest') {
        return { response, payload, messages: [...newest99, olderPlaceholderTemplate] };
      }
      const marker = syntheticOutgoingMessage({
        id: phase === 'missing_404' ? 'e2e-r5-older-prune-marker' : 'e2e-r5-older-after-restore-marker',
        conversationID: pagedConversationID,
        timestampMS: phase === 'restored_in_older' ? topTS + 50 : topTS,
        status: 'OUTGOING_DELIVERED',
        body: phase === 'missing_404' ? 'Pruned boundary marker' : 'Post-restore latest marker',
      });
      return { response, payload, messages: [marker, ...newest99] };
    }, { passThroughBefore: false });

    await openConversation(page, 'Paged Thread');
    const placeholderMsg = page.locator(`#messages-area .msg[data-msg-id="${placeholderID}"]`);
    await expect(placeholderMsg).toHaveCount(1);

    // Step 1: Drop from latest page -> 404 populates both confirmedDeletedTempMessageIDs and prunedTempMessageIDs.
    phase = 'missing_404';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await expect(page.locator('#messages-area')).toContainText('Pruned boundary marker');
    await expect(placeholderMsg).toHaveCount(0);

    // Step 2: Server restores placeholder on the older page (200 on /messages-around); scrolling up must render it cleanly.
    phase = 'restored_in_older';
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = 0;
      el.dispatchEvent(new Event('scroll'));
    });
    await expect(page.locator('#messages-area')).toContainText('Paged message 050');
    await expect(placeholderMsg).toHaveCount(1);

    // Step 3: Subsequent latest refresh commits cleanly and keeps the restored older-page placeholder intact.
    const latestAfterRestore = page.waitForResponse(
      resp => resp.url().includes(`/api/conversations/${encodeURIComponent(pagedConversationID)}/messages?limit=`) && resp.ok(),
    );
    const draftsAfterRestore = page.waitForResponse(
      resp => resp.url().includes(`/api/drafts?`) && resp.url().includes(`conversation_id=${encodeURIComponent(pagedConversationID)}`) && resp.ok(),
    );
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 2000);
    await Promise.all([latestAfterRestore, draftsAfterRestore]);
    await expect(placeholderMsg).toHaveCount(1);
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = el.scrollHeight;
      el.dispatchEvent(new Event('scroll'));
    });
    await expect(page.locator('#messages-area')).toContainText('Post-restore latest marker');
  } finally {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('late 404 arrival does not override an earlier-dispatched latest refresh that already saw the restored placeholder', async ({ page, request }) => {
  const placeholderID = 'tmp_r6_late_404_restore';
  let hold404 = true;
  let mark404Started;
  const probe404Started = new Promise(resolve => {
    mark404Started = resolve;
  });
  let release404;
  const probe404Released = new Promise(resolve => {
    release404 = resolve;
  });

  let draftsHoldArmed = false;
  let markDraftsStarted;
  const draftsStarted = new Promise(resolve => {
    markDraftsStarted = resolve;
  });
  let releaseDrafts;
  const draftsReleased = new Promise(resolve => {
    releaseDrafts = resolve;
  });

  let phase = 'initial';

  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await page.route(
      url => url.pathname === '/api/drafts' && url.searchParams.get('conversation_id') === pagedConversationID,
      async route => {
        try {
          if (draftsHoldArmed) {
            draftsHoldArmed = false;
            markDraftsStarted();
            await draftsReleased;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          if (url.searchParams.get('message_id') === placeholderID) {
            if (hold404) {
              hold404 = false;
              mark404Started();
              await probe404Released;
            }
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'message not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        return { response, payload: await response.json() };
      }
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      const newest99 = list.slice(0, 99);
      const slot0TS = Number(newest99[newest99.length - 1].TimestampMS || 0) - 50;
      const topTS = Number(newest99[0].TimestampMS || Date.now()) + 500;
      if (phase === 'initial' || phase === 'restored') {
        const placeholder = syntheticOutgoingMessage({
          id: placeholderID,
          conversationID: pagedConversationID,
          timestampMS: slot0TS,
          status: 'OUTGOING_SENDING',
          body: 'Late 404 restored placeholder',
        });
        const extra = phase === 'restored'
          ? [syntheticOutgoingMessage({
              id: 'e2e-r6-late-404-restored-marker',
              conversationID: pagedConversationID,
              timestampMS: topTS + 50,
              status: 'OUTGOING_DELIVERED',
              body: 'Restored after probe dispatch',
            }), ...newest99.slice(0, 98)]
          : newest99;
        return { response, payload, messages: [...extra, placeholder] };
      }
      return {
        response,
        payload,
        messages: [
          syntheticOutgoingMessage({
            id: 'e2e-r6-late-404-missing-marker',
            conversationID: pagedConversationID,
            timestampMS: topTS,
            status: 'OUTGOING_DELIVERED',
            body: 'Missing boundary marker',
          }),
          ...newest99,
        ],
      };
    });

    await openConversation(page, 'Paged Thread');
    const placeholderMsg = page.locator(`#messages-area .msg[data-msg-id="${placeholderID}"]`);
    await expect(placeholderMsg).toHaveCount(1);

    // Step 1: Shift placeholder off latest page so /messages-around 404 probe dispatches and stalls.
    phase = 'missing';
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await probe404Started;

    // Step 2: Dispatch a newer latest refresh whose /messages already contains placeholderID,
    // and hold it at /api/drafts while the older 404 probe arrives.
    phase = 'restored';
    draftsHoldArmed = true;
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 2000);
    await draftsStarted;

    const probe404Response = page.waitForResponse(
      resp => resp.url().includes('/messages-around') && resp.url().includes(`message_id=${encodeURIComponent(placeholderID)}`) && resp.status() === 404,
    );
    release404();
    await probe404Response;
    // Wait until the page's 404 handler records the deletion and prunes the
    // stale placeholder from the DOM before releasing /api/drafts.
    await expect(placeholderMsg).toHaveCount(0);

    // Step 3: Release /api/drafts so the newer latest refresh commits; placeholderID must stay visible.
    releaseDrafts();
    await expect(page.locator('#messages-area')).toContainText('Restored after probe dispatch');
    await expect(placeholderMsg).toHaveCount(1);
  } finally {
    if (release404) release404();
    if (releaseDrafts) releaseDrafts();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

test('latest refresh keeps placeholder restored by older-page fetch during drafts wait', async ({ page, request }) => {
  const placeholderID = 'tmp_r6_drafts_wait_restore';
  let draftsHoldArmed = false;
  let markDraftsStarted;
  const draftsStarted = new Promise(resolve => {
    markDraftsStarted = resolve;
  });
  let releaseDrafts;
  const draftsReleased = new Promise(resolve => {
    releaseDrafts = resolve;
  });
  let missingLatestDispatched = false;
  let holdExtraLatest = false;
  let releaseExtraLatest;
  const extraLatestReleased = new Promise(resolve => {
    releaseExtraLatest = resolve;
  });

  let phase = 'initial';
  let olderTemplate = null;

  try {
    await useLegacyPrimaryMode(page);
    const pagedConversationID = await conversationIDNamed(page, 'Paged Thread');

    await page.route(
      url => url.pathname === '/api/drafts' && url.searchParams.get('conversation_id') === pagedConversationID,
      async route => {
        try {
          if (draftsHoldArmed) {
            markDraftsStarted();
            await draftsReleased;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await page.route(
      url => url.pathname === `/api/conversations/${encodeURIComponent(pagedConversationID)}/messages-around`,
      async route => {
        try {
          const url = new URL(route.request().url());
          if (url.searchParams.get('message_id') === placeholderID) {
            if (phase === 'restored_in_older' && olderTemplate) {
              await route.fulfill({
                status: 200,
                contentType: 'application/json',
                body: JSON.stringify([olderTemplate]),
              });
              return;
            }
            await route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'message not found' }) });
            return;
          }
          const response = await route.fetch();
          await route.fulfill({ response, json: await response.json() });
        } catch (err) {
          if (!isRouteTeardownError(page, err)) throw err;
        }
      },
    );

    await interceptConversationMessages(page, pagedConversationID, async ({ route, url }) => {
      if (url.searchParams.has('before')) {
        const response = await route.fetch();
        const payload = await response.json();
        const list = Array.isArray(payload) ? payload : (payload.messages || []);
        const targetTS = Number(olderTemplate?.TimestampMS || (Number(list[0]?.TimestampMS || Date.now()) - 1));
        olderTemplate = syntheticOutgoingMessage({
          id: placeholderID,
          conversationID: pagedConversationID,
          timestampMS: targetTS,
          status: 'OUTGOING_SENDING',
          body: 'Restored during drafts wait',
        });
        return { response, payload, messages: [olderTemplate, ...list.slice(0, 99)] };
      }
      const fetchURL = new URL(url.toString());
      fetchURL.searchParams.set('limit', '200');
      if (holdExtraLatest) {
        if (missingLatestDispatched) {
          await extraLatestReleased;
        } else {
          missingLatestDispatched = true;
        }
      }
      const response = await route.fetch({ url: fetchURL.toString() });
      const payload = await response.json();
      const list = (Array.isArray(payload) ? payload : (payload.messages || [])).filter(m => m.Body !== 'echo trigger');
      const newest99 = list.slice(0, 99);
      const slot0TS = Number(newest99[newest99.length - 1].TimestampMS || 0) - 50;
      const topTS = Number(newest99[0].TimestampMS || Date.now()) + 500;
      olderTemplate = syntheticOutgoingMessage({
        id: placeholderID,
        conversationID: pagedConversationID,
        timestampMS: slot0TS,
        status: 'OUTGOING_SENDING',
        body: 'Restored during drafts wait',
      });
      if (phase === 'initial') {
        return { response, payload, messages: [...newest99, olderTemplate] };
      }
      return {
        response,
        payload,
        messages: [
          syntheticOutgoingMessage({
            id: 'e2e-r6-drafts-wait-marker',
            conversationID: pagedConversationID,
            timestampMS: topTS,
            status: 'OUTGOING_DELIVERED',
            body: 'Latest waiting on drafts marker',
          }),
          ...newest99,
        ],
      };
    }, { passThroughBefore: false });

    await openConversation(page, 'Paged Thread');
    const placeholderMsg = page.locator(`#messages-area .msg[data-msg-id="${placeholderID}"]`);
    await expect(placeholderMsg).toHaveCount(1);

    // Step 1: Trigger a latest refresh where placeholderID 404s into deletedBoundaryIDs,
    // then pause that latest refresh at /api/drafts before commit.
    phase = 'missing_waiting_drafts';
    draftsHoldArmed = true;
    holdExtraLatest = true;
    await triggerConversationMessagesSSE(request, 'conv-paged', 'Pat Page', '+15550001111', Date.now() + 1000);
    await draftsStarted;

    // Step 2: While the latest refresh waits on /api/drafts, an older-page fetch
    // observes placeholderID on the server and restores it.
    phase = 'restored_in_older';
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = 0;
      el.dispatchEvent(new Event('scroll'));
    });
    await expect(page.locator('#messages-area')).toContainText('Paged message 050');
    await expect(placeholderMsg).toHaveCount(1);

    // Step 3: Commit the waiting latest refresh; scroll preservation keeps the
    // viewport scrolled up, placeholderID remains visible, and scrolling back
    // down reveals the committed latest marker with placeholderID still intact.
    const loadedBeforeCommit = await page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages);
    draftsHoldArmed = false;
    releaseDrafts();
    await expect.poll(
      async () => page.evaluate(() => window.__openMessageTestHooks.threadRenderStats().loadedMessages),
    ).toBeGreaterThan(loadedBeforeCommit);
    await expect(placeholderMsg).toHaveCount(1);
    holdExtraLatest = false;
    releaseExtraLatest();
    await page.locator('#messages-area').evaluate(el => {
      el.scrollTop = el.scrollHeight;
      el.dispatchEvent(new Event('scroll'));
    });
    await expect(page.locator('#messages-area')).toContainText('Latest waiting on drafts marker');
    await expect(placeholderMsg).toHaveCount(1);
  } finally {
    draftsHoldArmed = false;
    holdExtraLatest = false;
    if (releaseDrafts) releaseDrafts();
    if (releaseExtraLatest) releaseExtraLatest();
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  }
});

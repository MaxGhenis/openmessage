const { test, expect } = require('@playwright/test');

const at = Date.now() - 60_000;
const conversation = (id, name, number, protocol, extra = {}) => ({
  ConversationID: id, Name: name, IsGroup: false, Participants: JSON.stringify([{ name, number }]),
  LastMessageTS: at, last_message_preview: `Preview of ${id}`, UnreadCount: 0, source_platform: 'sms',
  ...(protocol ? { display_protocol: protocol } : {}), ...extra,
});
const row = (page, name) => page.locator('#conversation-list .convo-item').filter({ hasText: name }).first();
const headerSource = page => page.locator('#chat-header-source');
const tab = (page, id) => headerSource(page).locator(`.chat-route-tab[data-route-id="${id}"]`);

// Serves app.conversations as the list and app.found as every search. Each
// thread holds one message and a notice that agrees with the conversation's
// label, unless app.notices has another. app.hold can keep a thread loading.
async function serve(page, app) {
  await page.route(/\/api\/conversations\?/, route => route.fulfill({ json: app.conversations }));
  await page.route(/\/api\/search\?/, route => route.fulfill({ json: app.found || [] }));
  await page.route(/\/api\/conversations\/[^/]+\/messages\?/, async route => {
    const id = decodeURIComponent(new URL(route.request().url()).pathname.split('/')[3]);
    if (app.hold && app.hold[id]) await app.hold[id];
    const { display_protocol: listed } = [...app.conversations, ...(app.found || [])].find(c => c.ConversationID === id);
    const label = (app.notices && app.notices[id]) || listed;
    const message = { ConversationID: id, SenderName: 'Someone', source_platform: 'sms' };
    await route.fulfill({ json: [
      { ...message, MessageID: `${id}-text`, Body: `Hello from ${id}`, TimestampMS: at, Status: 'INCOMING_COMPLETE' },
      { ...message, MessageID: `${id}-notice`, Body: 'A notice', TimestampMS: at - 1, Status: `TOMBSTONE_PROTOCOL_SWITCH_TO_${label === 'RCS' ? 'RCS' : 'TEXT'}` },
    ] });
  });
  await page.goto('/');
}

// Any new message makes the page fetch the list again.
async function refreshList(request) {
  const response = await request.post('/_e2e/messages', { data: { body: 'A new message', conversation_id: 'conv1' } });
  expect(response.ok()).toBeTruthy();
}

test('a conversation never opens with the label of the one before it', async ({ page }) => {
  const release = {};
  const hold = {};
  for (const id of ['bob', 'cy']) hold[id] = new Promise(resolve => { release[id] = resolve; });
  await serve(page, { hold, conversations: [
    conversation('ann', 'Ann Lee', '+14155550101', 'RCS'),
    conversation('bob', 'Bob Ray', '+14155550102', ''),
    conversation('cy', 'Cy Fox', '+14155550103', 'RCS'),
  ] });
  const expectLabel = async (name, label) => {
    await expect(page.locator('#chat-header-name')).toHaveText(name);
    await expect(headerSource(page)).toHaveText(label);
    await expect(page.locator('#chat-header-avatar .platform-chip')).toHaveText(label);
    await expect(row(page, name).locator('.platform-chip').first()).toHaveText(label);
  };
  await row(page, 'Ann Lee').click();
  await expect(page.locator('#messages-area')).toContainText('Hello from ann');
  await expectLabel('Ann Lee', 'RCS');

  for (const [id, name, label] of [['bob', 'Bob Ray', 'SMS'], ['cy', 'Cy Fox', 'RCS']]) {
    await row(page, name).click();
    await expect(page.locator('#messages-area')).toContainText('Loading messages');
    await expectLabel(name, label);
    release[id]();
    await expect(page.locator('#messages-area')).toContainText(`Hello from ${id}`);
    await expectLabel(name, label);
  }
});

test('an open conversation follows its label in the list, not the notices in its thread', async ({ page, request }) => {
  const person = label => [conversation('di', 'Di Orr', '+14155550108', label)];
  const app = { conversations: person('Text'), notices: { di: 'RCS' } };
  await serve(page, app);
  await row(page, 'Di Orr').click();
  await expect(page.locator('#messages-area')).toContainText('Hello from di');
  await expect(headerSource(page)).toHaveText('SMS');
  app.conversations = person('RCS');
  app.notices.di = 'Text';
  await refreshList(request);
  await expect(headerSource(page)).toHaveText('RCS');
});

test('a conversation that only a search finds keeps its own tab beside the person\'s others', async ({ page }) => {
  const person = { unified_id: 'person-cara' };
  await serve(page, {
    conversations: [
      conversation('cara-wa', 'Cara Diaz', '+14155550104', '', { ...person, source_platform: 'whatsapp' }),
      conversation('cara-sms', 'Cara Diaz', '+14155550105', 'Text', person),
    ],
    found: [conversation('cara-rcs', 'Cara Diaz', '+14155550104', 'RCS', { ...person, preview: 'An old message' })],
  });
  await expect(row(page, 'Cara Diaz')).toBeVisible();
  await page.locator('#search-input').fill('Cara');
  await row(page, 'An old message').click();
  await expect(page.locator('#messages-area')).toContainText('Hello from cara-rcs');
  await expect(headerSource(page).locator('.chat-route-tab')).toHaveCount(3);
  await expect(tab(page, 'cara-rcs')).toHaveClass(/active/);
  await expect(tab(page, 'cara-rcs')).toContainText('RCS');
  await expect(tab(page, 'cara-sms')).toContainText('SMS');
  await expect(tab(page, 'cara-wa')).toContainText('WhatsApp');
});

test('New Message shows the label of each conversation it finds', async ({ page }) => {
  await serve(page, { conversations: [
    conversation('dan-google', 'Dan Kim', '+14155550106', 'RCS'),
    conversation('dan-wa', 'Dan Kim', '+14155550106', '', { source_platform: 'whatsapp' }),
  ] });
  await expect(row(page, 'Dan Kim')).toBeVisible();
  await page.locator('#new-msg-btn').click();
  await page.locator('#new-msg-phone').fill('+14155550106');
  await expect(page.locator('#new-msg-routes .platform-chip')).toHaveText(['RCS', 'WhatsApp']);
});

test('a conversation opened from New Message takes its label from the list', async ({ page, request }) => {
  const person = label => [conversation('gil', 'Gil Roe', '+14155550110', label)];
  const app = { conversations: person('') };
  await serve(page, app);
  await expect(row(page, 'Gil Roe')).toBeVisible();
  await page.locator('#new-msg-btn').click();
  await page.locator('#new-msg-phone').fill('+14155550110');
  const route = page.locator('#new-msg-routes .route-switch-btn');
  await expect(route.locator('.platform-chip')).toHaveText('SMS');
  // The list learns the label while the dialog still holds the conversation without one.
  app.conversations = person('RCS');
  await refreshList(request);
  await expect(row(page, 'Gil Roe').locator('.platform-chip').first()).toHaveText('RCS');
  await route.click();
  await expect(page.locator('#messages-area')).toContainText('Hello from gil');
  await expect(headerSource(page)).toHaveText('RCS');
});

test('a read-only conversation names the route to reply on by its label', async ({ page }) => {
  const person = { unified_id: 'person-fay' };
  await page.route(/\/api\/drafts\?conversation_id=fay-chat/, route => route.fulfill({ json: [
    { DraftID: 'fay-draft', ConversationID: 'fay-chat', Body: 'A draft', CreatedAt: at },
  ] }));
  await serve(page, { conversations: [
    conversation('fay-google', 'Fay Hall', '+14155550107', 'RCS', person),
    conversation('fay-chat', 'Fay Hall', '+14155550107', '', { ...person, source_platform: 'gchat' }),
  ] });
  await row(page, 'Fay Hall').click();
  await tab(page, 'fay-chat').click();
  await expect(page.locator('#compose-input')).toHaveAttribute('placeholder', 'Open the RCS route to reply');
  await expect(page.locator('.draft-send-btn')).toHaveAttribute('title', 'Open the RCS route to send drafts from OpenMessage.');
});

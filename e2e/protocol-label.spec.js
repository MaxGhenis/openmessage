const { test, expect } = require('@playwright/test');

function buildConvo({
  id,
  name,
  number,
  sourcePlatform = 'sms',
  displayProtocol = '',
  lastMessageTS = 1739000000000,
  preview = 'Hello there',
  unifiedID = '',
} = {}) {
  const convo = {
    ConversationID: id,
    Name: name,
    IsGroup: false,
    Participants: JSON.stringify([{ name, number }]),
    LastMessageTS: lastMessageTS,
    LastMessagePreview: preview,
    UnreadCount: 0,
    source_platform: sourcePlatform,
  };
  if (displayProtocol) convo.display_protocol = displayProtocol;
  if (unifiedID) convo.unified_id = unifiedID;
  return convo;
}

async function setupProtocolLabelRoutes(
  page,
  { conversations, messagesByConvo, searchResults = [], onBeforeMessagesFulfill = null, onConversationsRequest = null }
) {
  await page.route('**/api/conversations?*', async route => {
    if (onConversationsRequest) {
      onConversationsRequest();
    }
    const payload = typeof conversations === 'function' ? conversations() : conversations;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(payload),
    });
  });
  await page.route('**/api/conversations/*/messages?*', async route => {
    const url = new URL(route.request().url());
    const match = url.pathname.match(/\/api\/conversations\/([^/]+)\/messages/);
    const convoID = match ? decodeURIComponent(match[1]) : '';
    if (onBeforeMessagesFulfill) {
      await onBeforeMessagesFulfill(convoID);
    }
    const msgs = (messagesByConvo && messagesByConvo[convoID]) || [];
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(msgs),
    });
  });
  await page.route('**/api/drafts?*', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: '[]',
    });
  });
  await page.route('**/api/search?*', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(searchResults),
    });
  });
}

test('switching from a tombstone-RCS thread to Google Text never leaks RCS to avatar, header, or search results', async ({ page }) => {
  const convRcsTombstone = buildConvo({
    id: 'conv-tomb-rcs',
    name: 'Alice Tombstone',
    number: '+14155550101',
    sourcePlatform: 'sms',
    displayProtocol: '',
    lastMessageTS: 1739000300000,
    preview: 'Hey Alice',
  });
  const convText = buildConvo({
    id: 'conv-google-text',
    name: 'Bob Text',
    number: '+14155550102',
    sourcePlatform: 'sms',
    displayProtocol: 'Text',
    lastMessageTS: 1739000200000,
    preview: 'Hey Bob',
  });
  const convBlankText = buildConvo({
    id: 'conv-blank-text',
    name: 'Cara Blank',
    number: '+14155550103',
    sourcePlatform: 'sms',
    displayProtocol: '',
    lastMessageTS: 1739000100000,
    preview: 'Hey Cara',
  });

  // Delay Bob Text's messages briefly so we also observe the synchronous
  // selectConversation render before loadMessages resolves (main's bug window).
  let releaseBobMessages;
  const bobMessagesGate = new Promise(resolve => {
    releaseBobMessages = resolve;
  });
  let bobMessagesHoldOnce = true;

  await setupProtocolLabelRoutes(page, {
    conversations: [convRcsTombstone, convText, convBlankText],
    messagesByConvo: {
      'conv-tomb-rcs': [
        {
          MessageID: 'm-alice-1',
          ConversationID: 'conv-tomb-rcs',
          Body: 'Hey Alice',
          TimestampMS: 1739000300000,
          Status: 'READ',
          SourcePlatform: 'sms',
        },
        {
          MessageID: 'm-alice-tomb',
          ConversationID: 'conv-tomb-rcs',
          Body: 'RCS chat with Alice',
          TimestampMS: 1739000290000,
          Status: 'TOMBSTONE_PROTOCOL_SWITCH_RCS',
          SourcePlatform: 'sms',
        },
      ],
      'conv-google-text': [
        {
          MessageID: 'm-bob-1',
          ConversationID: 'conv-google-text',
          Body: 'Hey Bob',
          TimestampMS: 1739000200000,
          Status: 'READ',
          SourcePlatform: 'sms',
        },
      ],
      'conv-blank-text': [
        {
          MessageID: 'm-cara-1',
          ConversationID: 'conv-blank-text',
          Body: 'Hey Cara',
          TimestampMS: 1739000100000,
          Status: 'READ',
          SourcePlatform: 'sms',
        },
      ],
    },
    searchResults: [
      {
        ConversationID: 'conv-tomb-rcs',
        Name: 'Alice Tombstone',
        Participants: convRcsTombstone.Participants,
        LastMessageTS: convRcsTombstone.LastMessageTS,
        source_platform: 'sms',
        preview: 'Search match: Alice',
      },
    ],
    onBeforeMessagesFulfill: async convoID => {
      if (convoID === 'conv-google-text' && bobMessagesHoldOnce) {
        bobMessagesHoldOnce = false;
        await bobMessagesGate;
      }
    },
  });

  await page.goto('/');

  // 1. Open Alice (blank DisplayProtocol, RCS tombstone).
  await page.locator('#conversation-list .convo-name').getByText('Alice Tombstone', { exact: true }).click();
  await expect(page.locator('#chat-header-name')).toHaveText('Alice Tombstone');
  await expect(page.locator('#chat-header-source')).toContainText('RCS');
  await expect(page.locator('#chat-header-avatar .platform-chip')).toHaveText('RCS');

  // 2. While Alice is open, search for Alice: wait for the debounced search result
  // (distinct preview) and verify it keeps SMS rather than inheriting activeProtocolDetail.
  await page.locator('#search-input').fill('Alice');
  const searchRow = page.locator('#conversation-list .convo-item').filter({ hasText: 'Search match: Alice' }).first();
  await expect(searchRow).toBeVisible();
  await expect(searchRow.locator('.avatar-platform-stack .platform-chip')).toHaveText('SMS');
  await expect(searchRow.locator('.avatar-platform-stack .platform-chip')).not.toHaveText('RCS');

  // Clear search so normal sidebar list returns.
  await page.locator('#search-input').fill('');
  const aliceSidebarRow = page.locator('#conversation-list .convo-item').filter({ hasText: 'Hey Alice' }).first();
  await expect(aliceSidebarRow).toBeVisible();
  await expect(aliceSidebarRow.locator('.avatar-platform-stack .platform-chip')).toHaveText('SMS');

  // 3. Switch to Bob (explicit Text): even before Bob's messages finish loading,
  // header avatar and header badge must immediately be SMS, never Alice's RCS.
  await page.locator('#conversation-list .convo-name').getByText('Bob Text', { exact: true }).click();
  await expect(page.locator('#chat-header-name')).toHaveText('Bob Text');
  await expect(page.locator('#chat-header-avatar .platform-chip')).toHaveText('SMS');
  await expect(page.locator('#chat-header-avatar .platform-chip')).toHaveClass(/platform-chip--sms/);
  await expect(page.locator('#chat-header-source')).toContainText('SMS');
  await expect(page.locator('#chat-header-source')).not.toContainText('RCS');

  releaseBobMessages();
  await expect(page.locator('#messages-area')).toContainText('Hey Bob');
  await expect(page.locator('#chat-header-avatar .platform-chip')).toHaveText('SMS');
  await expect(page.locator('#chat-header-source')).toContainText('SMS');

  // 4. Re-open Alice (tombstone RCS), then switch to Cara (blank DisplayProtocol, no tombstone).
  await page.locator('#conversation-list .convo-name').getByText('Alice Tombstone', { exact: true }).click();
  await expect(page.locator('#chat-header-source')).toContainText('RCS');
  await page.locator('#conversation-list .convo-name').getByText('Cara Blank', { exact: true }).click();
  await expect(page.locator('#chat-header-name')).toHaveText('Cara Blank');
  await expect(page.locator('#chat-header-avatar .platform-chip')).toHaveText('SMS');
  await expect(page.locator('#chat-header-source')).toContainText('SMS');
});

test('explicit display_protocol wins over conflicting tombstones and tombstones never leak to linked routes', async ({ page }) => {
  const convExplicitText = buildConvo({
    id: 'conv-explicit-text',
    name: 'Dana ExplicitText',
    number: '+14155550104',
    sourcePlatform: 'sms',
    displayProtocol: 'Text',
    lastMessageTS: 1739000400000,
    preview: 'Explicit Text message',
  });
  const convExplicitRCS = buildConvo({
    id: 'conv-explicit-rcs',
    name: 'Eli ExplicitRCS',
    number: '+14155550105',
    sourcePlatform: 'sms',
    displayProtocol: 'RCS',
    lastMessageTS: 1739000300000,
    preview: 'Explicit RCS message',
  });
  const convFrankPrimary = buildConvo({
    id: 'conv-frank-sms-1',
    name: 'Frank Linked',
    number: '+14155550106',
    sourcePlatform: 'sms',
    displayProtocol: '',
    lastMessageTS: 1739000200000,
    preview: 'Frank primary SMS',
    unifiedID: 'person-frank',
  });
  const convFrankSiblingSMS = buildConvo({
    id: 'conv-frank-sms-2',
    name: 'Frank Linked',
    number: '+14155550106',
    sourcePlatform: 'sms',
    displayProtocol: '',
    lastMessageTS: 1739000150000,
    preview: 'Frank sibling SMS',
    unifiedID: 'person-frank',
  });
  const convFrankWA = buildConvo({
    id: 'conv-frank-wa',
    name: 'Frank Linked',
    number: '+14155550106',
    sourcePlatform: 'whatsapp',
    displayProtocol: '',
    lastMessageTS: 1739000100000,
    preview: 'Frank WhatsApp',
    unifiedID: 'person-frank',
  });

  await setupProtocolLabelRoutes(page, {
    conversations: [convExplicitText, convExplicitRCS, convFrankPrimary, convFrankSiblingSMS, convFrankWA],
    messagesByConvo: {
      'conv-explicit-text': [
        {
          MessageID: 'm-dana-1',
          ConversationID: 'conv-explicit-text',
          Body: 'Explicit Text message',
          TimestampMS: 1739000400000,
          Status: 'READ',
          SourcePlatform: 'sms',
        },
        {
          MessageID: 'm-dana-tomb',
          ConversationID: 'conv-explicit-text',
          Body: 'Old RCS tombstone',
          TimestampMS: 1739000390000,
          Status: 'TOMBSTONE_PROTOCOL_SWITCH_RCS',
          SourcePlatform: 'sms',
        },
      ],
      'conv-explicit-rcs': [
        {
          MessageID: 'm-eli-1',
          ConversationID: 'conv-explicit-rcs',
          Body: 'Explicit RCS message',
          TimestampMS: 1739000300000,
          Status: 'READ',
          SourcePlatform: 'sms',
        },
        {
          MessageID: 'm-eli-tomb',
          ConversationID: 'conv-explicit-rcs',
          Body: 'Old Text tombstone',
          TimestampMS: 1739000290000,
          Status: 'TOMBSTONE_PROTOCOL_SWITCH_TEXT',
          SourcePlatform: 'sms',
        },
      ],
      'conv-frank-sms-1': [
        {
          MessageID: 'm-frank-1',
          ConversationID: 'conv-frank-sms-1',
          Body: 'Frank primary SMS',
          TimestampMS: 1739000200000,
          Status: 'READ',
          SourcePlatform: 'sms',
        },
        {
          MessageID: 'm-frank-tomb-enc',
          ConversationID: 'conv-frank-sms-1',
          Body: 'Messages are end-to-end encrypted',
          TimestampMS: 1739000195000,
          Status: 'TOMBSTONE_ENCRYPTED',
          SourcePlatform: 'sms',
        },
        {
          MessageID: 'm-frank-tomb',
          ConversationID: 'conv-frank-sms-1',
          Body: 'RCS chat with Frank',
          TimestampMS: 1739000190000,
          Status: 'TOMBSTONE_PROTOCOL_SWITCH_RCS',
          SourcePlatform: 'sms',
        },
      ],
    },
  });

  await page.goto('/');

  // 1. Explicit Text beats RCS tombstone everywhere.
  await page.locator('#conversation-list .convo-name').getByText('Dana ExplicitText', { exact: true }).click();
  await expect(page.locator('#messages-area')).toContainText('Explicit Text message');
  await expect(page.locator('#chat-header-source')).toContainText('SMS');
  await expect(page.locator('#chat-header-source')).not.toContainText('RCS');
  await expect(page.locator('#chat-header-avatar .platform-chip')).toHaveText('SMS');
  await page.locator('#chat-header-name').click();
  await expect(page.locator('#contact-popover .contact-popover-routes .platform-chip')).toHaveText('SMS');
  await page.locator('#chat-header-name').click();

  // 2. Explicit RCS beats Text tombstone everywhere.
  await page.locator('#conversation-list .convo-name').getByText('Eli ExplicitRCS', { exact: true }).click();
  await expect(page.locator('#messages-area')).toContainText('Explicit RCS message');
  await expect(page.locator('#chat-header-source')).toContainText('RCS');
  await expect(page.locator('#chat-header-source')).not.toContainText('SMS');
  await expect(page.locator('#chat-header-avatar .platform-chip')).toHaveText('RCS');
  await page.locator('#chat-header-name').click();
  await expect(page.locator('#contact-popover .contact-popover-routes .platform-chip')).toHaveText('RCS');
  await page.locator('#chat-header-name').click();

  // 3. Blank DisplayProtocol + RCS tombstone fills ONLY the open route tab, never the linked SMS sibling.
  await page.locator('#conversation-list .convo-name').getByText('Frank Linked', { exact: true }).first().click();
  await expect(page.locator('#messages-area')).toContainText('Frank primary SMS');
  const activeTab = page.locator('#chat-header-source .chat-route-tab[data-route-id="conv-frank-sms-1"]');
  const siblingTab = page.locator('#chat-header-source .chat-route-tab[data-route-id="conv-frank-sms-2"]');
  const waTab = page.locator('#chat-header-source .chat-route-tab[data-route-id="conv-frank-wa"]');
  await expect(activeTab).toContainText('RCS');
  await expect(siblingTab).toContainText('SMS');
  await expect(siblingTab).not.toContainText('RCS');
  await expect(waTab).toContainText('WhatsApp');
  await page.locator('#chat-header-name').click();
  await expect(page.locator('#contact-popover .contact-popover-routes .platform-chip')).toHaveText(['SMS', 'RCS', 'WhatsApp']);
  await page.locator('#chat-header-name').click();
});

test('uncached search result keeps its own protocol label instead of being replaced by a cached sibling', async ({ page }) => {
  const cachedWA = buildConvo({
    id: 'grace-wa',
    name: 'Grace Uncached',
    number: '+14155550107',
    sourcePlatform: 'whatsapp',
    displayProtocol: '',
    lastMessageTS: 1739000100000,
    preview: 'Grace on WhatsApp',
    unifiedID: 'person-grace',
  });
  const cachedSignal = buildConvo({
    id: 'grace-signal',
    name: 'Grace Uncached',
    number: '+14155550107',
    sourcePlatform: 'signal',
    displayProtocol: '',
    lastMessageTS: 1739000080000,
    preview: 'Grace on Signal',
    unifiedID: 'person-grace',
  });
  let currentConversations = [cachedWA];

  await setupProtocolLabelRoutes(page, {
    conversations: () => currentConversations,
    messagesByConvo: {
      'grace-rcs': [
        {
          MessageID: 'm-grace-rcs-1',
          ConversationID: 'grace-rcs',
          Body: 'Archived RCS message',
          TimestampMS: 1739000050000,
          Status: 'READ',
          SourcePlatform: 'sms',
        },
      ],
    },
    searchResults: [
      {
        ConversationID: 'grace-rcs',
        Name: 'Grace Uncached',
        Participants: cachedWA.Participants,
        LastMessageTS: 1739000050000,
        source_platform: 'sms',
        display_protocol: 'RCS',
        unified_id: 'person-grace',
        preview: 'Archived RCS message',
      },
    ],
  });

  await page.goto('/');

  await page.locator('#search-input').fill('Grace');
  const searchRow = page.locator('#conversation-list .convo-item').filter({ hasText: 'Archived RCS message' }).first();
  await expect(searchRow).toBeVisible();
  await expect(searchRow.locator('.avatar-platform-stack .platform-chip--rcs')).toHaveText('RCS');

  await searchRow.click();
  await expect(page.locator('#messages-area')).toContainText('Archived RCS message');
  await expect(page.locator('#chat-header-source .chat-route-tab[data-route-id="grace-rcs"]')).toContainText('RCS');
  await expect(page.locator('#chat-header-source .chat-route-tab[data-route-id="grace-rcs"]')).toHaveClass(/active/);
  await expect(page.locator('#chat-header-source .chat-route-tab[data-route-id="grace-wa"]')).toContainText('WhatsApp');
  await expect(page.locator('#chat-header-avatar .platform-chip--rcs')).toHaveText('RCS');

  // Background conversation refresh adds a new sibling while uncached grace-rcs
  // remains active and absent from /api/conversations: header routes/avatar update
  // without dropping grace-rcs or its RCS label.
  currentConversations = [cachedWA, cachedSignal];
  await page.evaluate(() => window.dispatchEvent(new Event('online')));
  await expect(page.locator('#chat-header-source .chat-route-tab[data-route-id="grace-signal"]')).toContainText('Signal');
  await expect(page.locator('#chat-header-source .chat-route-tab[data-route-id="grace-rcs"]')).toContainText('RCS');
  await expect(page.locator('#chat-header-source .chat-route-tab[data-route-id="grace-rcs"]')).toHaveClass(/active/);
  await expect(page.locator('#chat-header-avatar .platform-chip--rcs')).toHaveText('RCS');
  await expect(page.locator('#chat-header-avatar .platform-chip--signal')).toHaveCount(1);
});

test('open thread updates stored protocol on newer tombstone even while search holds back list refreshes', async ({ page }) => {
  const convIrisSMS = buildConvo({
    id: 'conv-iris-sms',
    name: 'Iris SearchRefresh',
    number: '+14155550109',
    sourcePlatform: 'sms',
    displayProtocol: 'Text',
    lastMessageTS: 1739000200000,
    preview: 'Iris SMS msg',
    unifiedID: 'person-iris',
  });
  const convIrisWA = buildConvo({
    id: 'conv-iris-wa',
    name: 'Iris SearchRefresh',
    number: '+14155550109',
    sourcePlatform: 'whatsapp',
    lastMessageTS: 1739000100000,
    preview: 'Iris WA msg',
    unifiedID: 'person-iris',
  });
  const convOther = buildConvo({
    id: 'conv-other-search',
    name: 'Other Person',
    number: '+14155550110',
    sourcePlatform: 'sms',
    lastMessageTS: 1739000050000,
    preview: 'Other msg',
  });

  const messagesByConvo = {
    'conv-iris-sms': [
      {
        MessageID: 'm-iris-1',
        ConversationID: 'conv-iris-sms',
        Body: 'Iris SMS msg',
        TimestampMS: 1739000200000,
        Status: 'READ',
        SourcePlatform: 'sms',
      },
      {
        MessageID: 'm-iris-tomb-1',
        ConversationID: 'conv-iris-sms',
        Body: 'Switched to Text',
        TimestampMS: 1739000190000,
        Status: 'TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT',
        SourcePlatform: 'sms',
      },
    ],
  };

  let conversationsFetchCount = 0;
  await setupProtocolLabelRoutes(page, {
    conversations: [convIrisSMS, convIrisWA, convOther],
    messagesByConvo,
    searchResults: [
      {
        ConversationID: 'conv-other-search',
        Name: 'Other Person',
        Participants: convOther.Participants,
        LastMessageTS: convOther.LastMessageTS,
        source_platform: 'sms',
        preview: 'Search match: Other',
      },
    ],
    onConversationsRequest: () => {
      conversationsFetchCount += 1;
    },
  });

  await page.goto('/');

  await page.locator('#conversation-list .convo-name').getByText('Iris SearchRefresh', { exact: true }).first().click();
  await expect(page.locator('#messages-area')).toContainText('Iris SMS msg');
  const smsTab = page.locator('#chat-header-source .chat-route-tab[data-route-id="conv-iris-sms"]');
  await expect(smsTab).toContainText('SMS');
  await expect(page.locator('#chat-header-avatar .platform-chip--sms')).toHaveText('SMS');

  // Activate sidebar search so scheduleConversationsRefresh defers list refreshes.
  await page.locator('#search-input').fill('Other');
  await expect(page.locator('#conversation-list .convo-item').filter({ hasText: 'Search match: Other' })).toBeVisible();
  const fetchCountDuringSearch = conversationsFetchCount;

  // Thread refresh delivers a newer RCS tombstone while /api/conversations stays suppressed.
  messagesByConvo['conv-iris-sms'] = [
    {
      MessageID: 'm-iris-2',
      ConversationID: 'conv-iris-sms',
      Body: 'Iris now on RCS',
      TimestampMS: 1739000310000,
      Status: 'READ',
      SourcePlatform: 'sms',
    },
    {
      MessageID: 'm-iris-tomb-2',
      ConversationID: 'conv-iris-sms',
      Body: 'Switched to RCS',
      TimestampMS: 1739000300000,
      Status: 'TOMBSTONE_PROTOCOL_SWITCH_TO_RCS',
      SourcePlatform: 'sms',
    },
    ...messagesByConvo['conv-iris-sms'],
  ];
  await page.evaluate(() => {
    window.__openMessageTestHooks.scheduleConversationsRefresh(0);
    window.__openMessageTestHooks.scheduleThreadRefresh('conv-iris-sms', 0);
  });

  await expect(page.locator('#messages-area')).toContainText('Iris now on RCS');
  await expect(smsTab).toContainText('RCS');
  await expect(smsTab).not.toContainText('SMS');
  await expect(page.locator('#chat-header-avatar .platform-chip--rcs')).toHaveText('RCS');
  await expect(page.locator('#chat-header-avatar .platform-chip--sms')).toHaveCount(0);
  expect(conversationsFetchCount).toBe(fetchCountDuringSearch);

  // A subsequent switch back to Text during the same search updates the header back to SMS.
  messagesByConvo['conv-iris-sms'] = [
    {
      MessageID: 'm-iris-3',
      ConversationID: 'conv-iris-sms',
      Body: 'Iris back to SMS',
      TimestampMS: 1739000410000,
      Status: 'READ',
      SourcePlatform: 'sms',
    },
    {
      MessageID: 'm-iris-tomb-3',
      ConversationID: 'conv-iris-sms',
      Body: 'Switched back to Text',
      TimestampMS: 1739000400000,
      Status: 'TOMBSTONE_PROTOCOL_SWITCH_TO_TEXT',
      SourcePlatform: 'sms',
    },
    ...messagesByConvo['conv-iris-sms'],
  ];
  await page.evaluate(() => {
    window.__openMessageTestHooks.scheduleThreadRefresh('conv-iris-sms', 0);
  });

  await expect(page.locator('#messages-area')).toContainText('Iris back to SMS');
  await expect(smsTab).toContainText('SMS');
  await expect(smsTab).not.toContainText('RCS');
  await expect(page.locator('#chat-header-avatar .platform-chip--sms')).toHaveText('SMS');
  await expect(page.locator('#chat-header-avatar .platform-chip--rcs')).toHaveCount(0);
  expect(conversationsFetchCount).toBe(fetchCountDuringSearch);
});

test('route switcher buttons in New Message dialog badge the derived protocol label', async ({ page }) => {
  const convRCS = buildConvo({
    id: 'hannah-rcs',
    name: 'Hannah Route',
    number: '+14155550108',
    sourcePlatform: 'sms',
    displayProtocol: 'RCS',
    lastMessageTS: 1739000200000,
    preview: 'Hannah RCS',
    unifiedID: 'person-hannah',
  });
  const convWA = buildConvo({
    id: 'hannah-wa',
    name: 'Hannah Route',
    number: '+14155550108',
    sourcePlatform: 'whatsapp',
    displayProtocol: '',
    lastMessageTS: 1739000100000,
    preview: 'Hannah WA',
    unifiedID: 'person-hannah',
  });

  await setupProtocolLabelRoutes(page, {
    conversations: [convRCS, convWA],
    messagesByConvo: {},
  });

  await page.goto('/');
  await page.locator('#new-msg-btn').click();
  await page.locator('#new-msg-phone').fill('+14155550108');

  await expect(page.locator('#new-msg-go')).toHaveText('Open RCS route');
  await expect(page.locator('#new-msg-helper')).toContainText('RCS');
  await expect(page.locator('#new-msg-routes .route-switch-btn .platform-chip--rcs')).toHaveText('RCS');
  await expect(page.locator('#new-msg-routes .route-switch-btn .platform-chip--sms')).toHaveCount(0);
});

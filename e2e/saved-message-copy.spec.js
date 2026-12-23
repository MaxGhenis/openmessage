const { test, expect } = require('@playwright/test');

test.use({ viewport: { width: 1280, height: 800 } });

const area = page => page.locator('#messages-area');
const row = (page, name) => page.locator('#conversation-list .convo-name').getByText(name, { exact: true }).first();
const isThreadMessages = url => /^\/api\/conversations\/[^/]+\/messages$/.test(url.pathname);

function makeSMSMessage(id, body, timestampMS) {
  return {
    MessageID: String(id),
    SenderName: 'Sarah Chen',
    SenderNumber: '+14155550105',
    Body: body,
    TimestampMS: timestampMS,
    Status: 'RECEIVED',
    IsFromMe: false,
    source_platform: 'sms',
  };
}

async function openSarahThread(page, thread) {
  await page.goto('/');
  await row(page, 'Marcus Johnson').click();
  await expect(page.locator('#chat-header-name')).toHaveText('Marcus Johnson');
  const id = await row(page, 'Sarah Chen').evaluate(name => name.closest('.convo-item').dataset.id);
  await page.route(isThreadMessages, async route => {
    const url = new URL(route.request().url());
    if (decodeURIComponent(url.pathname.split('/')[3]) !== id) return route.fallback();
    const messages = url.searchParams.has('before')
      ? await (thread.older ? thread.older(url) : [])
      : await thread.latest(url);
    await route.fulfill({ json: messages.map(m => ({ ...m, ConversationID: id })).reverse() });
  });
  await row(page, 'Sarah Chen').click();
  await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
  await expect(area(page).locator('.msg').last()).toBeInViewport();
  return id;
}

test('the old text shows once when a latest-page refresh replaces cached 700 with saved:700', async ({ page }) => {
  const ts = 1_700_000_000_000;
  const oldBody = 'Original message before phone swap';
  const savedID = 'saved:700:0123456789abcdef';
  const thread = {
    latest: () => [
      makeSMSMessage('700', oldBody, ts),
      makeSMSMessage('701', 'Later message after 700', ts + 60_000),
    ],
  };

  await openSarahThread(page, thread);
  await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(1);

  thread.latest = () => [
    makeSMSMessage(savedID, oldBody, ts),
    makeSMSMessage('701', 'Later message after 700', ts + 60_000),
  ];
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());

  await expect(area(page).locator(`.msg[data-msg-id="${savedID}"]`)).toHaveCount(1);
  await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(0);
  await expect(area(page).locator('.msg').filter({ hasText: oldBody })).toHaveCount(1);
});

for (const mismatch of [
  {
    name: 'different text',
    cachedBody: 'Newer message reusing number 700',
    cachedTS: 1_700_000_000_000,
    savedBody: 'Older saved message from previous phone',
    savedTS: 1_700_000_000_000,
  },
  {
    name: 'different timestamp',
    cachedBody: 'Same text at a different time',
    cachedTS: 1_700_000_005_000,
    savedBody: 'Same text at a different time',
    savedTS: 1_700_000_000_000,
  },
]) {
  test(`a cached 700 with ${mismatch.name} stays alongside saved:700`, async ({ page }) => {
    const savedID = 'saved:700:0123456789abcdef';
    const thread = {
      latest: () => [
        makeSMSMessage('700', mismatch.cachedBody, mismatch.cachedTS),
        makeSMSMessage('701', 'Companion message', mismatch.cachedTS + 60_000),
      ],
    };

    await openSarahThread(page, thread);
    await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(1);

    thread.latest = () => [
      makeSMSMessage(savedID, mismatch.savedBody, mismatch.savedTS),
      makeSMSMessage('701', 'Companion message', mismatch.cachedTS + 60_000),
    ];
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());

    await expect(area(page).locator(`.msg[data-msg-id="${savedID}"]`)).toHaveCount(1);
    await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(1);
  });
}

test('700 and saved:700 both show when the server sends both, even with the same text and time', async ({ page }) => {
  const ts = 1_700_000_000_000;
  const savedID = 'saved:700:0123456789abcdef';
  const messages = [
    makeSMSMessage('700', 'Same words', ts),
    makeSMSMessage('701', 'Companion message', ts + 60_000),
  ];
  const thread = { latest: () => messages };
  await openSarahThread(page, thread);

  // The first refresh brings the saved copy too, and the next one finds both on the page.
  messages.unshift(makeSMSMessage(savedID, 'Same words', ts));
  for (const [id, body] of [['702', 'After a refresh'], ['703', 'After another refresh']]) {
    messages.push(makeSMSMessage(id, body, ts + Number(id) * 1_000));
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());
    await expect(area(page).locator(`.msg[data-msg-id="${id}"]`)).toHaveCount(1);
    await expect(area(page).locator(`.msg[data-msg-id="${savedID}"]`)).toHaveCount(1);
    await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(1);
  }

  // The page already has both, so an answer with only the saved copy takes neither away.
  messages.splice(messages.findIndex(message => message.MessageID === '700'), 1);
  messages.push(makeSMSMessage('704', 'After the last refresh', ts + 704_000));
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());
  await expect(area(page).locator('.msg[data-msg-id="704"]')).toHaveCount(1);
  await expect(area(page).locator(`.msg[data-msg-id="${savedID}"]`)).toHaveCount(1);
  await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(1);
});

test('700 also shows when the page had only saved:700 and the server then sends both', async ({ page }) => {
  const ts = 1_700_000_000_000;
  const savedID = 'saved:700:0123456789abcdef';
  const messages = [
    makeSMSMessage(savedID, 'Same words', ts),
    makeSMSMessage('701', 'Companion message', ts + 60_000),
  ];
  await openSarahThread(page, { latest: () => messages });
  await expect(area(page).locator(`.msg[data-msg-id="${savedID}"]`)).toHaveCount(1);

  messages.push(makeSMSMessage('700', 'Same words', ts));
  await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());
  await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(1);
  await expect(area(page).locator(`.msg[data-msg-id="${savedID}"]`)).toHaveCount(1);
});

async function expectOlderPageReplaces700(page, { duringRefresh = false, reused = false } = {}) {
  const baseTS = 1_700_000_000_000;
  const oldBody = 'Old cached message replaced on older page';
  const newBody = 'New message with the old number';
  const savedID = 'saved:700:0123456789abcdef';
  const latestMsgs = [
    makeSMSMessage('700', oldBody, baseTS + 20 * 60_000),
    ...Array.from({ length: 99 }, (_, i) => (
      makeSMSMessage(`latest-${i + 1}`, `Latest filler message ${i + 1} with enough words to overflow the pane.`, baseTS + (21 + i) * 60_000)
    )),
  ];
  let olderReads = 0;
  const thread = {
    latest: () => latestMsgs,
    older: () => {
      olderReads += 1;
      if (olderReads > 1) return [];
      // The saved copy replaces 700, so the newest page must not list it again.
      latestMsgs.shift();
      return [
        makeSMSMessage('older-1', 'Earlier history message before 700', baseTS + 10 * 60_000),
        ...(reused ? [makeSMSMessage('700', newBody, baseTS + 15 * 60_000)] : []),
        makeSMSMessage(savedID, oldBody, baseTS + 20 * 60_000),
      ];
    },
  };

  await openSarahThread(page, thread);
  await page.waitForTimeout(400);
  await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(1);

  let answerDrafts;
  if (duringRefresh) {
    // This refresh reads the newest page while it still lists 700, then waits for the drafts.
    const held = new Promise(resolve => { answerDrafts = resolve; });
    await page.route(url => url.pathname === '/api/drafts', async route => {
      await held;
      await route.fallback();
    });
    latestMsgs[1] = { ...latestMsgs[1], Body: 'Changed by the refresh' };
    const read = page.waitForResponse(res => isThreadMessages(new URL(res.url())));
    await page.evaluate(() => window.__openMessageTestHooks.scheduleThreadRefresh());
    await read;
  }

  await expect.poll(async () => {
    await area(page).evaluate(el => {
      el.dispatchEvent(new WheelEvent('wheel', { deltaY: -500 }));
      el.scrollTop = 0;
    });
    return olderReads;
  }).toBeGreaterThanOrEqual(1);

  await expect(area(page).locator(`.msg[data-msg-id="${savedID}"]`)).toHaveCount(1);
  if (duringRefresh) {
    await expect(area(page)).not.toContainText('Changed by the refresh');
    answerDrafts();
    await expect(area(page)).toContainText('Changed by the refresh');
  }
  await expect(area(page).locator('.msg[data-msg-id="700"]')).toHaveCount(reused ? 1 : 0);
  await expect(area(page).locator('.msg').filter({ hasText: newBody })).toHaveCount(reused ? 1 : 0);
  await expect(area(page).locator('.msg').filter({ hasText: oldBody })).toHaveCount(1);
}

test('an older page carrying saved:700 evicts the cached 700 with matching text and time', async ({ page }) => {
  await expectOlderPageReplaces700(page);
});

test('a refresh that began before the older page does not bring 700 back', async ({ page }) => {
  await expectOlderPageReplaces700(page, { duringRefresh: true });
});

test('a refresh that began before the older page does not replace the message that took the number', async ({ page }) => {
  await expectOlderPageReplaces700(page, { duringRefresh: true, reused: true });
});

test('replying to a saved copy shows feedback, keeps reply preview closed, and sends without reply_to_id', async ({ page }) => {
  const ts = 1_700_000_000_000;
  const savedID = 'saved:700:0123456789abcdef';
  const sentPayloads = [];
  await page.route(/\/api\/(send|v1\/outbox\/messages)$/, async route => {
    const payload = route.request().postDataJSON();
    sentPayloads.push({
      body: (payload && (payload.body || payload.message)) || '',
      replyToId: (payload && payload.reply_to_id) || '',
    });
    await route.continue();
  });

  await openSarahThread(page, {
    latest: () => [
      makeSMSMessage(savedID, 'Saved message from old phone', ts),
      makeSMSMessage('701', 'Current message on new phone', ts + 60_000),
    ],
  });

  const savedMsg = area(page).locator(`.msg[data-msg-id="${savedID}"]`);
  await expect(savedMsg).toBeVisible();
  await savedMsg.hover();
  await savedMsg.locator('.action-reply').click();

  await expect(page.locator('#thread-feedback')).toContainText(
    "This message was kept from before a phone change and can't be replied to.",
  );
  await expect(page.locator('#reply-indicator')).not.toHaveClass(/\bshow\b/);
  await expect(page.locator('#reply-indicator')).toBeHidden();

  await page.locator('#compose-input').fill('Follow-up without reply target');
  await page.locator('#send-btn').click();

  await expect.poll(() => sentPayloads.length).toBe(1);
  expect(sentPayloads[0].body).toBe('Follow-up without reply target');
  expect(sentPayloads[0].replyToId).toBe('');
});

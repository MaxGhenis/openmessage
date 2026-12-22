const { test, expect } = require('@playwright/test');

test('fills the chat', async ({ request }) => {
  const chats = await (await request.get('/api/conversations?limit=200')).json();
  const id = chats.find(chat => chat.Name === 'Sarah Chen').ConversationID;
  const list = await (await request.get(`/api/conversations/${encodeURIComponent(id)}/messages?limit=100`)).json();
  const oldest = Math.min(...list.map(message => message.TimestampMS));
  for (let i = 1; i <= Number(process.env.EXTRA); i += 1) {
    const response = await request.post('/_e2e/messages', {
      data: { conversation_id: 'conv1', body: `Filler ${i}`, is_from_me: true, sender_name: 'Me', timestamp_ms: oldest + i },
    });
    expect(response.ok()).toBe(true);
  }
  const after = await (await request.get(`/api/conversations/${encodeURIComponent(id)}/messages?limit=100`)).json();
  expect(after.length).toBe(list.length + Number(process.env.EXTRA));
  console.log(`${after.length - list.length} extra messages added`);
});

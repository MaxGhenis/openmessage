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

test('exposes Android Photo Picker attributes on #file-input, distinguishes #file-input vs #file-any-input, and attaches files from both', async ({ page }) => {
  await page.goto('/');
  await openConversation(page, 'Sarah Chen');

  const fileInput = page.locator('#file-input');
  await expect(fileInput).toHaveAttribute('accept', 'image/*,video/*');
  await expect(fileInput).not.toHaveAttribute('multiple', '');

  const anyInput = page.locator('#file-any-input');
  await expect(anyInput).not.toHaveAttribute('accept', /.+/);
  await expect(anyInput).not.toHaveAttribute('multiple', '');

  await page.locator('#attach-btn').click();
  const menu = page.locator('#context-menu');
  await expect(menu).toBeVisible();
  await expect(menu.locator('.context-menu-item', { hasText: 'Photos & videos' })).toBeVisible();
  await expect(menu.locator('.context-menu-item', { hasText: 'Audio & files' })).toBeVisible();

  const [photoChooser] = await Promise.all([
    page.waitForEvent('filechooser'),
    menu.locator('.context-menu-item', { hasText: 'Photos & videos' }).click(),
  ]);
  expect(photoChooser.isMultiple()).toBe(false);
  expect(await photoChooser.element().evaluate(el => el.id)).toBe('file-input');
  await expect(menu).toBeHidden();

  await photoChooser.setFiles({ name: 'photo.png', mimeType: 'image/png', buffer: onePixelPNG });
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-name')).toHaveText('photo.png');
  await page.locator('#attach-remove').click();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);

  await page.locator('#attach-btn').click();
  await expect(menu).toBeVisible();
  const [anyChooser] = await Promise.all([
    page.waitForEvent('filechooser'),
    menu.locator('.context-menu-item', { hasText: 'Audio & files' }).click(),
  ]);
  expect(anyChooser.isMultiple()).toBe(false);
  expect(await anyChooser.element().evaluate(el => el.id)).toBe('file-any-input');
  await expect(menu).toBeHidden();

  await anyChooser.setFiles({ name: 'voice-note.mp3', mimeType: 'audio/mpeg', buffer: Buffer.from('mp3') });
  await expect(page.locator('#attach-preview')).toHaveClass(/active/);
  await expect(page.locator('#attach-name')).toHaveText('voice-note.mp3');
  await page.locator('#attach-remove').click();
  await expect(page.locator('#attach-preview')).not.toHaveClass(/active/);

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

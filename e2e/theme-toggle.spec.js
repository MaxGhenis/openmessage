const { test, expect } = require('@playwright/test');

const THEME_STORAGE_KEY = 'openmessage:theme';

async function readThemeState(page) {
  return page.evaluate((storageKey) => {
    const html = document.documentElement;
    const rootStyle = window.getComputedStyle(html);
    const meta = document.querySelector('meta[name="theme-color"]');
    const sidebarBtn = document.getElementById('theme-toggle-btn');
    const chatBtn = document.getElementById('chat-header-theme-btn');
    return {
      dataTheme: html.getAttribute('data-theme'),
      colorScheme: rootStyle.colorScheme,
      bgSurface: rootStyle.getPropertyValue('--bg-surface').trim(),
      themeColorMeta: meta ? meta.getAttribute('content') : null,
      storedTheme: window.localStorage.getItem(storageKey),
      sidebarPressed: sidebarBtn ? sidebarBtn.getAttribute('aria-pressed') : null,
      sidebarLabel: sidebarBtn ? sidebarBtn.getAttribute('aria-label') : null,
      chatPressed: chatBtn ? chatBtn.getAttribute('aria-pressed') : null,
      chatDisplay: chatBtn ? window.getComputedStyle(chatBtn).display : null,
      sunDisplay: sidebarBtn ? window.getComputedStyle(sidebarBtn.querySelector('.theme-icon-sun')).display : null,
      moonDisplay: sidebarBtn ? window.getComputedStyle(sidebarBtn.querySelector('.theme-icon-moon')).display : null,
    };
  }, THEME_STORAGE_KEY);
}

test.describe('Dark mode toggle button', () => {
  test('follows system preference by default, toggles between dark and light, persists across reloads, and hides duplicate chat toggle on desktop', async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 800 });
    await page.emulateMedia({ colorScheme: 'dark' });
    await page.goto('/');
    await expect(page.locator('#theme-toggle-btn')).toBeVisible();

    // Default follows dark system preference with no stored override.
    let state = await readThemeState(page);
    expect(state.dataTheme).toBeNull();
    expect(state.colorScheme).toBe('dark');
    expect(state.bgSurface).toBe('#0d1728');
    expect(state.themeColorMeta).toBe('#09111c');
    expect(state.storedTheme).toBeNull();
    expect(state.sidebarPressed).toBe('true');
    expect(state.chatPressed).toBe('true');
    expect(state.chatDisplay).toBe('none');
    expect(state.sunDisplay).not.toBe('none');
    expect(state.moonDisplay).toBe('none');

    // System preference changes apply automatically while no manual override is saved.
    await page.emulateMedia({ colorScheme: 'light' });
    await expect.poll(async () => (await readThemeState(page)).sidebarPressed).toBe('false');
    state = await readThemeState(page);
    expect(state.dataTheme).toBeNull();
    expect(state.colorScheme).toBe('light');
    expect(state.bgSurface).toBe('#f7f9fc');
    expect(state.themeColorMeta).toBe('#f7f9fc');
    expect(state.storedTheme).toBeNull();
    expect(state.sunDisplay).toBe('none');
    expect(state.moonDisplay).not.toBe('none');

    // Clicking the header button stores an explicit dark override even while OS prefers light.
    await page.locator('#theme-toggle-btn').click();
    state = await readThemeState(page);
    expect(state.dataTheme).toBe('dark');
    expect(state.colorScheme).toBe('dark');
    expect(state.themeColorMeta).toBe('#09111c');
    expect(state.storedTheme).toBe('dark');
    expect(state.sidebarPressed).toBe('true');

    // Clicking again switches to light and persists across reloads on a dark OS.
    await page.emulateMedia({ colorScheme: 'dark' });
    await page.locator('#theme-toggle-btn').click();
    state = await readThemeState(page);
    expect(state.dataTheme).toBe('light');
    expect(state.colorScheme).toBe('light');
    expect(state.storedTheme).toBe('light');
    expect(state.sidebarPressed).toBe('false');

    await page.reload();
    await expect(page.locator('#theme-toggle-btn')).toBeVisible();
    state = await readThemeState(page);
    expect(state.dataTheme).toBe('light');
    expect(state.colorScheme).toBe('light');
    expect(state.storedTheme).toBe('light');
    expect(state.sidebarPressed).toBe('false');
  });

  test.describe('touch mobile (@media hover: none)', () => {
    test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true });

    test('exposes top-bar theme toggle on both mobile conversation list and open mobile thread header without sticky hover styles', async ({ page }) => {
      await page.emulateMedia({ colorScheme: 'dark' });
      await page.goto('/');
      await expect(page.locator('#theme-toggle-btn')).toBeVisible();

      // Open a thread on mobile: sidebar hides, chat header theme toggle stays accessible at top right.
      await page.locator('#conversation-list .convo-item').first().click();
      await expect(page.locator('#chat-header')).toBeVisible();
      await expect(page.locator('#chat-header-theme-btn')).toBeVisible();

      // Verify chat header actions refresh does not clobber #chat-header-theme-btn and clicking toggles theme.
      const layout = await page.evaluate(() => {
        const header = document.getElementById('chat-header').getBoundingClientRect();
        const fav = document.getElementById('chat-header-favorite-btn').getBoundingClientRect();
        const theme = document.getElementById('chat-header-theme-btn').getBoundingClientRect();
        return { header, fav, theme };
      });
      expect(layout.theme.left).toBeGreaterThanOrEqual(layout.fav.right - 1);
      expect(layout.theme.right).toBeLessThanOrEqual(layout.header.right + 1);

      await page.locator('#chat-header-theme-btn').hover();
      await page.locator('#chat-header-theme-btn').click();
      const afterChatToggle = await readThemeState(page);
      expect(afterChatToggle.dataTheme).toBe('light');
      expect(afterChatToggle.storedTheme).toBe('light');
      expect(afterChatToggle.chatPressed).toBe('false');
      expect(afterChatToggle.sidebarPressed).toBe('false');

      // Under @media (hover: none), sticky :hover on #chat-header-theme-btn keeps resting --bg-surface (#f7f9fc), not --bg-hover (#eef3fb).
      const chatBtnBg = await page.locator('#chat-header-theme-btn').evaluate((el) => window.getComputedStyle(el).backgroundColor);
      expect(chatBtnBg).toBe('rgb(247, 249, 252)');

      // Navigating back to the mobile list preserves the toggled theme and button state without sticky hover.
      await page.locator('#chat-back-btn').click();
      await expect(page.locator('#theme-toggle-btn')).toBeVisible();
      await expect(page.locator('#theme-toggle-btn')).toHaveAttribute('aria-pressed', 'false');
      await page.locator('#theme-toggle-btn').hover();
      const sidebarBtnBg = await page.locator('#theme-toggle-btn').evaluate((el) => window.getComputedStyle(el).backgroundColor);
      expect(sidebarBtnBg).toBe('rgb(255, 255, 255)');
    });
  });
});

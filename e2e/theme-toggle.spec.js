const { test, expect } = require('@playwright/test');

const THEME_STORAGE_KEY = 'openmessage:theme';

function storedTheme(page) {
  return page.evaluate(key => localStorage.getItem(key), THEME_STORAGE_KEY);
}

async function expectTheme(page, theme, { automatic = false } = {}) {
  const dark = theme === 'dark';
  const button = page.locator('#theme-toggle-btn');
  if (automatic) {
    await expect(page.locator('html[data-theme]')).toHaveCount(0);
  } else {
    await expect(page.locator('html')).toHaveAttribute('data-theme', theme);
  }
  await expect(page.locator('html')).toHaveCSS('color-scheme', theme);
  await expect(page.locator('#sidebar')).toHaveCSS('background-color', dark ? 'rgb(13, 23, 40)' : 'rgb(247, 249, 252)');
  await expect(page.locator('meta[name="theme-color"]')).toHaveAttribute('content', dark ? '#09111c' : '#f7f9fc');
  await expect(button).toHaveAttribute('aria-pressed', String(dark));
  await expect(button).toHaveAttribute('aria-label', dark
    ? 'Dark mode on (switch to light mode)'
    : 'Dark mode off (switch to dark mode)');
  await expect(button.locator('.theme-icon-sun')).toBeVisible({ visible: dark });
  await expect(button.locator('.theme-icon-moon')).toBeVisible({ visible: !dark });
}

// Runs in the page. Lists the panels' text whose contrast with its background is under 4.2:1,
// and fields whose edge is under 3:1 against what is behind it.
function faintText(panels) {
  const parse = color => {
    const [r, g, b, alpha = 1] = color.match(/[\d.]+/g).map(Number);
    return { rgb: [r, g, b], alpha };
  };
  const over = (top, below) => top.rgb.map((value, i) => value * top.alpha + below[i] * (1 - top.alpha));
  const background = el => {
    const color = parse(getComputedStyle(el).backgroundColor);
    if (color.alpha === 1) return color.rgb;
    return over(color, el.parentElement ? background(el.parentElement) : [255, 255, 255]);
  };
  const luminance = rgb => {
    const [r, g, b] = rgb.map(value => value / 255).map(v => (v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4));
    return 0.2126 * r + 0.7152 * g + 0.0722 * b;
  };
  const faint = [];
  for (const panel of panels) {
    const texts = [...document.querySelectorAll(`${panel} *`)].filter(el => el.getClientRects().length
      && !el.matches('.new-msg-close')
      && [...el.childNodes].some(node => node.nodeType === Node.TEXT_NODE && node.textContent.trim()));
    if (texts.length < 5) faint.push(`${panel} shows only ${texts.length} texts`);
    for (const el of texts) {
      const below = background(el);
      const [dark, light] = [luminance(below), luminance(over(parse(getComputedStyle(el).color), below))].sort((x, y) => x - y);
      const contrast = (light + 0.05) / (dark + 0.05);
      if (contrast < 4.2) faint.push(`${contrast.toFixed(2)} ${el.textContent.trim().slice(0, 40)}`);
    }
    const fields = [...document.querySelectorAll(`${panel} input`)].filter(el => el.getClientRects().length);
    for (const el of fields) {
      const behind = background(el.parentElement);
      const edge = over(parse(getComputedStyle(el).borderTopColor), behind);
      const [dark, light] = [luminance(behind), luminance(edge)].sort((x, y) => x - y);
      const contrast = (light + 0.05) / (dark + 0.05);
      if (contrast < 3) faint.push(`${contrast.toFixed(2)} edge of ${el.getAttribute('aria-label') || el.id}`);
    }
  }
  return faint;
}

test.describe('Dark mode toggle button', () => {
  test.use({ viewport: { width: 1280, height: 800 }, colorScheme: 'dark' });

  test('follows the system until overridden and keeps the override across system changes and reloads', async ({ page }) => {
    await page.goto('/');
    await expectTheme(page, 'dark', { automatic: true });
    await page.emulateMedia({ colorScheme: 'light' });
    await expectTheme(page, 'light', { automatic: true });
    expect(await storedTheme(page)).toBeNull();

    await page.locator('#theme-toggle-btn').click();
    await expectTheme(page, 'dark');
    expect(await storedTheme(page)).toBe('dark');
    await page.reload();
    await expectTheme(page, 'dark');

    await page.emulateMedia({ colorScheme: 'dark' });
    await expectTheme(page, 'dark');
    await page.locator('#theme-toggle-btn').click();
    await expectTheme(page, 'light');
    expect(await storedTheme(page)).toBe('light');
    await page.reload();
    await expectTheme(page, 'light');
    expect(await storedTheme(page)).toBe('light');
  });

  test('toggles twice when storage is unavailable', async ({ page }) => {
    await page.addInitScript(themeKey => {
      for (const method of ['getItem', 'setItem', 'removeItem']) {
        const original = Storage.prototype[method];
        Storage.prototype[method] = function (key, ...args) {
          if (this === localStorage && key === themeKey) throw new DOMException('Storage blocked', 'SecurityError');
          return original.call(this, key, ...args);
        };
      }
    }, THEME_STORAGE_KEY);
    await page.goto('/');
    await page.locator('#theme-toggle-btn').click();
    await expectTheme(page, 'light');
    await page.locator('#theme-toggle-btn').click();
    await expectTheme(page, 'dark', { automatic: true });
  });

  test('choosing the system theme clears the override and resumes following system changes', async ({ page }) => {
    await page.goto('/');
    await page.locator('#theme-toggle-btn').click();
    await expectTheme(page, 'light');
    expect(await storedTheme(page)).toBe('light');

    await page.locator('#theme-toggle-btn').click();
    await expectTheme(page, 'dark', { automatic: true });
    expect(await storedTheme(page)).toBeNull();
    await page.emulateMedia({ colorScheme: 'light' });
    await expectTheme(page, 'light', { automatic: true });
  });

  test('syncs theme changes, removal and storage clearing between tabs', async ({ page, context }) => {
    const other = await context.newPage();
    await page.goto('/');
    await other.goto('/');
    await expectTheme(other, 'dark', { automatic: true });

    await page.locator('#theme-toggle-btn').click();
    await expectTheme(other, 'light');
    await other.locator('#theme-toggle-btn').click();
    await expectTheme(other, 'dark', { automatic: true });
    await expectTheme(page, 'dark', { automatic: true });

    await page.locator('#theme-toggle-btn').click();
    await expectTheme(other, 'light');
    await page.evaluate(() => localStorage.clear());
    await expectTheme(other, 'dark', { automatic: true });
  });

  test('a late event from another tab does not undo a newer choice', async ({ page }) => {
    await page.goto('/');
    await page.locator('#theme-toggle-btn').click();
    await expectTheme(page, 'light');
    // The other tab cleared the theme before this click, but its event arrives only now.
    await page.evaluate(key => window.dispatchEvent(
      new StorageEvent('storage', { key, oldValue: 'light', newValue: null }),
    ), THEME_STORAGE_KEY);
    await expectTheme(page, 'light');
  });

  test('the button works before the page has finished loading', async ({ page }) => {
    await page.addInitScript(() => {
      new MutationObserver((_, observer) => {
        const button = document.getElementById('theme-toggle-btn');
        if (!button) return;
        observer.disconnect();
        const pressed = button.getAttribute('aria-pressed');
        button.click();
        window.__earlyClick = { page: document.readyState, pressed, theme: document.documentElement.dataset.theme };
      }).observe(document, { childList: true, subtree: true });
    });
    await page.goto('/');
    // Until its state is known, the button doesn't claim one.
    expect(await page.evaluate(() => window.__earlyClick)).toEqual({ page: 'loading', pressed: null, theme: 'light' });
    await expectTheme(page, 'light');
  });

  test('applies the saved light theme before the body loads', async ({ page }) => {
    // Note the theme at the moment the body appears: a later one would flash dark first.
    await page.addInitScript(key => {
      localStorage.setItem(key, 'light');
      new MutationObserver((_, observer) => {
        if (!document.body) return;
        observer.disconnect();
        window.__themeWhenBodyAppeared = {
          theme: document.documentElement.getAttribute('data-theme'),
          color: document.querySelector('meta[name="theme-color"]').content,
        };
      }).observe(document, { childList: true, subtree: true });
    }, THEME_STORAGE_KEY);
    await page.goto('/');
    expect(await page.evaluate(() => window.__themeWhenBodyAppeared)).toEqual({ theme: 'light', color: '#f7f9fc' });
    await expectTheme(page, 'light');
  });

  for (const [name, system, toggled] of [
    ['dark system theme', 'dark', false],
    ['light system theme', 'light', false],
    ['dark theme chosen by hand', 'light', true],
    ['light theme chosen by hand', 'dark', true],
  ]) {
    test(`the Platforms and Authorize panels are readable in a ${name}`, async ({ page }) => {
      await page.emulateMedia({ colorScheme: system });
      await page.goto('/');
      if (toggled) await page.locator('#theme-toggle-btn').click();
      await page.evaluate(async () => {
        // Show every part of both panels, with each status color.
        await window.openWhatsAppOverlay();
        document.getElementById('auth-overlay').classList.add('show');
        document.querySelectorAll('#wa-overlay [hidden], #auth-overlay [hidden]').forEach(el => { el.hidden = false; });
        document.getElementById('wa-qr-card').classList.add('active');
        document.getElementById('wa-qr-caption').textContent = 'Scan this code';
        document.getElementById('wa-pair-code-value').textContent = 'ABCD-1234';
        // The page refreshes its own status labels, so add some that stay.
        for (const kind of ['wa-state-pill', 'wa-state-pill connected', 'wa-state-pill error', 'new-msg-error']) {
          const label = document.createElement('span');
          label.className = kind;
          label.textContent = kind;
          label.style.display = 'block';
          document.querySelector('#wa-overlay .wa-section').append(label);
        }
      });
      await expect.poll(() => page.evaluate(faintText, ['#wa-overlay .wa-panel', '#auth-overlay .wa-panel'])).toEqual([]);
    });
  }

  test.describe('touch mobile (@media hover: none)', () => {
    test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true });

    test('offers a 44px theme toggle only in the sidebar', async ({ page }) => {
      await page.goto('/');
      const button = page.locator('#sidebar .sidebar-header #theme-toggle-btn');
      await expect(button).toBeVisible();
      const bounds = await button.boundingBox();
      expect(bounds.width).toBeGreaterThanOrEqual(44);
      expect(bounds.height).toBeGreaterThanOrEqual(44);
      await button.tap();
      await expectTheme(page, 'light');
      await button.hover();
      await expect(button).toHaveCSS('background-color', 'rgb(255, 255, 255)');

      await page.locator('#conversation-list .convo-item').first().tap();
      await expect(page.locator('#chat-header')).toBeVisible();
      await expect(page.locator('#chat-header-theme-btn')).toHaveCount(0);
      await expect(page.locator('#chat-header').getByRole('button', { name: /dark mode/i, includeHidden: true })).toHaveCount(0);
      await page.locator('#chat-back-btn').tap();
      await expectTheme(page, 'light');
    });
  });
});

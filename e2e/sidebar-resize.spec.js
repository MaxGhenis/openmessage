const { test, expect } = require('@playwright/test');

const STORAGE_KEY = 'openmessage:sidebar-width';
const HEADER_BTN_IDS = ['contacts-btn', 'read-receipts-btn', 'notif-btn', 'theme-toggle-btn', 'new-msg-btn'];

async function readSidebarLayout(page) {
  return page.evaluate((btnIds) => {
    const app = document.getElementById('app');
    const sidebar = document.getElementById('sidebar').getBoundingClientRect();
    const header = document.querySelector('.sidebar-header').getBoundingClientRect();
    const titleEl = document.querySelector('.sidebar-header h1');
    const title = titleEl.getBoundingClientRect();
    const resizerEl = document.getElementById('sidebar-resizer');
    const resizerStyle = window.getComputedStyle(resizerEl);
    const resizer = resizerEl.getBoundingClientRect();
    const buttons = btnIds.map((id) => {
      const el = document.getElementById(id);
      const r = el.getBoundingClientRect();
      const icons = Array.from(el.querySelectorAll('svg'), (svg) => svg.getBoundingClientRect());
      return {
        id,
        visibleIcons: icons.filter((icon) => icon.width > 0),
        hit: el.contains(document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2)),
        display: window.getComputedStyle(el).display,
        width: r.width,
        height: r.height,
        left: r.left,
        right: r.right,
        top: r.top,
        bottom: r.bottom,
      };
    });
    const listEl = document.getElementById('conversation-list');
    const list = listEl.getBoundingClientRect();
    const filterContainers = [
      document.querySelector('.sidebar-tabs-row'),
      document.getElementById('sidebar-source-filters'),
    ].filter(Boolean).map((el) => {
      const r = el.getBoundingClientRect();
      return { left: r.left, right: r.right, width: r.width, height: r.height };
    });
    return {
      appClientWidth: app.clientWidth,
      gridTemplateColumns: window.getComputedStyle(app).gridTemplateColumns,
      sidebar,
      list,
      header,
      title,
      titleScrollWidth: titleEl.scrollWidth,
      titleClientWidth: titleEl.clientWidth,
      resizerDisplay: resizerStyle.display,
      resizerCursor: resizerStyle.cursor,
      resizer,
      buttons,
      filterContainers,
      cssVar: app.style.getPropertyValue('--sidebar-width'),
      storedWidth: window.localStorage.getItem('openmessage:sidebar-width'),
    };
  }, HEADER_BTN_IDS);
}

function expectHeaderUnclipped(layout, mode = 'any') {
  expect(layout.titleScrollWidth).toBeLessThanOrEqual(layout.titleClientWidth);
  expect(layout.title.right).toBeLessThanOrEqual(layout.header.right);
  for (let i = 0; i < layout.buttons.length; i++) {
    const btn = layout.buttons[i];
    expect(btn.display).not.toBe('none');
    expect(Math.round(btn.width)).toBe(44);
    expect(Math.round(btn.height)).toBe(44);
    expect(btn.visibleIcons).toMatchObject([{ width: 20, height: 20 }]);
    expect(btn.hit).toBe(true);
    expect(btn.left).toBeGreaterThanOrEqual(layout.sidebar.left);
    expect(btn.right).toBeLessThanOrEqual(layout.sidebar.right);
    expect(btn.top).toBeGreaterThanOrEqual(layout.header.top);
    expect(btn.bottom).toBeLessThanOrEqual(layout.header.bottom);
    const stacked = btn.top >= layout.title.bottom;
    const inline = btn.left >= layout.title.right && btn.top < layout.title.bottom;
    expect(stacked || inline).toBe(true);
    if (mode === 'stacked') expect(stacked).toBe(true);
    if (mode === 'inline') expect(inline).toBe(true);
    if (i > 0) {
      expect(btn.left).toBeGreaterThanOrEqual(layout.buttons[i - 1].right);
    }
  }
  for (const box of layout.filterContainers) {
    if (box.width === 0 && box.height === 0) continue;
    expect(box.left).toBeGreaterThanOrEqual(layout.sidebar.left);
    expect(box.right).toBeLessThanOrEqual(layout.sidebar.right);
  }
}

test.describe('Desktop sidebar header layout and resize handle', () => {
  test.use({ viewport: { width: 1280, height: 800 } });

  test('defaults to 390px inline header, wraps when narrowed, and supports drag resize, clamping, persistence, and double-click reset', async ({ page }) => {
    await page.goto('/');
    await expect(page.locator('#new-msg-btn')).toBeVisible();

    const initial = await readSidebarLayout(page);
    expect(Math.round(initial.sidebar.width)).toBe(390);
    expect(initial.header.height).toBeLessThanOrEqual(72);
    expect(initial.resizerDisplay).not.toBe('none');
    expect(initial.resizerCursor).toBe('col-resize');
    expect(Math.round(initial.resizer.width)).toBe(6);
    expect(initial.resizer.left).toBeGreaterThanOrEqual(initial.sidebar.right - 1);
    expectHeaderUnclipped(initial, 'inline');

    // Drag right by +60px -> 450px.
    const handleX = initial.resizer.left + initial.resizer.width / 2;
    const handleY = initial.resizer.top + initial.resizer.height / 2;
    await page.mouse.move(handleX, handleY);
    await page.mouse.down();
    await page.mouse.move(handleX + 60, handleY, { steps: 5 });

    const duringDrag = await page.evaluate(() => ({
      resizingClass: document.body.classList.contains('sidebar-resizing'),
      userSelect: window.getComputedStyle(document.body).userSelect,
    }));
    expect(duringDrag.resizingClass).toBe(true);
    expect(duringDrag.userSelect).toBe('none');

    await page.mouse.up();

    const widened = await readSidebarLayout(page);
    expect(Math.round(widened.sidebar.width)).toBe(450);
    expect(widened.storedWidth).toBe('450');
    expectHeaderUnclipped(widened, 'inline');

    const afterDragBodyClass = await page.evaluate(() => document.body.classList.contains('sidebar-resizing'));
    expect(afterDragBodyClass).toBe(false);

    // Reload preserves persisted width.
    await page.reload();
    await expect(page.locator('#new-msg-btn')).toBeVisible();
    const afterReload = await readSidebarLayout(page);
    expect(Math.round(afterReload.sidebar.width)).toBe(450);
    expectHeaderUnclipped(afterReload, 'inline');

    // Drag far left -> clamps to 260px and wraps header actions cleanly without clipping.
    const minDragX = afterReload.resizer.left + afterReload.resizer.width / 2;
    await page.mouse.move(minDragX, handleY);
    await page.mouse.down();
    await page.mouse.move(minDragX - 300, handleY, { steps: 5 });
    await page.mouse.up();

    const narrowed = await readSidebarLayout(page);
    expect(Math.round(narrowed.sidebar.width)).toBe(260);
    expect(narrowed.storedWidth).toBe('260');
    expectHeaderUnclipped(narrowed, 'stacked');

    // Drag far right -> clamps to min(560px, 50vw) = 560px at 1280px viewport.
    const maxDragX = narrowed.resizer.left + narrowed.resizer.width / 2;
    await page.mouse.move(maxDragX, handleY);
    await page.mouse.down();
    await page.mouse.move(maxDragX + 600, handleY, { steps: 5 });
    await page.mouse.up();

    const maxed = await readSidebarLayout(page);
    expect(Math.round(maxed.sidebar.width)).toBe(560);
    expect(maxed.storedWidth).toBe('560');
    expectHeaderUnclipped(maxed, 'inline');

    // Narrower desktop viewport (900px) clamps max width to 50vw (450px).
    await page.setViewportSize({ width: 900, height: 800 });
    await expect.poll(async () => Math.round((await readSidebarLayout(page)).sidebar.width)).toBe(450);
    const clampedAt900 = await readSidebarLayout(page);
    expectHeaderUnclipped(clampedAt900, 'inline');

    // Restore 1280px and double-click handle -> resets to 390px and clears storage.
    await page.setViewportSize({ width: 1280, height: 800 });
    const beforeReset = await readSidebarLayout(page);
    await page.locator('#sidebar-resizer').dblclick();

    const afterReset = await readSidebarLayout(page);
    expect(Math.round(afterReset.sidebar.width)).toBe(390);
    expect(afterReset.storedWidth).toBeNull();
    expect(beforeReset.sidebar.width).not.toBe(afterReset.sidebar.width);
    expectHeaderUnclipped(afterReset, 'inline');

    await page.reload();
    const afterResetReload = await readSidebarLayout(page);
    expect(Math.round(afterResetReload.sidebar.width)).toBe(390);
    expect(afterResetReload.storedWidth).toBeNull();
  });

  test('click on conversation list right edge reaches the list, not the resize handle', async ({ page }) => {
    await page.goto('/');
    const firstRow = page.locator('#conversation-list .convo-item').first();
    await expect(firstRow).toBeVisible();
    const targetName = (await firstRow.locator('.convo-name').innerText()).trim();

    const hit = await page.evaluate(() => {
      const list = document.getElementById('conversation-list');
      const row = list.querySelector('.convo-item');
      const listRect = list.getBoundingClientRect();
      const rowRect = row.getBoundingClientRect();
      const x = listRect.right - 2;
      const y = rowRect.top + rowRect.height / 2;
      const el = document.elementFromPoint(x, y);
      return {
        x,
        y,
        hitInsideList: !!el && list.contains(el),
        hitResizer: el?.id === 'sidebar-resizer',
      };
    });
    expect(hit.hitInsideList).toBe(true);
    expect(hit.hitResizer).toBe(false);

    await page.mouse.click(hit.x, hit.y);
    await expect(page.locator('#chat-header-name')).toHaveText(targetName);
    const afterClick = await readSidebarLayout(page);
    expect(Math.round(afterClick.sidebar.width)).toBe(390);
    expect(afterClick.storedWidth).toBeNull();
  });

  test('reverts to starting width when drag is cancelled via pointercancel or lostpointercapture', async ({ page }) => {
    await page.addInitScript((key) => {
      window.localStorage.setItem(key, '440');
    }, STORAGE_KEY);
    await page.goto('/');
    await expect(page.locator('#new-msg-btn')).toBeVisible();

    const start = await readSidebarLayout(page);
    expect(Math.round(start.sidebar.width)).toBe(440);

    for (const cancelEvent of ['pointercancel', 'lostpointercapture']) {
      const box = await page.locator('#sidebar-resizer').boundingBox();
      const startX = box.x + box.width / 2;
      const startY = box.y + box.height / 2;

      await page.evaluate(({ x, y, cancelEvent }) => {
        const resizer = document.getElementById('sidebar-resizer');
        resizer.dispatchEvent(new PointerEvent('pointerdown', {
          bubbles: true,
          cancelable: true,
          pointerId: 7,
          pointerType: 'mouse',
          button: 0,
          clientX: x,
          clientY: y,
        }));
        resizer.dispatchEvent(new PointerEvent('pointermove', {
          bubbles: true,
          cancelable: true,
          pointerId: 7,
          pointerType: 'mouse',
          clientX: x + 90,
          clientY: y,
        }));
        resizer.dispatchEvent(new PointerEvent(cancelEvent, {
          bubbles: true,
          pointerId: 7,
          pointerType: 'mouse',
        }));
      }, { x: startX, y: startY, cancelEvent });

      const afterCancel = await readSidebarLayout(page);
      expect(Math.round(afterCancel.sidebar.width)).toBe(440);
      expect(afterCancel.storedWidth).toBe('440');
      expect(await page.evaluate(() => document.body.classList.contains('sidebar-resizing'))).toBe(false);

      // Resizing the window keeps the starting width without jumping.
      await page.setViewportSize({ width: 1200, height: 800 });
      const afterResize = await readSidebarLayout(page);
      expect(Math.round(afterResize.sidebar.width)).toBe(440);
      await page.setViewportSize({ width: 1280, height: 800 });
    }
  });

  test('hides resizer and keeps single-column layout on mobile even with stored desktop width', async ({ page }) => {
    await page.addInitScript((key) => {
      window.localStorage.setItem(key, '480');
    }, STORAGE_KEY);
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto('/');
    await expect(page.locator('#new-msg-btn')).toBeVisible();

    const mobile = await readSidebarLayout(page);
    expect(mobile.resizerDisplay).toBe('none');
    expect(mobile.gridTemplateColumns.trim().split(/\s+/)).toHaveLength(1);
    expect(Math.round(mobile.sidebar.width)).toBe(mobile.appClientWidth);
    expect(mobile.header.height).toBeLessThanOrEqual(72);
    expectHeaderUnclipped(mobile, 'inline');
  });
});

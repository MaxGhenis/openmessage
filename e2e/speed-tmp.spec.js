const { test, expect } = require('@playwright/test');
for (const rate of [1, 4]) {
  test(`picker speed at ${rate}x slowdown`, async ({ page }) => {
    await page.goto('/');
    await page.locator('#conversation-list .convo-name').getByText('Sarah Chen', { exact: true }).first().click();
    await expect(page.locator('#chat-header-name')).toHaveText('Sarah Chen');
    await page.waitForTimeout(1500);
    const cdp = await page.context().newCDPSession(page);
    await cdp.send('Emulation.setCPUThrottlingRate', { rate });
    const timed = (name, step) => page.evaluate(async ([name, step]) => {
      const frame = () => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      await frame();
      const start = performance.now();
      const el = document.querySelector(step.sel);
      if (step.text === undefined) el.click();
      else { el.value = step.text; el.dispatchEvent(new Event('input', { bubbles: true })); }
      document.body.getBoundingClientRect();
      const busy = performance.now() - start;
      await frame();
      return `${name}: ${Math.round(busy)} ms busy, ${Math.round(performance.now() - start)} ms to the next frame`;
    }, [name, step]);
    const out = [];
    const type = (sel, text) => ({ sel, text });
    const pick = { sel: '#compose-emoji-btn' };
    out.push(await timed('compose first open', pick));
    for (const text of ['f', 'fa', 'fac', '']) out.push(await timed(`compose type "${text}"`, type('#compose-emoji-panel .emoji-search input', text)));
    out.push(await timed('compose close', pick));
    out.push(await timed('compose second open', pick));
    out.push(await timed('compose close', pick));
    const msg = page.locator('#messages-area .msg').last();
    await msg.hover();
    await msg.locator('.action-react').click();
    out.push(await timed('reaction first open', { sel: '.emoji-picker.show .emoji-plus' }));
    out.push(await timed('reaction type "f"', type('#messages-area .emoji-full-panel.show input', 'f')));
    out.push(await timed('reaction type ""', type('#messages-area .emoji-full-panel.show input', '')));
    const shrunk = await page.evaluate(() => {
      const all = [...document.querySelectorAll('#messages-area .emoji-full-panel.show .emoji-grid button')];
      return `${all.length} buttons, ${all.filter(b => b.style.fontSize).length} shrunk to fit`;
    });
    console.log(`SPEED ${process.env.VERSION} ${rate}x | ${shrunk} | ${out.join(' | ')}`);
  });
}

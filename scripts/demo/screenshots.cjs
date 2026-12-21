// Takes the README screenshots from a Bridge running on demo data.
// usage: node scripts/demo/screenshots.cjs <bridge-url> <out-dir>
// Needs playwright-core (set PLAYWRIGHT_CORE to its path if require cannot find it) and a Chromium that Playwright can launch.
const { chromium } = require(process.env.PLAYWRIGHT_CORE || 'playwright-core');

const base = (process.argv[2] || 'http://127.0.0.1:18099').replace(/\/$/, '') + '/';
const out = process.argv[3] || '.';

async function shot(browser, name, viewport, run) {
  const ctx = await browser.newContext({ viewport, deviceScaleFactor: 2, colorScheme: 'light' });
  const page = await ctx.newPage();
  await run(page);
  await page.screenshot({ path: `${out}/${name}.png` });
  await ctx.close();
}

(async () => {
  const browser = await chromium.launch();
  const settle = (page) => page.waitForTimeout(4000); // the fake printers' first reports

  await shot(browser, 'dashboard', { width: 1280, height: 1160 }, async (p) => {
    await p.goto(base);
    await settle(p);
  });

  await shot(browser, 'command-menu', { width: 1280, height: 860 }, async (p) => {
    await p.goto(base);
    await settle(p);
    await p.keyboard.press('Control+k');
    await p.waitForTimeout(800);
  });

  await shot(browser, 'mobile', { width: 390, height: 844 }, async (p) => {
    await p.goto(base);
    await settle(p);
  });

  await shot(browser, 'history', { width: 1384, height: 704 }, async (p) => {
    await p.goto(base + '#history');
    await settle(p);
  });

  await shot(browser, 'maintenance', { width: 1224, height: 908 }, async (p) => {
    await p.goto(base + '#settings/maintenance');
    await settle(p);
  });

  // A share link for Test Printer A, made through the API.
  const ctx = await browser.newContext();
  const res = await ctx.request.post(base + 'api/shares', {
    data: { name: 'Test Printer A in the workshop', printer_id: 'demo-a', camera: false },
  });
  const { path } = await res.json();
  await ctx.close();
  await shot(browser, 'share', { width: 390, height: 700 }, async (p) => {
    await p.goto(base.slice(0, -1) + path);
    await p.waitForTimeout(3000);
  });

  await browser.close();
})();

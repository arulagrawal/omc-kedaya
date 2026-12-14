// Run with node --test scripts/theme.test.js using the same Chromium setup as ui.js.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { chromium } = require('playwright-core');

const plugin = readFileSync(join(__dirname, '../go/page.html'), 'utf8');

test('Kedaya follows the console through the OMC shell and falls back outside it', async t => {
  const browser = await chromium.launch();
  t.after(() => browser.close());
  const page = await browser.newPage({ colorScheme: 'light' });
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  await page.route('**/*', route => {
    const path = new URL(route.request().url()).pathname;
    if (path.endsWith('/state')) return route.fulfill({ json: {
      signed_in: true, lanes: [], naming: 'routed', fx_cny_per_usd: 7.1,
    } });
    if (path.endsWith('/catalog')) return route.fulfill({ json: [{
      model: 'demo', group_id: 1, group_name: 'Standard', rate: 1, cost_per_typical_request: 0.01,
    }] });
    const documents = {
      '/': `<style>:root { --surface: #123456; --radius-lg: 17px; --text-body: 15px;
        --font-ui: serif; --primary-ink: #ffccaa; --shadow-edge: 0 0 3px red; }</style>
        <iframe src="/shell"></iframe>`,
      '/shell': '<html data-theme="dark"><iframe src="/plugin"></iframe></html>',
      '/foreign': '<iframe src="https://other.test/plugin"></iframe>',
      '/plugin': plugin,
    };
    return route.fulfill({ contentType: 'text/html', body: documents[path] });
  });
  await page.goto('https://omc.test/');
  const shell = page.mainFrame().childFrames()[0];
  const frame = shell.childFrames()[0];
  const css = (selector, property) => frame.locator(selector).evaluate((el, key) => getComputedStyle(el)[key], property);
  await frame.waitForSelector('#welcome');
  assert.equal(await css('body', 'colorScheme'), 'dark');
  assert.equal(await css('body', 'fontFamily'), 'serif');
  assert.equal(await css('body', 'fontSize'), '15px');
  assert.equal(await css('#active', 'backgroundColor'), 'rgb(18, 52, 86)');
  assert.equal(await css('#active', 'borderRadius'), '17px');
  assert.match(await css('#active', 'boxShadow'), /rgb\(255, 0, 0\)/);
  assert.equal(await css('#welcome button', 'color'), 'rgb(255, 204, 170)');
  await frame.click('#welcome button');
  await frame.fill('#filter', 'dem');
  await frame.check('#catalog input');
  await page.evaluate(() => {
    const face = new FontFace('omc-font-demo', 'local("DejaVu Sans")');
    document.fonts.add(face);
    document.documentElement.style.setProperty('--font-ui', '"omc-font-demo", serif');
    document.documentElement.style.setProperty('--surface', '#aabbcc');
  });
  assert.equal(await frame.evaluate(() => document.fonts.size), 1);
  await shell.evaluate(() => { document.documentElement.dataset.theme = 'light'; });
  assert.equal(await css('body', 'colorScheme'), 'light');
  assert.equal(await css('#picker', 'backgroundColor'), 'rgb(170, 187, 204)');
  await page.evaluate(() => {
    document.documentElement.style.removeProperty('--font-ui');
    document.documentElement.style.removeProperty('--surface');
    document.querySelector('style').textContent = ':root { --accent: #884422 }';
  });
  assert.equal(await frame.evaluate(() => document.fonts.size), 0);
  assert.equal(await css('#picker', 'backgroundColor'), 'rgb(255, 255, 255)');
  assert.equal(await css('#catalog input', 'accentColor'), 'rgb(136, 68, 34)');
  assert.equal(await frame.inputValue('#filter'), 'dem');
  assert.equal(await frame.isChecked('#catalog input'), true);
  for (const path of ['/foreign', '/plugin']) {
    await page.goto('https://omc.test' + path);
    const standalone = page.frames().find(f => f.url().endsWith('/plugin'));
    await standalone.waitForSelector('#welcome');
    assert.equal(await standalone.evaluate(() => getComputedStyle(document.body).backgroundColor), 'rgb(247, 248, 250)');
  }
  assert.deepEqual(errors, []);
});

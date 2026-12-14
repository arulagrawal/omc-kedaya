// Drive the Kedaya plugin page inside OMC the way a person would.
// Usage: node ui.js <omc-url> <step...>
// steps: signin | add:<model> | sync | check | move:<model> | shot:<name>
// Reads the OMC password (CPA management key) from /run/stack.env and the
// Kedaya personal key from /run/uak. Prints the page's own log.
const fs = require('fs');
const { chromium } = require('playwright-core');

const [omc, ...steps] = process.argv.slice(2);
const env = Object.fromEntries(fs.readFileSync('/run/stack.env', 'utf8').trim().split('\n').map((l) => l.split(/=(.*)/s).slice(0, 2)));

(async () => {
  const browser = await chromium.launch();
  const context = await browser.newContext({ viewport: { width: 1500, height: 1100 } });
  const page = await context.newPage();
  const login = await page.request.post(omc + '/api/auth/login', { data: { password: env.CPA_MANAGEMENT_KEY }, headers: { Origin: omc } });
  if (!login.ok()) throw new Error('OMC login ' + login.status());
  await page.goto(omc + '/plugin-pages/omc-kedaya/0');
  const frame = await (async () => {
    for (let i = 0; i < 60; i++) {
      const f = page.frames().find((x) => x.url().includes('/plugin-host/v0/resource/plugins/omc-kedaya/page'));
      if (f && (await f.$('body[data-ready="1"]'))) return f;
      await page.waitForTimeout(500);
    }
    throw new Error('plugin page frame never loaded; frames: ' + page.frames().map((x) => x.url()).join(' '));
  })();
  console.log('frame', frame.url());
  const logText = () => frame.$eval('#log', (e) => e.textContent);
  const waitLog = async (re, n = 1, ms = 120000) => {
    const end = Date.now() + ms;
    while (Date.now() < end) {
      const t = await logText();
      if ((t.match(re) || []).length >= n) return t;
      await page.waitForTimeout(500);
    }
    throw new Error('timed out waiting for ' + re + '; log: ' + (await logText()));
  };
  for (const step of steps) {
    const [verb, arg] = step.split(/:(.*)/s);
    if (verb === 'signin') {
      if (await frame.isVisible('#signin')) {
        await frame.fill('#uak', fs.readFileSync('/run/uak', 'utf8').trim());
        await frame.click('#signin-go');
        await frame.waitForSelector('#main', { state: 'visible', timeout: 60000 });
      }
      console.log('signed in as', await frame.textContent('#who'));
    } else if (verb === 'add') {
      await frame.click('nav [data-view="browse"]');
      await frame.waitForSelector('#catalog tr', { timeout: 60000 });
      await frame.fill('#filter', arg);
      await frame.check(`#catalog input[value="${arg}"]`);
      await frame.click('#add');
      await frame.waitForSelector(`#lanes .model:text-is("${arg}")`, { timeout: 120000 });
      console.log('added', arg);
    } else if (verb === 'sync') {
      const lanes = await frame.$$eval('#lanes tr', (r) => r.length);
      const before = ((await logText()).match(/priced /g) || []).length;
      await frame.click('#sync');
      await waitLog(/priced /g, before + lanes);
      await frame.waitForFunction(() => !document.querySelector('#lanes .warn.price'), null, { timeout: 30000 });
      console.log('synced', lanes, 'lanes');
    } else if (verb === 'check') {
      const before = ((await logText()).match(/: (MOVE|stay) /g) || []).length;
      await frame.click('#check');
      await waitLog(/: (MOVE|stay) /g, before + 1);
      await page.waitForTimeout(1500);
    } else if (verb === 'move') {
      const row = frame.locator('#lanes tr', { has: frame.locator(`.model:text-is("${arg}")`) });
      await row.locator('button', { hasText: 'Move to best' }).click();
      await waitLog(new RegExp('moved ' + arg.replace(/[.]/g, '\\.')));
      await page.waitForTimeout(1500);
    } else if (verb === 'shot') {
      await page.screenshot({ path: `/w/${arg}.png`, fullPage: true });
      console.log('screenshot', arg);
    }
  }
  console.log('--- page log ---\n' + (await logText()));
  await browser.close();
})().catch((e) => { console.error('UI FAIL:', e.message); process.exit(1); });

const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const { chromium } = require('playwright-core');

test('allowed groups apply to new and active models and survive failed saves', async t => {
  const browser = await chromium.launch();
  t.after(() => browser.close());
  const page = await browser.newPage({ colorScheme: 'dark' });
  page.setDefaultTimeout(4000);
  const errors = [];
  page.on('pageerror', error => errors.push(error.message));
  const groups = [
    { id: 10, name: 'Kiro', description: 'Not recommended for coding', rate: .05, cost_per_typical_request: .01 },
    { id: 53, name: 'Claude', rate: .8, cost_per_typical_request: .16 },
  ].map(g => ({ ...g, usable: true, health: 'healthy', cache_rate: .85 }));
  const model = 'claude-haiku-4-5';
  const state = { signed_in: true, lanes: [], naming: 'routed', fx_cny_per_usd: 7.1 };
  const writes = [];
  let fail = true;
  await page.route('**/*', route => {
    const req = route.request();
    const url = new URL(req.url());
    const path = url.pathname.split('/').pop();
    const body = req.postDataJSON();
    if (body && (path === 'groups' || path === 'lanes')) writes.push(body);
    if (path === 'prices') return route.fulfill({ json: { prices: [{model, fingerprint: 'test'}] } });
    if (['discover', 'price-unpriced', 'synced', model].includes(path)) return route.fulfill({ json: {} });
    if (!path) return route.fulfill({ contentType: 'text/html', body: readFileSync(join(__dirname, '../go/page.html'), 'utf8').replace('"/v0/management/kedaya"', '"/api/plugin-host/v0/management/kedaya"') });
    if (path === 'state') return route.fulfill({ json: state });
    if (path === 'catalog') return route.fulfill({ json: [{ model, ...groups[0], group_id: 10, group_name: 'Kiro', usable_groups: 2 }] });
    if (path === 'lanes') {
      state.lanes = [{ model, group_id: 53, group_name: 'Claude', rate: .8, published: 'kd-53/' + model, allowed_groups: body.allowed_groups[model] }];
      return route.fulfill({ json: { [model]: 'on group 53 Claude' } });
    }
    if (path === 'groups' && !body && url.searchParams.get('model') === model) return route.fulfill({ json: groups });
    if (path === 'groups' && body) {
      if (fail) {
        fail = false;
        return route.fulfill({ status: 409, json: { error: 'Sync prices first', needs_sync: true } });
      }
      Object.assign(state.lanes[0], { group_id: 10, group_name: 'Kiro', rate: .05, allowed_groups: body.allowed_groups });
      return route.fulfill({ json: { moved: !body.all, group_id: 10 } });
    }
    return route.abort();
  });
  await page.goto('https://omc.test/');
  await page.click('#welcome button');
  await page.click('#catalog .group-edit');
  await page.getByText('Not recommended for coding').click();
  assert.match(await page.innerText('#group-status'), /Starts on Claude/);
  await page.click('#save-groups');
  assert.match(await page.innerText('#catalog'), /53 Claude/);
  await page.click('#add');
  await page.click('#lanes .model');
  assert.deepEqual(writes[0], { add: [model], allowed_groups: { [model]: [53] } });
  const claude = page.getByLabel('Claude #53');
  await claude.uncheck();
  assert.equal(await page.isDisabled('#save-groups'), true);
  await page.getByLabel('Kiro #10').check();
  await page.click('#save-groups');
  await page.waitForSelector('#group-status.bad');
  assert.match(await page.innerText('#group-status'), /Sync prices/);
  await page.click('#group-status button');
  await page.waitForSelector('#group-status button', { state: 'detached' });
  assert.equal(await claude.isChecked(), false);
  await page.click('#save-groups');
  await page.waitForSelector('#lanes td:has-text("10 Kiro")');
  assert.deepEqual(writes[2], { model, from_group: 53, to_group: 10, allowed_groups: [10] });
  await page.setViewportSize({ width: 375, height: 680 });
  await page.click('#lanes .group-edit');
  await page.check('#all-groups');
  assert.equal(await page.locator('#groups').evaluate(el => el.scrollWidth <= el.clientWidth), true);
  await page.click('#save-groups');
  await page.waitForSelector('#lanes .group-edit:has-text("All groups")');
  assert.deepEqual(writes[3], { model, from_group: 10, to_group: 10, all: true });
  assert.deepEqual(errors, []);
});

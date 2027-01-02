const { chromium } = require(process.env.LLMGW_PLAYWRIGHT_DIR);
const assert = require('node:assert/strict');
const code = require('node:fs').readFileSync(0, 'utf8');
const url = process.argv[2];
(async () => {
  const browser = await chromium.launch({chromiumSandbox:true, args:['--mute-audio','--disable-background-networking']});
  const page = await browser.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('dialog', d => d.accept());
  page.setDefaultTimeout(8000);
  await page.route('**/*', route => route.request().url().startsWith(url + '/') ? route.continue() : route.abort());
  const press = async (selector, key='Enter') => {
    await page.locator(selector).waitFor({state:'visible'});
    await page.locator(selector).and(page.locator(':not(:disabled)')).press(key);
  };
  try {
    await page.goto(url);
    await page.fill('#code',code);
    await press('#code');
    await press('#list button');
    await page.getByText('from CLI',{exact:true}).waitFor();
    await press('#daily');
    await page.getByText('Input tokens: 5').waitFor();
    await press('#daily-close');
    await page.fill('#prompt','private offline phrase');
    await press('#daily');
    await press('#daily-offline summary');
    await page.fill('#draft-pass','different passphrase');
    await press('#local-save');
    await page.getByText('Encrypted on this browser.').waitFor();
    assert.ok(!JSON.stringify(await page.evaluate(() => Object.entries(localStorage))).includes('private offline phrase'));
    await page.reload();
    await press('#list button');
    await press('#daily');
    await press('#daily-offline summary');
    await page.fill('#draft-pass','different passphrase');
    await press('#local-open');
    await page.waitForFunction(() => document.querySelector('#prompt').value==='private offline phrase');
    await page.fill('#prompt','widget');
    await press('#prompt');
    await press('summary:text("View widget-js")');
    await press('button:text("Launch isolated widget")');
    const frame = page.frameLocator('#widget-view iframe');
    await frame.getByText('undefined:undefined').waitFor();
    await frame.getByText('Next').click();
    await frame.getByText('Done').waitFor();
    await press('#widget-close');
    await page.setViewportSize({width:380,height:720});
    await page.fill('#prompt','/live continue');
    await press('#prompt');
    await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('early'));
    await page.reload();
    await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('early'));
    await page.locator('#messages').getByText('early arrival',{exact:true}).waitFor();
    assert.equal(await page.locator('article.assistant').count(),3);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    for (const path of ['/api/status','/api/cache','/api/profile','/api/logs','/api/onboarding','/index.html']) {
      assert.ok([403,404].includes(await page.evaluate(async path => (await fetch(path)).status,path)));
    }
    await press('#logout');
    assert.equal(await page.locator('#messages article').count(),0);
    assert.deepEqual(errors,[]);
  } catch (error) {
    console.error(error.stack,errors,await page.locator('#notice').textContent(), await page.locator('#daily-status').textContent());
    process.exitCode = 1;
  } finally { await browser.close(); }
})();

const { chromium } = require(process.env.LLMGW_PLAYWRIGHT_DIR);
const assert = require('node:assert/strict');
const code = require('node:fs').readFileSync(0, 'utf8');
const url = process.argv[2];

(async () => {
  const browser = await chromium.launch({chromiumSandbox: true, args: ['--mute-audio', '--disable-background-networking']});
  try {
    const page = await browser.newPage();
    const errors = [];
    page.on('pageerror', error => errors.push(error.message));
    page.setDefaultTimeout(7000);
    await page.route('**/*', route => route.request().url().startsWith(url + '/') ? route.continue() : route.abort());
    await page.addInitScript(() => {
      window.captures = 0;
      window.played = 0;
      window.overlap = false;
      navigator.mediaDevices.getUserMedia = async () => {
        if (window.lastOutput && window.lastOutput.state !== 'closed') window.overlap = true;
        window.captures++;
        const context = new AudioContext({sampleRate: 24000});
        const source = context.createConstantSource();
        const sink = context.createMediaStreamDestination();
        source.connect(sink);
        source.start();
        const stream = sink.stream;
        window.track = stream.getAudioTracks()[0];
        if (window.pending) await new Promise(resolve => { window.deliver = resolve; });
        return stream;
      };
      AudioBufferSourceNode.prototype.start = function() {
        if (window.track.readyState !== 'ended') window.overlap = true;
        window.lastOutput = this.context;
        window.played++;
      };
    });
    await page.goto(url);
    await page.fill('#code', code);
    await page.click('#login button');
    await page.click('#new');
    await page.fill('#name', 'Synthetic voice');
    await page.click('#new-form .primary');
    await page.waitForSelector('#composer');
    await page.click('#media');
    await page.waitForSelector('#talk-hold');
    await page.setInputFiles('#media-file', {name:'example.txt', mimeType:'text/plain', buffer:Buffer.from('example')});
    await page.click('#media-upload');
    await page.waitForFunction(() => document.querySelector('#media-files').value !== '');
    await page.click('#media-get');
    await page.waitForSelector('#media-preview a');
    assert.equal(await page.textContent('#media-preview pre'), 'example');
    await page.click('#media-library summary');
    await page.selectOption('#talk-voice', 'say');
    assert.equal(await page.evaluate(() => window.captures), 0);
    const hold = async () => {
      await page.focus('#talk-hold');
      await page.keyboard.down('Space');
      await page.waitForFunction(() => document.querySelector('#talk-status').textContent === 'Recording');
    };
    await hold();
    await page.waitForTimeout(300);
    await page.keyboard.up('Space');
    await page.waitForFunction(() => document.querySelector('#talk-text').value === 'recognized');
    await page.click('#talk-send');
    await page.waitForFunction(() => window.played === 1);
    assert.equal(await page.textContent('#talk-result'), 'answer');
    await hold();
    await page.evaluate(() => window.track.dispatchEvent(new Event('ended')));
    await page.keyboard.up('Space');
    assert.equal(await page.evaluate(() => window.track.readyState), 'ended');
    assert.equal(await page.evaluate(() => window.overlap), false);
    await hold();
    await page.click('#talk-mute');
    await page.keyboard.up('Space');
    assert.equal(await page.evaluate(() => window.track.readyState), 'ended');
    await page.click('#talk-mute');
    await page.evaluate(() => { window.pending = true; });
    await page.focus('#talk-hold');
    await page.keyboard.down('Space');
    await page.waitForFunction(() => window.deliver);
    await page.keyboard.up('Space');
    await page.evaluate(() => window.deliver());
    await page.waitForFunction(() => window.track.readyState === 'ended');
    await page.click('#media-close');
    await page.waitForSelector('#messages .assistant');
    assert.equal(await page.locator('#messages .assistant').count(), 1);
    await page.reload();
    await page.click('#media');
    await page.waitForSelector('#talk-hold');
    assert.equal(await page.evaluate(() => window.captures), 0);
    assert.equal(await page.inputValue('#talk-text'), '');
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
})().catch(error => { console.error(error); process.exitCode = 1; });

const fs = require('node:fs');
const path = require('node:path');

function render(source) {
    const input = document.implementation.createHTMLDocument('');
    input.documentElement.innerHTML = source;
    const elements = new Set((
        'a abbr address article aside b bdi bdo blockquote br caption cite code col colgroup ' +
        'dd del details dfn div dl dt em figcaption figure footer h1 h2 h3 h4 h5 h6 header ' +
        'hgroup hr i ins kbd label li main mark nav ol p pre q rp rt ruby s samp section ' +
        'small span strong style sub summary sup table tbody td tfoot th thead time tr u ul var wbr'
    ).split(' '));
    const attributes = ['class', 'id', 'hidden', 'style', 'dir', 'lang', 'open', 'colspan', 'rowspan'];

    function copy(from, to) {
        for (const name of attributes) {
            if (from.hasAttribute(name)) to.setAttribute(name, from.getAttribute(name));
        }
        for (const node of from.childNodes) {
            if (node.nodeType === Node.TEXT_NODE) {
                to.append(node.data);
            } else if (node instanceof HTMLElement && elements.has(node.localName)) {
                const child = document.createElement(node.localName);
                copy(node, child);
                to.append(child);
            }
        }
    }

    for (const style of input.head.querySelectorAll('style')) {
        const sheet = document.createElement('style');
        sheet.textContent = style.textContent;
        document.head.append(sheet);
    }
    copy(input.body, document.body);
    return document.body.getClientRects().length ? document.body.innerText : '';
}

async function preview() {
    const [, directory, width, height, maxBytes, timeout] = process.argv;
    const manifest = JSON.parse(fs.readFileSync(path.join(directory, 'package.json'), 'utf8'));
    if (manifest.name !== 'playwright') throw new Error('expected the Playwright package');
    const source = fs.readFileSync(0, 'utf8');
    const { chromium } = require(path.join(directory, 'index.js'));
    const browser = await chromium.launch({
        chromiumSandbox: true,
        headless: true,
        timeout: Number(timeout),
        args: ['--disable-background-networking', '--host-resolver-rules=MAP * ~NOTFOUND'],
    });
    try {
        const context = await browser.newContext({
            viewport: { width: Number(width), height: Number(height) },
            javaScriptEnabled: false,
            offline: true,
            serviceWorkers: 'block',
            acceptDownloads: false,
        });
        await context.route('**/*', route => route.abort());
        const page = await context.newPage();
        await page.setContent(`<!doctype html><meta http-equiv="Content-Security-Policy"
            content="default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'"><body></body>`);
        const text = await page.evaluate(render, source);
        if (page.url() !== 'about:blank' || page.frames().length !== 1 || context.pages().length !== 1) {
            throw new Error('unexpected preview navigation');
        }
        return Buffer.from(text).subarray(0, Number(maxBytes) + 1);
    } finally {
        await browser.close();
    }
}

preview().then(text => process.stdout.write(text)).catch(() => { process.exitCode = 1; });
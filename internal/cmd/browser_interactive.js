const fs = require('node:fs');
const http = require('node:http');
const https = require('node:https');
const path = require('node:path');
const { randomUUID } = require('node:crypto');
const { createInterface } = require('node:readline');
const lines = createInterface({ input: process.stdin, crlfDelay: Infinity })[Symbol.asyncIterator]();
const send = value => process.stdout.write(JSON.stringify(value) + '\n');
const maxBytes = 8 << 20;

async function read() {
    const line = await lines.next();
    if (line.done) throw new Error('disconnected');
    return JSON.parse(line.value);
}

class Rejected extends Error {}

async function confirm(detail) {
    send({ review: detail });
    if ((await read()).approved !== true) throw new Rejected('denied by operator');
}

// Chromium has no usable direct proxy. Only intercepted requests go through
// this bounded relay, with TLS verification against the original hostname.
async function relay(route, config, writable, tab) {
    const request = route.request();
    const url = new URL(request.url());
    if (!Object.hasOwn(config.pins, url.origin) || url.username || url.password ||
        !['http:', 'https:'].includes(url.protocol) ||
        (!['GET', 'HEAD', 'OPTIONS'].includes(request.method()) && !writable)) {
        return route.abort('blockedbyclient');
    }
    const headers = await request.allHeaders();
    for (const key of ['host', 'connection', 'proxy-authorization', 'proxy-connection', 'upgrade',
        'authorization', 'transfer-encoding', 'accept-encoding', 'content-length']) delete headers[key];
    headers.host = url.host;
    headers['accept-encoding'] = 'identity';
    const body = request.postDataBuffer();
    if (body?.length > maxBytes + 65536) return route.abort();
    if (body) headers['content-length'] = String(body.length);
    const secure = url.protocol === 'https:';
    const response = await new Promise((resolve, reject) => {
        const req = (secure ? https : http).request({
            host: config.pins[url.origin], port: url.port || (secure ? 443 : 80),
            servername: secure ? url.hostname : undefined, path: url.pathname + url.search,
            method: request.method(), headers, agent: false, signal: AbortSignal.timeout(config.timeout),
        }, resolve);
        req.on('error', reject);
        req.end(body);
    });
    const chunks = [];
    let size = 0;
    for await (const chunk of response) {
        size += chunk.length;
        if (size > maxBytes) throw new Rejected('response too large');
        chunks.push(chunk);
    }
    const result = {};
    for (const [name, value] of Object.entries(response.headers)) {
        if (!['connection', 'transfer-encoding', 'content-length', 'keep-alive', 'alt-svc'].includes(name)) {
            result[name] = Array.isArray(value) ? value.join('\n') : value;
        }
    }
    if (result.location) {
        const target = new URL(result.location, url);
        if (!Object.hasOwn(config.pins, target.origin) || target.username || target.password) return route.abort();
    }
    const payload = Buffer.concat(chunks);
    if (tab && (tab.capture === url.href || /^attachment\b/i.test(result['content-disposition'] || ''))) {
        if (!writable || tab.downloads.size >= 4 || response.statusCode !== 200) return route.abort();
        tab.downloads.set(randomUUID(), { payload, origin: url.origin });
        return route.fulfill({ status: 204 });
    }
    await route.fulfill({ status: response.statusCode, headers: result, body: payload });
}

function describe(element) {
    const tag = element.localName;
    const type = element.type;
    const label = element.getAttribute('aria-label') || element.labels?.[0]?.innerText ||
        (['button', 'a'].includes(tag) ? element.innerText : '') || element.getAttribute('placeholder') || '';
    const sensitive = type === 'password' || type === 'email' || /password|passcode|secret|token|credit.?card|cc-|cvc|otp|one.time|pin\b|username|login|authenticat/i
        .test([element.autocomplete, element.name, element.id, label].join(' '));
    const roles = { button: 'button', a: 'link', select: 'combobox', textarea: 'textbox' };
    const inputs = { file: 'file', checkbox: 'checkbox', radio: 'radio', submit: 'button', button: 'button' };
    const role = element.getAttribute('role') || roles[tag] || inputs[type] || 'textbox';
    return {
        role, name: sensitive ? 'manual input' : label.slice(0, 160), sensitive, tag, type,
        download: tag === 'a' && element.hasAttribute('download'),
        target: element.href || element.formAction || element.form?.action || '',
        editable: !sensitive && (tag === 'textarea' || tag === 'input' && ['text', 'search', 'number', 'url', 'date'].includes(type)),
    };
}

async function run() {
    const directory = process.argv[1];
    const manifest = JSON.parse(fs.readFileSync(path.join(directory, 'package.json'), 'utf8'));
    if (manifest.name !== 'playwright') throw new Error('invalid package');
    const { chromium } = require(path.join(directory, 'index.js'));
    const config = await read();
    const deny = http.createServer((_, res) => res.writeHead(403).end());
    deny.on('connect', (_, socket) => socket.destroy());
    await new Promise((resolve, reject) => deny.on('error', reject).listen(0, '127.0.0.1', resolve));
    deny.unref();
    const browser = await chromium.launch({
        headless: false, chromiumSandbox: true, timeout: config.timeout,
        proxy: { server: `http://127.0.0.1:${deny.address().port}`, bypass: '<-loopback>' },
        args: ['--disable-background-networking', '--disable-quic', '--disable-extensions',
            '--host-resolver-rules=MAP * ~NOTFOUND', '--force-webrtc-ip-handling-policy=disable_non_proxied_udp'],
    });
    try {
        const context = await browser.newContext({
            viewport: { width: 1280, height: 720 }, serviceWorkers: 'block', permissions: [],
            storageState: config.storage || undefined, acceptDownloads: false,
        });
        context.setDefaultTimeout(config.timeout);
        const tabs = new Map();
        let manual = false;
        let writing = null;
        await context.routeWebSocket('**/*', socket => socket.close());
        await context.route('**/*', async route => {
            try {
                const source = route.request().frame().page();
                const tab = Array.from(tabs.values()).find(item => item.page === source);
                await relay(route, config, manual || writing === source, tab);
            } catch {
                await route.abort('failed');
            }
        });
        context.on('page', page => {
            if (tabs.size >= 8) {
                void page.close();
                return;
            }
            const tab = { id: randomUUID(), page, refs: new Map(), downloads: new Map() };
            tabs.set(tab.id, tab);
            page.on('close', () => tabs.delete(tab.id));
            page.on('framenavigated', frame => {
                if (frame === page.mainFrame()) tab.refs.clear();
            });
            page.on('dialog', dialog => {
                tab.dialog = dialog;
                tab.notify?.();
            });
        });

        const view = tab => ({
            tab: tab.id, origin: new URL(tab.page.url()).origin,
            dialog: tab.dialog?.type(), downloads: Array.from(tab.downloads.keys()),
        });
        async function execute({ command: c, upload, digest }) {
            if (c.action === 'revoke' || c.action === 'close') {
                if (c.action === 'revoke') await confirm('Revoke this profile, close its tabs and invalidate saved browser state');
                const storage = c.action === 'close' && config.persistent ? await context.storageState() : undefined;
                return { done: true, storage, result: c.action };
            }
            if (c.action === 'list') return { result: Array.from(tabs.values(), view) };
            if (c.action === 'new') {
                if (tabs.size >= 8) throw new Rejected('tab capacity reached');
                const page = await context.newPage();
                return { result: view(Array.from(tabs.values()).find(t => t.page === page)) };
            }
            const tab = tabs.get(c.tab);
            if (!tab) throw new Rejected('unknown tab');
            const page = tab.page;
            const origin = new URL(page.url()).origin;
            if (c.action === 'close_tab') {
                await page.close();
                return { result: 'closed' };
            }
            if (c.action === 'dialog') {
                const dialog = tab.dialog;
                if (!dialog || !['accept', 'dismiss'].includes(c.value)) throw new Rejected('expected a pending dialog');
                if (c.value === 'accept') {
                    await confirm(`Accept ${dialog.type()} at ${origin}: ${dialog.message().slice(0, 1024)}`);
                    writing = page;
                    await dialog.accept();
                } else {
                    await dialog.dismiss();
                }
                if (tab.dialog === dialog) delete tab.dialog;
                return { result: view(tab) };
            }
            if (tab.dialog) throw new Rejected('resolve pending dialog first');
            if (c.action === 'navigate') {
                const url = new URL(c.url);
                if (!['https:', 'http:'].includes(url.protocol) || url.username || url.password ||
                    !Object.hasOwn(config.pins, url.origin)) throw new Rejected('origin not approved');
                tab.refs.clear();
                await page.goto(url.href, { waitUntil: 'domcontentloaded' });
                return { result: view(tab) };
            }
            if (!Object.hasOwn(config.pins, origin)) throw new Rejected('navigate to an approved origin first');
            if (c.action === 'handoff') {
                tab.refs.clear();
                await page.bringToFront();
                await confirm(`Take over the dedicated browser at ${origin}. Automation pauses until you return control.`);
                manual = true;
                try {
                    await confirm('Inspect the visible page. Return control to automation, allowing visible page text to be read.');
                } catch {
                    return { result: 'control not returned; browser closed', done: true };
                } finally {
                    manual = false;
                    for (const item of tabs.values()) item.refs.clear();
                }
                return { result: view(tab) };
            }
            if (c.action === 'snapshot') {
                for (const entry of tab.refs.values()) await entry.element.dispose();
                tab.refs.clear();
                const text = await page.evaluate(() => {
                    const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
                    let value = '';
                    while (walker.nextNode() && value.length < 32768) {
                        const parent = walker.currentNode.parentElement;
                        if (!parent || parent.closest('script,style,noscript,input,select,textarea,[contenteditable],[hidden],[aria-hidden=true]') ||
                            !parent.checkVisibility({ visibilityProperty: true, opacityProperty: true })) continue;
                        value += ' ' + walker.currentNode.data.trim();
                    }
                    return value.trim().slice(0, 32768);
                });
                const elements = [];
                const locator = page.locator('a[href],button,input,textarea,select,[role=button],[role=link],[role=checkbox]');
                const count = await locator.count();
                for (let i = 0; i < Math.min(count, 128); i++) {
                    const element = await locator.nth(i).elementHandle();
                    if (!await element.isVisible()) continue;
                    const meta = await element.evaluate(describe);
                    const ref = randomUUID();
                    tab.refs.set(ref, { element, meta, url: page.url() });
                    elements.push({ ref, role: meta.role, name: meta.name, editable: meta.editable, manual: meta.sensitive });
                }
                return { result: { ...view(tab), text, elements, truncated: count > 128 || text.length === 32768 } };
            }
            if (c.action === 'screenshot' || c.action === 'download') {
                let data;
                if (c.action === 'screenshot') {
                    const url = page.url();
                    await confirm(`Save screenshot from ${origin} to workspace file ${c.file}`);
                    if (url !== page.url()) throw new Rejected('page changed during review');
                    data = await page.screenshot({ type: 'png', mask: [page.locator('input,select,textarea,[contenteditable],iframe')] });
                } else {
                    const item = tab.downloads.get(c.ref);
                    if (!item) throw new Rejected('unknown download');
                    await confirm(`Save download ${c.ref} (${item.payload.length} bytes) from ${item.origin} to workspace file ${c.file}`);
                    data = item.payload;
                    tab.downloads.delete(c.ref);
                }
                if (data.length > maxBytes) throw new Rejected('oversized file');
                return { file: data.toString('base64'), result: { file: c.file, bytes: data.length } };
            }
            const entry = tab.refs.get(c.ref);
            if (!entry) throw new Rejected('take another snapshot');
            const { element, meta } = entry;
            if (meta.sensitive) throw new Rejected('manual handoff required');
            if (c.action === 'click' || c.action === 'upload') {
                const file = c.action === 'upload' ? ` ${c.file} SHA256 ${digest}` : '';
                await confirm(`${c.action}${file} at ${origin}: ${meta.role} ${meta.name} ${meta.target}`);
            }
            if (page.url() !== entry.url || !await element.isVisible() ||
                JSON.stringify(await element.evaluate(describe)) !== JSON.stringify(meta)) throw new Rejected('stale reference');
            if (c.action === 'fill' && meta.editable) {
                await element.fill(c.value ?? '');
            } else if (c.action === 'select' && meta.tag === 'select') {
                await element.selectOption({ label: c.value });
            } else if (c.action === 'upload' && meta.type === 'file' && typeof upload === 'string') {
                writing = page;
                await element.setInputFiles({ name: path.basename(c.file), mimeType: 'application/octet-stream', buffer: Buffer.from(upload, 'base64') });
            } else if (c.action === 'click' && meta.download) {
                const target = new URL(meta.target);
                if (!['http:', 'https:'].includes(target.protocol) || !Object.hasOwn(config.pins, target.origin) || target.username || target.password) throw new Rejected('invalid download origin');
                writing = page;
                tab.capture = target.href;
                const before = tab.downloads.size;
                try {
                    await page.evaluate(url => fetch(url, { mode: 'no-cors' }).then(() => null), target.href);
                } finally {
                    delete tab.capture;
                }
                if (before === tab.downloads.size) throw new Rejected('download unavailable');
            } else if (c.action === 'click' && meta.type !== 'file') {
                writing = page;
                const signal = new Promise(resolve => { tab.notify = resolve; });
                try {
                    await Promise.race([element.click(), signal]);
                } finally {
                    delete tab.notify;
                }
            } else {
                throw new Rejected('unsupported action or field');
            }
            return { result: view(tab) };
        }
        send({ result: 'ready' });
        for (;;) {
            const request = await read();
            try {
                const reply = await execute(request);
                send(reply);
                if (reply.done) break;
            } catch (err) {
                send({ error: err instanceof Rejected ? err.message : 'browser operation failed or timed out' });
            } finally {
                writing = null;
            }
        }
    } finally {
        await browser.close();
        deny.close();
    }
}

run().then(() => process.stdin.destroy()).catch(() => { process.exitCode = 1; process.stdin.destroy(); });

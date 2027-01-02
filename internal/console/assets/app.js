import { icons, createParser } from './vendor.js';
import { cacheDetails, cacheTables, dashboard, resetGraphs } from './dashboard.js';
import { signIn } from './signin.js';
import { workflowView } from './workflows.js';
import { inferenceView } from './inference.js';
import { setupCommands } from './setup.js';

const byID = id => document.getElementById(id);
const show = (id, visible) => { byID(id).hidden = !visible; };
const text = (id, value) => { byID(id).textContent = value; };
const date = value => value ? new Date(value).toLocaleDateString() : 'Never';
const pages = ['overview', 'live-requests', 'failures', 'models', 'pools', 'cache', 'telemetry', 'costs', 'workflows', 'profile', 'keys', 'administration'];
const workflows = workflowView({ api, byID, show, text, element });
const inference = inferenceView({ api, byID, show, text, element, workflows, dirty,
  saved: () => { revision = undefined; refresh().catch(report); } });
let adminKey = '';
let snapshot;
let currentPage;
let refreshing = false;
let refreshTimer;
let paused = false;
let controlling = false;

function element(tag, content, className) {
  const node = document.createElement(tag);
  if (content != null) node.textContent = content;
  if (className) node.className = className;
  return node;
}

function row(container, values) {
  const entry = element('tr');
  for (const value of values) {
    const cell = element('td');
    cell.append(value);
    entry.append(cell);
  }
  container.append(entry);
}

async function api(path, options = {}) {
  const response = await fetch(`/api/${path}`, {
    ...options, redirect: 'error', cache: 'no-store', credentials: 'omit',
    headers: { ...options.headers, Authorization: `Bearer ${adminKey}` },
  });
  if (!response.ok) {
    const body = await response.text();
    let message = body.trim();
    if (response.headers.get('content-type')?.includes('application/json')) {
      message = JSON.parse(body).error?.message;
    }
    if (response.status === 401 && response.headers.get('X-LLMGW-Listener') === 'required') {
      inference.loadListeners();
    } else if (response.status === 401 && snapshot) {
      adminKey = '';
      generation?.abort();
      byID('listener').value = '';
      byID('token').value = '';
      snapshot = null;
      location.reload();
    }
    throw new Error(message || `Request failed (${response.status})`);
  }
  if (response.headers.get('X-LLMGW-Settings') === 'failed') text('flow-notice', 'Could not save the listener preference.');
  return response;
}

function connection(label, state) {
  text('state', label);
  byID('connection').className = state;
}

async function refresh() {
  if (!adminKey || refreshing) return;
  refreshing = true;
  byID('refresh').disabled = true;
  try {
    const key = adminKey;
    const status = await (await api('status', snapshot ? { signal: AbortSignal.timeout(snapshot.timeout_ms) } : {})).json();
    if (key !== adminKey) return;
    const changed = snapshot && snapshot.server_state !== status.server_state;
    snapshot = status;
    const running = status.server_state === 'running';
    const label = status.server_state[0].toUpperCase() + status.server_state.slice(1);
    connection(paused ? 'Paused' : running ? 'Live' : label, paused ? '' : running ? 'live' : 'lost');
    document.querySelectorAll('.profile-name').forEach(node => { node.textContent = snapshot.profile; });
    text('identity', `${status.profile} / ${status.listen}`);
    const monitored = running && status.keyed;
    show('live-link', monitored);
    show('live-summary', monitored);
    inference.status(status);
    if (currentPage && document.querySelector('nav [aria-current]')?.hidden) navigate();
    if (!running) {
      byID('listener').value = '';
      byID('create').disabled = true;
      byID('entries').replaceChildren();
    }
    if (changed && currentPage === 'keys') loadKeys().catch(report);
    renderChanges();
    redraw();
    if (currentPage === 'cache') await loadCache();
  } catch (error) {
    if (adminKey) connection('Offline', 'lost');
    throw error;
  } finally {
    refreshing = false;
    clearTimeout(refreshTimer);
    if (snapshot && adminKey && !paused) refreshTimer = setTimeout(poll, snapshot.refresh_ms);
    byID('refresh').disabled = false;
  }
}

function redraw() {
  if (snapshot && currentPage) dashboard(snapshot, currentPage, controlling);
}
for (const id of ['model-filter', 'pool-filter', 'progress-filter', 'failure-filter', 'cost-filter', 'model-pool', 'time-window']) byID(id).oninput = redraw;
for (const id of ['cost-items', 'cost-models']) {
  byID(id).onclick = () => {
    byID('cost-items').setAttribute('aria-pressed', String(id === 'cost-items'));
    byID('cost-models').setAttribute('aria-pressed', String(id === 'cost-models'));
    byID('cost-filter').value = '';
    redraw();
  };
}
window.addEventListener('themechange', () => { resetGraphs(); redraw(); });

const viewer = byID('file-dialog');
const previewTabs = [byID('details-tab'), byID('contents-tab')];
let inventoryRequest, previewRequest, openFile;
function closePreview() {
  previewRequest?.abort();
  openFile = null;
  viewer.close();
  for (const id of ['file-title', 'file-info', 'file-message', 'file-numbers', 'file-content', 'document-info']) text(id, '');
}
byID('close-file').onclick = closePreview;
viewer.oncancel = closePreview;
function preview(file) {
  openFile = file;
  text('file-title', file.label || file.path);
  text('file-info', file.label ? file.name : `${file.name} | Lines ${file.start}-${file.end}`);
  selectPreview(previewTabs[0]);
  viewer.showModal();
}
for (const tab of previewTabs) {
  tab.onclick = () => {
    if (tab.tabIndex !== 0 || byID('file-message').textContent) selectPreview(tab);
  };
  tab.onkeydown = event => {
    if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
    event.preventDefault();
    const index = event.key === 'Home' ? 0 : event.key === 'End' ? 1 : 1 - previewTabs.indexOf(tab);
    previewTabs[index].focus();
    previewTabs[index].click();
  };
}
async function selectPreview(selected, updating = false) {
  previewRequest?.abort();
  const file = openFile;
  const contents = selected === byID('contents-tab');
  for (const tab of previewTabs) {
    tab.setAttribute('aria-selected', String(tab === selected));
    tab.tabIndex = tab === selected ? 0 : -1;
  }
  show('file-details', !contents);
  if (!updating) {
    show('file-view', false);
    for (const id of ['file-message', 'file-numbers', 'file-content']) text(id, '');
    if (!contents && byID('document-info').hasChildNodes()) return;
  }
  if (!contents && !file.label) return cacheDetails(file);

  const request = previewRequest = new AbortController();
  const ref = encodeURIComponent(file.label || file.ref);
  if (!updating) text('file-message', contents ? 'Loading contents...' : 'Loading details...');
  try {
    const signal = AbortSignal.any([request.signal, AbortSignal.timeout(snapshot.timeout_ms)]);
    const data = await (await api(`cache/${ref}${contents ? '?view=contents' : ''}`, {signal})).json();
    if (request.signal.aborted) return;
    text('file-message', '');
    if (!contents) return cacheDetails(file, data);
    if (typeof data.text !== 'string') throw new Error('Contents unavailable');
    show('file-numbers', !file.label);
    if (!file.label) {
      text('file-numbers', Array.from({length: file.end - file.start + 1}, (_, index) => file.start + index).join('\n'));
    }
    text('file-content', data.text);
    show('file-view', true);
    if (!updating) byID('file-view').scrollTo(0, 0);
  } catch (error) {
    if (!request.signal.aborted) text('file-message', error.message);
  }
}
function clearCacheView(message) {
  inventoryRequest?.abort();
  closePreview();
  text('cache-error', '');
  cacheTables([], preview, message);
}
async function loadCache() {
  if (snapshot.server_state !== 'running') return clearCacheView('Gateway is not running');
  if (!snapshot.cache?.quota) return clearCacheView('Planner cache disabled');
  inventoryRequest?.abort();
  const request = inventoryRequest = new AbortController();
  try {
    const signal = AbortSignal.any([request.signal, AbortSignal.timeout(snapshot.timeout_ms)]);
    const rows = await (await api('cache', {signal})).json();
    if (request.signal.aborted) return;
    if (openFile?.label) {
      const current = rows.flatMap(row => row.items || []).find(item => item.label === openFile.label);
      if (!current?.details) closePreview();
      else if (current.live !== openFile.live || (current.live && current.accessed !== openFile.accessed)) {
        openFile = { ...current, name: openFile.name };
        const tab = previewTabs.find(tab => tab.tabIndex === 0);
        if (tab === byID('contents-tab')) text('document-info', '');
        selectPreview(tab, true);
      }
    } else if (openFile && !rows.some(row => row.ranges.some(range => range.ref === openFile.ref))) closePreview();
    text('cache-error', '');
    cacheTables(rows, preview);
  } catch (error) {
    if (request.signal.aborted) return;
    clearCacheView('Cache unavailable');
    text('cache-error', error.message);
  }
}

const source = byID('source');
let initial;
let revision;
let newline;
let applying = false;
function renderChanges() {
  const change = snapshot?.profile_change;
  show('changes', Boolean(change));
  if (!change) return;
  const fields = change.fields?.join(', ') || '';
  const canApply = snapshot.server_state === 'running' && ['pending', 'failed'].includes(change.state);
  const notices = {
    pending: ['Saved changes awaiting reload', fields],
    draining: ['Reload in progress', snapshot.active ? `Finishing ${snapshot.active.toLocaleString()} active request${snapshot.active === 1 ? '' : 's'}. New requests are paused.` : 'Preparing workers. New requests are paused.'],
    restart: ['Restart the gateway in Administration to apply these changes', fields],
    invalid: ['Cannot load the saved profile', 'The current configuration is still active. Check the file and correct any errors.'],
    failed: ['Reload failed. The previous profile is still active.', fields],
  };
  const [title, detail] = notices[change.state];
  byID('changes').dataset.state = change.state;
  text('change-title', title);
  text('change-detail', detail + (canApply && change.clear_cache ? '. Reloading clears saved planner work.' : ''));
  show('apply-profile', canApply);
  byID('apply-profile').disabled = applying || !snapshot.profile_revision;
}
byID('apply-profile').onclick = async () => {
  const target = snapshot.profile_revision;
  const warning = snapshot.profile_change.clear_cache ? ' Saved planner work will be cleared.' : '';
  if (!confirm(`Pause new requests, finish active work and reload the saved profile?${warning}`)) return;
  applying = true;
  byID('apply-profile').disabled = true;
  try {
    await api('reload', { method: 'POST', headers: { 'If-Match': target } });
    text('alert', '');
  } catch (error) {
    report(error);
  } finally {
    applying = false;
    await refresh().catch(report);
  }
};
function dirty() { return revision && initial !== source.value; }
const setupCommand = setupCommands({ api, byID, element, show, text, dirty, copyKey,
  saved: () => { revision = undefined; refresh().catch(report); } });
byID('guide-onboarding').onclick = () => {
  location.hash = 'chat';
  setupCommand('/setup');
};
byID('check-onboarding').onclick = async () => {
  const output = byID('onboarding-report');
  output.replaceChildren();
  try {
    const report = await (await api('onboarding')).json();
    const c = report.checks;
    for (const [name, state] of Object.entries(report.accounts)) output.append(element('p', `Account ${name}: ${state}`));
    for (const [name, state] of Object.entries(report.providers)) {
      const line = element('p', `Model ${name}: ${state} `);
      if (['configured','hosted'].includes(state)) {
        const probe = element('button','Verify Chat');
        probe.onclick = async () => {
          if (!confirm(`Send a real Chat capability probe to ${name}? This can incur provider charges.`)) return;
          probe.disabled = true;
          try {
            await api('onboarding',{method:'POST',headers:{'Content-Type':'application/json'},
              body:JSON.stringify({model:name,revision:report.revision,reviewed:true})});
            line.append(' Verified.');
          } catch (error) { line.append(' '+error.message); }
          finally { probe.disabled = false; }
        };
        line.append(probe);
      }
      output.append(line);
    }
    output.append(element('p',`Agents: ${c.agents}; templates: ${c.templates}. Add one in Guided setup / Advanced policies.`),
      element('p',`Daily chat ${c.daily ? 'enabled' : 'off'}; WebChat ${c.webchat ? 'enabled' : 'off'}; daily users: ${c.daily_users || 0}.`),
      element('p',`Live MCP grants: ${c.mcp_live_leases || 0}; configured connections: ${c.mcp_configured || 0}; registered channels: ${c.channels_configured || 0}.`),
      element('p',`Control ${c.control ? 'enabled' : 'off'}; pairing users: ${c.pairing_users || 0}; online devices: ${c.devices_online || 0}; online nodes: ${c.nodes_online || 0}.`));
    if (report.example) {
      output.append(element('p','Review scopes and save this example as grant.json. On the gateway, the owner runs llmgw control invite --input grant.json using their listener key. Transfer the resulting JSON privately, then run llmgw control pair --input invite.json --identity DEVICE --address URL. Refresh to check presence.'),
        element('pre',JSON.stringify(report.example,null,2)));
    }
  } catch (error) { report(error); }
};
function lineNumbers() {
  const count = source.value.split('\n').length;
  text('lines', Array.from({ length: count }, (_, index) => index + 1).join('\n'));
  byID('lines').scrollTop = source.scrollTop;
  byID('save').disabled = !dirty();
}
source.onscroll = () => { byID('lines').scrollTop = source.scrollTop; };
source.oninput = () => {
  lineNumbers();
  byID('save-result').className = 'muted';
  text('save-result', dirty() ? 'Unsaved changes' : '');
};
async function loadProfile() {
  if (dirty() && !confirm('Discard unsaved changes and reload the profile?')) return;
  const response = await api('profile');
  const data = await response.text();
  newline = data.includes('\r\n') ? '\r\n' : '\n';
  revision = response.headers.get('etag');
  source.value = data;
  initial = source.value;
  source.disabled = false;
  source.oninput();
}
byID('reload').onclick = () => loadProfile().catch(report);
byID('save').onclick = async () => {
  if (!dirty() || !confirm('Back up and replace the saved profile?')) return;
  byID('save').disabled = byID('reload').disabled = source.readOnly = true;
  try {
    const response = await api('profile', {
      method: 'PUT', headers: { 'If-Match': revision, 'Content-Type': 'text/plain' },
      body: source.value.replaceAll('\n', newline),
    });
    initial = source.value;
    revision = response.headers.get('etag');
    const result = response.status === 204 ? {} : await response.json();
    byID('save-result').className = 'muted';
    const saved = snapshot.server_state !== 'running' ? 'Saved for next start.' : result.state === '' ? 'Saved. Profile is active.' : 'Saved.';
    text('save-result', result.backup ? `${saved} Backup: ${result.backup}` : 'No changes');
    await refresh().catch(report);
  } catch (error) {
    byID('save-result').className = 'error';
    text('save-result', error.message);
  } finally {
    byID('reload').disabled = source.readOnly = false;
    byID('save').disabled = !dirty();
  }
};
window.addEventListener('beforeunload', event => {
  if (dirty()) { event.preventDefault(); event.returnValue = true; }
});

const dialog = byID('key-dialog');
const keyForm = byID('key-form');
let keyAction;
function openKey(action, key = {}) {
  const create = action === 'create';
  const title = { create: 'Create key', rotate: 'Rotate key', delete: 'Delete key' }[action];
  keyForm.reset();
  keyAction = { action, username: key.username, name: key.name };
  text('key-title', title);
  text('issue', title);
  text('key-error', '');
  show('fields', create);
  show('issue', true);
  show('issued', false);
  byID('issue').className = action === 'delete' ? 'primary danger' : 'primary';
  byID('name').required = byID('duration').required = create;
  const label = [key.username, key.name].filter(Boolean).join('/');
  text('warning', create ? '' : `${title} ${label}? The current token will stop working immediately.`);
  dialog.showModal();
}
function actionButton(action, icon, key) {
  const button = element('button', null, 'icon');
  button.title = `${action === 'rotate' ? 'Rotate' : 'Delete'} ${key.name}`;
  button.setAttribute('aria-label', button.title);
  const image = element('i');
  image.dataset.lucide = icon;
  button.append(image);
  button.onclick = () => openKey(action, key);
  return button;
}
async function loadKeys() {
  byID('entries').replaceChildren();
  byID('create').disabled = true;
  show('key-list', false);
  if (snapshot.server_state !== 'running') {
    text('vault', 'Gateway offline');
    text('key-empty', 'Key management is unavailable while stopped.');
    return;
  }
  if (!snapshot.keyed) {
    text('vault', 'No vault configured');
    text('key-empty', 'The running gateway has API key authentication disabled.');
    return;
  }
  const { version, writable, keys, default_duration } = await (await api('keys')).json();
  byID('duration').defaultValue = default_duration;
  text('vault', `Vault v${version} / ${keys.length} keys${writable ? '' : ' / Read-only'}`);
  text('key-empty', keys.length ? '' : 'No API keys');
  byID('create').disabled = !writable;
  show('key-list', keys.length > 0);
  for (const key of keys) {
    const actions = element('div', null, 'actions');
    if (writable) {
      if (key.status === 'active') actions.append(actionButton('rotate', 'rotate-cw', key));
      actions.append(actionButton('delete', 'trash-2', key));
    }
    row(byID('entries'), [key.name, key.username || 'Unassigned', date(key.created), key.duration,
      date(key.expires), element('span', key.status, `pill ${key.status}`), actions]);
  }
  icons();
}
byID('create').onclick = () => openKey('create');
byID('close-dialog').onclick = () => dialog.close();
dialog.onclose = () => { byID('token').value = ''; keyForm.reset(); };
dialog.oncancel = event => { if (byID('issue').disabled) event.preventDefault(); };
async function copyKey(input, status) {
  try {
    await navigator.clipboard.writeText(input.value);
    status.textContent = 'Copied';
  } catch {
    input.select();
    status.textContent = 'Clipboard unavailable. Key selected.';
  }
}
byID('copy').onclick = () => copyKey(byID('token'), byID('warning'));
keyForm.onsubmit = async event => {
  event.preventDefault();
  if (byID('issue').hidden || byID('issue').disabled) return;
  byID('issue').disabled = byID('close-dialog').disabled = true;
  if (keyAction.action === 'create') {
    for (const field of ['name', 'username', 'duration']) keyAction[field] = byID(field).value.trim();
  }
  try {
    const response = await api('keys', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(keyAction) });
    if (response.status === 204) {
      dialog.close();
    } else {
      byID('token').value = await response.text();
      show('issued', true);
      show('fields', false);
      show('issue', false);
      text('key-title', 'Key issued');
      text('key-error', '');
      text('warning', '');
    }
    loadKeys().catch(report);
  } catch (error) {
    text('key-error', error.message);
  } finally {
    byID('issue').disabled = byID('close-dialog').disabled = false;
  }
};

const thread = byID('thread');
const message = byID('message');
let history = [];
let generation;
let followReplies = true;
thread.onscroll = () => {
  if (snapshot && thread.clientHeight) followReplies = thread.scrollHeight - thread.scrollTop - thread.clientHeight <= snapshot.scroll_margin;
};
new ResizeObserver(() => {
  if (followReplies && thread.clientHeight) thread.scrollTop = thread.scrollHeight;
}).observe(thread);
function bubble(role, value) {
  const article = element('article', null, role);
  const content = element('span', value);
  if (role === 'assistant') article.append(element('strong', 'llmgw'));
  article.append(content);
  thread.append(article);
  followReplies = true;
  thread.scrollTop = thread.scrollHeight;
  return content;
}
async function readReply(response, output) {
  const route = response.headers.get('X-LLMGW-Endpoint');
  if (route) output.previousSibling.textContent = `llmgw / ${route}`;
  let answer = '';
  let finished = false;
  function append(content) {
    if (!content) return;
    if (!answer) output.replaceChildren();
    answer += content;
    output.append(content);
    if (followReplies) thread.scrollTop = thread.scrollHeight;
  }
  if (response.headers.get('content-type')?.includes('text/event-stream')) {
    const parser = createParser({ onEvent(event) {
      if (event.data === '[DONE]') { finished = true; return; }
      const data = JSON.parse(event.data);
      if (data.error) throw new Error(data.error.message || 'Model stream failed');
      const choice = data.choices?.[0];
      if (choice?.finish_reason === 'length') throw new Error('Output limit reached');
      if (choice?.finish_reason) finished = true;
      append(choice?.delta?.content);
    } });
    for await (const chunk of response.body.pipeThrough(new TextDecoderStream())) parser.feed(chunk);
    if (!finished) throw new Error('Response stream was interrupted');
  } else {
    const data = await response.json();
    append(data.choices?.[0]?.message?.content);
  }
  if (!answer) throw new Error('The model returned no text');
  return answer;
}
byID('composer').onsubmit = async event => {
  event.preventDefault();
  const prompt = message.value.trim();
  if (setupCommand(prompt)) {
    message.value = '';
    return;
  }

  if (!prompt || generation || byID('send').disabled) return;
  const messages = [...history, { role: 'user', content: prompt }];
  const headers = { 'Content-Type': 'application/json', 'If-Match': inference.revision, ...inference.listenerHeaders() };
  generation = new AbortController();
  inference.chatBusy(true);
  text('chat-error', '');
  show('empty', false);
  show('send', false);
  show('stop', true);
  byID('new-chat').disabled = true;
  message.value = '';
  bubble('user', prompt);
  const output = bubble('assistant', 'Waiting for response...');
  try {
    const response = await api('chat', { method: 'POST', headers, body: JSON.stringify({ messages, inputs: inference.inputValues() }), signal: generation.signal });
    const content = await readReply(response, output);
    history = [...messages, { role: 'assistant', content }];
  } catch (error) {
    if (!generation.signal.aborted && !message.value) message.value = prompt;
    output.textContent = generation.signal.aborted ? 'Stopped' : 'Request failed';
    if (!generation.signal.aborted) text('chat-error', error.message);
  } finally {
    generation = null;
    inference.chatBusy(false);
    show('send', true);
    show('stop', false);
    byID('new-chat').disabled = false;
    if (currentPage === 'workflows' && !byID('flow-chat').hidden) message.focus();
  }
};
message.onkeydown = event => {
  if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) {
    event.preventDefault();
    byID('composer').requestSubmit();
  }
};
byID('stop').onclick = () => generation?.abort();
byID('new-chat').onclick = () => {
  inference.resetInputs();
  history = [];
  thread.replaceChildren(byID('empty'));
  show('empty', true);
  text('chat-error', '');
  message.value = '';
  message.focus();
};

function report(error) { text('alert', error.message); }
function navigate() {
  if (!adminKey || !snapshot) return;
  text('alert', '');
  if (currentPage === 'cache') {
    clearCacheView('');
    byID('file-filter').value = '';
  }
  if (currentPage === 'live-requests') {
    byID('progress-rows').replaceChildren();
    byID('progress-filter').value = '';
  }
  if (currentPage === 'failures') {
    byID('failure-rows').replaceChildren();
    byID('failure-filter').value = '';
  }
  const [target] = location.hash.slice(1).split('?');
  currentPage = target === 'chat' ? 'workflows' : pages.includes(target) ? target : 'overview';
  if (target === 'chat') window.history.replaceState(null, '', '#workflows');
  if (document.querySelector(`nav a[href="#${currentPage}"]`).hidden) {
    currentPage = 'overview';
    window.history.replaceState(null, '', '#overview');
  }
  for (const page of pages) {
    show(page, currentPage === page);
    const link = document.querySelector(`nav a[href="#${page}"]`);
    if (page === currentPage) link.setAttribute('aria-current', 'page');
    else link.removeAttribute('aria-current');
  }
  document.querySelector('nav [aria-current]').scrollIntoView({block: 'nearest', inline: 'nearest'});
  redraw();
  window.scrollTo(0, 0);
  if (currentPage === 'profile' && !revision) loadProfile().catch(report);
  if (currentPage === 'cache') loadCache();
  if (currentPage === 'keys') loadKeys().catch(report);
  if (snapshot.setup_only) return;
  if (target === 'chat') inference.openChat();
  else if (currentPage === 'workflows') inference.load();
}
async function connect(key) {
  adminKey = key;
  try {
    await refresh();
    show('entry', false);
    show('workspace', true);
    show('logout', true);
    show('live-tools', true);
    show('identity', true);
    document.querySelector('nav').hidden = false;
    if (snapshot.setup_only) {
      for (const link of document.querySelectorAll('nav a')) link.hidden = !['#administration', '#workflows'].includes(link.hash);
      for (const id of ['start-server', 'restart-server', 'stop-server', 'inference-panel', 'inference-tab']) show(id, false);
      window.history.replaceState(null, '', '#administration');
    } else if (!location.hash && snapshot.server_state !== 'running') {
      window.history.replaceState(null, '', '#administration');
    }
    navigate();
  } catch (error) {
    adminKey = '';
    throw error;
  }
}
async function controlServer(action) {
  if (controlling) return;
  if (dirty()) throw new Error('Save or discard your profile edits first.');
  if (generation) throw new Error('Finish or stop the current chat response first.');
  const prompts = {
    start: 'Start the gateway with the saved profile?',
    restart: 'Finish active requests and restart the gateway with the saved profile?',
    stop: 'Finish active requests and stop the gateway? This console will stay open.',
  };
  if (!confirm(prompts[action])) return;
  controlling = true;
  setPaused(false);
  redraw();
  try {
    await api(action, { method: 'POST' });
    byID('listener').value = byID('token').value = '';
    byID('entries').replaceChildren();
    text('alert', '');
    snapshot.server_state = {start: 'starting', restart: 'restarting', stop: 'stopping'}[action];
    redraw();
  } finally {
    controlling = false;
    redraw();
    await refresh().catch(report);
  }
}
for (const action of ['start', 'restart', 'stop']) {
  byID(`${action}-server`).onclick = () => controlServer(action).catch(report);
}

byID('local-runtime').onsubmit = async event => {
  event.preventDefault();
  const name = byID('runtime-name').value;
  const action = byID('runtime-action').value;
  const label = byID('runtime-action').selectedOptions[0].text;
  if (action !== 'status' && !confirm(`${label} for ${name}?`)) return;
  byID('runtime-apply').disabled = true;
  text('runtime-status', `${name}: ${label}...`);
  try {
    const response = await api(`runtimes/${encodeURIComponent(name)}/${action}`, {method: 'POST'});
    const result = await response.json();
    const state = !result.running ? 'Stopped' : !result.healthy ? 'Unhealthy' :
      !result.verified ? 'Pinned model unavailable' : result.loaded ? 'Loaded' : 'Unloaded';
    const fit = result.fits ? 'Fits budget' : 'Does not fit budget';
    text('runtime-status', `${name}: ${state}. ${fit}. ${result.headroom_bytes.toLocaleString()} bytes free.`);
  } catch (error) {
    text('runtime-status', `${name}: ${error.message}`);
  } finally {
    byID('runtime-apply').disabled = false;
  }
};

function toggle(id, enabled, label) {
  const button = byID(id);
  button.setAttribute('aria-pressed', String(enabled));
  button.title = label;
  button.setAttribute('aria-label', label);
}
function setPaused(value) {
  paused = value;
  clearTimeout(refreshTimer);
  toggle('pause', paused, paused ? 'Resume updates' : 'Pause updates');
  if (paused) connection('Paused', '');
}
byID('pause').onclick = () => {
  setPaused(!paused);
  if (!paused) refresh().catch(report);
};
byID('widen').onclick = () => {
  const wide = document.body.classList.toggle('wide');
  toggle('widen', wide, wide ? 'Constrain content' : 'Widen content');
};
window.addEventListener('pageshow', event => { if (event.persisted) location.reload(); });
byID('refresh').onclick = () => { text('alert', ''); refresh().catch(report); };
window.addEventListener('hashchange', navigate);
function poll() {
  if (!adminKey || !snapshot || paused) return;
  if (document.hidden) refreshTimer = setTimeout(poll, snapshot.refresh_ms);
  else refresh().catch(() => {});
}
text('address', location.host);
icons();
signIn(connect, () => adminKey);
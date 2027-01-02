import { icons } from './vendor.js';
import { appendTurns, bindComposer, conversationTitle, message } from './conversation.js';

icons();
const byId = id => document.getElementById(id);
const messages = byId('messages'), prompt = byId('prompt'), drawer = byId('drawer');
const notice = text => { byId('notice').textContent = text; };
let key, view, revision, busy = false, ending = false, filter = 'all';
let saved, expiry, model = false;
const counts = { pass: 'passed', warn: 'warnings', fail: 'failed', sugg: 'suggestions', skip: 'skipped' };

function element(tag, text, className) {
  const el = document.createElement(tag);
  if (text != null) el.textContent = text;
  if (className) el.className = className;
  return el;
}

function button(action, label, primary = false) {
  const el = element('button', label, primary ? 'primary' : '');
  el.type = 'button';
  el.dataset.action = action;
  return el;
}

function findings() {
  const rows = byId('findings');
  rows.replaceChildren();
  for (const item of view.checks) {
    if (filter === 'issues' && !['warn', 'fail'].includes(item.status)) continue;
    if (filter === 'sugg' && item.status !== 'sugg') continue;
    const row = element('li');
    const details = element('div');
    const detail = item.check === 'Provider catalogs' ? item.detail.replace('/check --deep', 'Deep check') : item.detail;
    details.append(element('strong', item.check), detail);
    if (item.advice) {
      const advice = item.advice
        .replace('/fix --suggestions or llmgw doctor --fix --suggestions', 'Include suggestions')
        .replace('Run llmgw doctor --fix', 'Choose Review repairs')
        .replace('doctor --interactive', 'Provider .env')
        .replace(' in interactive doctor', '')
        .replace('/fix', 'Review repairs');
      details.append(element('p', advice));
    }
    row.append(element('span', item.status.toUpperCase(), `badge ${item.status}`), details);
    rows.append(row);
  }
  if (!rows.childElementCount) rows.append(element('li', 'No findings in this view.', 'muted'));
  for (const el of document.querySelectorAll('[data-filter]')) {
    el.setAttribute('aria-pressed', String(filter === el.dataset.filter));
  }
}

function grantEditor(question, choices) {
  const form = element('form');
  form.id = 'grants';
  const label = element('label', 'Listener username');
  label.htmlFor = 'answer';
  const user = element('input');
  user.id = 'answer';
  user.required = true;
  user.placeholder = 'Choose a user or type a new name';
  user.autocomplete = 'off';
  user.spellcheck = false;
  user.pattern = '[A-Za-z0-9][A-Za-z0-9_.@\\-]{0,63}';
  user.title = 'Use the case-sensitive username assigned to the key, not the key itself.';
  const names = element('datalist');
  names.id = 'usernames';
  const users = new Map(Object.entries(view.users || {}));
  for (const name of users.keys()) names.append(new Option(name, name));
  user.setAttribute('list', names.id);
  const info = element('p', null, 'muted');
  const search = element('input');
  search.type = 'search';
  search.placeholder = 'Find roles, groups or permissions';
  search.setAttribute('aria-label', search.placeholder);
  const list = element('div', null, 'grant-list');
  const summary = element('p', null, 'muted');
  const boxes = new Map();
  const send = element('button', 'Review grants', 'primary');
  choices.append(send, button('cancel', 'Cancel'));
  const selected = () => Array.from(boxes, ([name, box]) => box.checked ? name : null).filter(Boolean);
  const update = () => {
    const grants = selected();
    const existing = users.has(user.value);
    summary.textContent = grants.length ? `${grants.length} selected` :
      existing ? "No grants selected. Saving will revoke this user's access." : 'Choose at least one grant.';
    send.disabled = !user.value || (!existing && !grants.length);
    form.dataset.ready = String(!send.disabled);
  };
  const filter = () => {
    const query = search.value.trim().toLowerCase();
    for (const [token, box] of boxes) {
      box.parentElement.hidden = token !== '*' && !token.toLowerCase().includes(query);
    }
  };
  for (const token of view.choices) {
    const box = element('input');
    box.type = 'checkbox';
    const item = element('label', null, 'grant');
    item.append(box);
    if (token === '*') {
      const title = element('span');
      title.append(element('strong', 'Superuser'), element('small', 'All current and future listener permissions. Profiles, ownership and administrator checks still apply.'));
      item.append(title);
      item.classList.add('superuser');
      form.append(label, user, names, info, item, search, list, summary, choices);
    } else {
      item.append(element('span', token, 'mono'));
      list.append(item);
    }
    box.addEventListener('change', update);
    boxes.set(token, box);
  }
  const load = () => {
    const current = new Set(users.get(user.value) || []);
    if (current.has('role:superuser')) current.add('*');
    for (const [name, box] of boxes) box.checked = current.has(name);
    info.textContent = users.has(user.value) ? 'Editing existing grants. Other users are unchanged.' :
      'Case-sensitive. Use a username, not a key.';
    search.value = '';
    filter();
    update();
  };
  search.addEventListener('input', filter);
  user.addEventListener('input', load);
  form.addEventListener('submit', event => {
    event.preventDefault();
    request('mapping', `${user.value}=${selected().join(',') || '-'}`);
  });
  question.append(form);
  const advanced = element('details', null, 'manual-grants');
  const batch = element('form');
  const input = element('input');
  input.placeholder = 'alice=*; monitor=role:monitor';
  input.setAttribute('aria-label', 'Manual grants');
  input.spellcheck = false;
  input.autocomplete = 'off';
  input.maxLength = 8192;
  input.required = true;
  batch.append(element('p', 'Only the users named here will change. This replaces their grants, not the selections above.', 'muted'),
    input, element('button', 'Review manual grants'));
  batch.addEventListener('submit', event => {
    event.preventDefault();
    request('mapping', input.value);
  });
  advanced.append(element('summary', 'Enter multiple users manually'), batch);
  question.append(advanced);
  load();
}

function card(title, text, preview) {
  const article = message('doctor', null, 'Doctor');
  article.classList.add('card');
  article.append(element('h2', title));
  if (text) article.append(element('p', text));
  if (preview) article.append(element('pre', preview));
  messages.append(article);
  return article;
}

function component({ component: kind, title, text, preview, actions = [] }) {
  const question = card(title, text, preview);
  const choices = element('div', null, 'choices');
  for (const item of actions) choices.append(button(item.action, item.label, item.primary));
  if (actions.length) question.append(choices);
  if (kind === 'mapping') return grantEditor(question, choices);
  if (!['provider', 'health', 'login', 'code', 'limits', 'webchat'].includes(kind)) return;

  const form = element('form');
  const label = element('label', kind === 'health' && view.generate ? 'Use an existing health:read key instead' :
    kind === 'webchat' ? 'One-time WebChat code' : title);
  label.htmlFor = 'answer';
  const field = element('input');
  field.id = 'answer';
  field.type = kind === 'limits' ? 'text' : 'password';
  field.autocomplete = field.type === 'password' ? 'new-password' : 'off';
  field.spellcheck = false;
  field.maxLength = 8192;
  field.required = true;
  if (kind === 'limits') field.placeholder = '60/1m';
  const send = element('button', kind === 'webchat' ? 'Sign in' : kind === 'code' ? 'Confirm gateway action' : kind === 'limits' ? 'Review limits' : 'Continue',
    kind === 'health' && view.generate ? '' : 'primary');
  const buttons = element('div', null, 'choices');
  buttons.append(send);
  if (kind === 'provider' || kind === 'health') buttons.append(button(kind, 'Skip'));
  if (kind === 'webchat') buttons.append(button('chat', 'Use session-only chat'));
  buttons.append(button(kind === 'webchat' ? 'back' : 'cancel', 'Cancel'));
  form.append(label, field, buttons);
  form.addEventListener('submit', event => {
    event.preventDefault();
    const value = field.value;
    field.value = '';
    if (kind === 'webchat') savedAction('login', {credential: value.trim()});
    else request(kind, value);
  });
  question.append(form);
}

function commands() {
  const chatting = saved || ['login', 'message'].includes(view.kind);
  const help = card(chatting ? 'Chat commands' : 'Doctor commands', chatting ?
    '/help shows this guide without calling the model.\n/issues or /all opens Findings.\n/back or /cancel returns to doctor and signs out of saved WebChat.\n/exit ends doctor.\n\nReturn to doctor for /check, /check --deep, /fix or /fix --suggestions.' :
    '/check and /check --deep run diagnostics. /fix and /fix --suggestions start a review. Use /issues or /all for findings, /log for activity, /cancel to stop review and /exit to end the session.');
  help.id = 'info';
  if (chatting) {
    if (view.temporary) help.append(element('p', 'Ask about llmgw for built-in guidance. The model cannot see your doctor report.'));
    if (view.canRecall) help.append(element('p', 'Select Use my notes before sending to share matching private notes with the routed model for one message.'));
    return;
  }
  const choices = element('div', null, 'choices');
  choices.append(button('check', 'Run checks'), button('deep', 'Deep check'), button('fix', 'Review repairs'),
    button('suggestions', 'Include suggestions'), button('env', 'Provider .env'));
  if (view.canEdit) choices.append(button('access', 'Listener access'));
  help.append(choices);
}

function render() {
  const mode = view.temporary ? `Session gateway at ${view.sessionAddress}` :
    view.offline ? 'Offline checks' : view.deep ? 'Deep checks' : 'Local session';
  byId('detail').textContent = byId('detail').title = mode;
  byId('profile').textContent = view.profile;
  const totals = {};
  const summary = [];
  byId('counts').replaceChildren(...Object.entries(counts).map(([status, name]) => {
    const count = element('span');
    const total = totals[status] = view.checks.filter(item => item.status === status).length;
    count.append(element('b', total), ' ', total === 1 ? name.replace(/s$/, '') : name);
    summary.push(count.textContent);
    return count;
  }));
  byId('issues').textContent = totals.warn + totals.fail;
  byId('toggle').disabled = false;
  findings();
  messages.replaceChildren(message('doctor', 'I can guide you through repairs here. Open Findings for the full report. ' +
    (view.offline ? 'Model chat is off.' : view.temporary ? 'Use /chat to ask about llmgw. The session gateway has built-in reference notes.' :
      'Use /chat to ask the gateway. Checks and repairs stay local.'), 'Doctor'));
  for (const {role, text} of view.history || []) messages.append(message(role, text, role === 'doctor' ? 'Doctor' : undefined));
  if (saved) {
    savedPanel();
  } else if (view.kind !== 'message') {
    messages.append(message('doctor', summary.join(', ') + '.' + (!view.history && view.status ? '\n' + view.status : ''), 'Current checks'));
    for (const item of view.cards || []) component(item);
    if (!view.kind && view.allowed) commands();
  }
  messages.scrollTop = messages.scrollHeight;
  const active = messages.querySelector('.card:last-child');
  if (active && active.offsetHeight > messages.clientHeight) active.scrollIntoView({block: 'start'});
}

function controls() {
  const blocked = busy || ending || !view || !byId('failure').hidden;
  const talking = saved?.current || model && view?.kind === 'message';
  const chatOpen = saved || ['login', 'message'].includes(view?.kind);
  byId('end').disabled = !key || ending;
  byId('refresh').disabled = !key || busy || ending;
  byId('commands').textContent = chatOpen ? 'Help' : 'Commands';
  byId('commands').disabled = blocked;
  byId('recall').hidden = !talking || !view?.canRecall;
  byId('use-notes').disabled = blocked || byId('recall').hidden;
  if (byId('recall').hidden) byId('use-notes').checked = false;
  byId('chat-action').hidden = !view?.allowed || view.offline || !chatOpen && !!view.kind && view.kind !== 'confirm';
  byId('chat-action').textContent = chatOpen ? '/back' : '/chat';
  byId('chat-action').disabled = blocked;
  byId('draft-state').textContent = saved?.current ? 'Saved WebChat' : talking ? 'Gateway chat' : 'Local commands';
  prompt.placeholder = talking ? 'Message the gateway (/back to return)' : 'Type /help for doctor commands';
  prompt.disabled = blocked;
  byId('send').disabled = blocked || !prompt.value.trim();
  for (const el of messages.querySelectorAll('.card button, .card input')) {
    const action = el.dataset.action;
    el.disabled = blocked || !view.allowed || (el.form?.id === 'grants' && el.type === 'submit' && el.form.dataset.ready !== 'true') ||
      (action === 'deep' && view.offline) ||
      (['check', 'deep', 'fix', 'suggestions', 'access', 'env'].includes(action) && !['', 'confirm'].includes(view.kind));
  }
}

async function request(action, value = '', useNotes = false) {
  if (ending || (busy && action !== 'end')) return;
  if (action === 'end') ending = true;
  else busy = true;
  byId('failure').hidden = true;
  const controlling = action === 'code' || (action === 'yes' && view?.control && view.control !== 'serve');
  notice(ending ? 'Ending session...' : action === 'message' || controlling ? 'Waiting for the gateway...' :
    action === 'yes' && view?.retryHealth ? 'Retrying gateway health checks...' :
    action === 'deep' || view?.deep ? 'Checking provider catalogs...' : 'Updating doctor...');
  controls();
  try {
    if (!key) throw new Error('Open the full private link printed in the terminal to reconnect.');
    const headers = { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' };
    if (revision) headers['If-Match'] = revision;
    const response = await fetch('/api/doctor', {
      method: 'POST', headers, body: JSON.stringify({ action, value, useNotes }),
      cache: 'no-store', credentials: 'omit', redirect: 'error',
    });
    if (!response.ok) throw new Error((await response.text()).trim() || `Doctor returned HTTP ${response.status}`);
    if (action === 'end') {
      key = '';
      view = null;
      forgetSaved();
      drawer.remove();
      byId('chat').replaceChildren(message('doctor', 'Session ended. You can close this tab.', 'Doctor'));
      return;
    }
    const next = await response.json();
    if (ending) return;
    view = next;
    revision = response.headers.get('ETag');
    model = view.kind === 'message' && (model || action === 'login' || action === 'chat');
    if (action === 'message') prompt.value = '';
    if (action === 'chat') forgetSaved();
    notice('');
    render();
  } catch (error) {
    if (ending && action !== 'end') return;
    ending = false;
    notice('');
    byId('failure').hidden = false;
    byId('error').textContent = `${error.message} Check that doctor is still running in the terminal.`;
  } finally {
    if (action !== 'end') busy = false;
    if (!ending) {
      controls();
      if (!drawer.open) (byId('answer') || prompt).focus({ preventScroll: true });
    }
  }
}

function savedPanel() {
  if (!saved.grant) {
    component({component: 'webchat', title: 'Sign in to a saved WebChat conversation',
      text: 'Run this command in another terminal with a WebChat-enabled listener key. Only messages you send after selecting a conversation will be saved. Inference may incur charges.',
      preview: `llmgw webchat --listen ${view.webChat} --api-key-env LLMGW_CHAT_KEY`});
    return;
  }
  if (saved.current) {
    const session = card('Saved WebChat', conversationTitle(saved.current));
    session.append(button('reload', 'Refresh conversation'));
    appendTurns(messages, saved.current);
    return;
  }
  const list = card('Choose a conversation', saved.list?.length ? 'Use /back to sign out.' :
    'No writable conversations. Create one in WebChat, then refresh.');
  for (const item of saved.list || []) {
    const open = element('button', conversationTitle(item));
    open.onclick = () => savedAction('open', {session: item.id});
    list.append(open);
  }
  list.append(button('list', 'Refresh list'));
}

function forgetSaved() {
  clearTimeout(expiry);
  saved = null;
}

async function webChat(action, fields) {
  const response = await fetch('/api/doctor/webchat', {
    method: 'POST', cache: 'no-store', credentials: 'omit', redirect: 'error',
    headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json', 'If-Match': revision },
    body: JSON.stringify({action, credential: saved.grant, ...fields}),
  });
  if (!response.ok) {
    if (response.status === 401 && action !== 'login') forgetSaved();
    const reason = {
      400: 'Invalid WebChat input.', 401: 'Invalid or expired WebChat sign-in.', 403: 'WebChat permission denied.',
      409: 'Conversation unavailable or busy.', 412: 'Conversation or doctor changed. Refresh the conversation or reconnect to doctor.',
      429: 'WebChat limit reached.', 502: 'Cannot reach WebChat. Check the gateway.',
    };
    if (fields?.useNotes && [403, 409].includes(response.status)) {
      throw new Error('Cannot send with notes. Check memory permissions, recall pause status and conversation availability.');
    }
    throw new Error(reason[response.status] || `WebChat request failed (HTTP ${response.status}).`);
  }
  if (response.status === 204) return;
  const data = await response.json();
  const revisionTag = response.headers.get('ETag');
  return {data, revision: revisionTag?.slice(1, -1)};
}

function checkExpiry() {
  clearTimeout(expiry);
  if (!saved?.grant || ending) return;
  const left = Date.parse(saved.expires_at) - Date.now();
  if (left > 0) {
    expiry = setTimeout(checkExpiry, Math.min(left, 60000));
    return;
  }
  forgetSaved();
  render();
  controls();
  notice('WebChat sign-in expired. Use /chat to reconnect.');
}

async function savedAction(action, fields) {
  if (busy || ending || !saved) return;
  busy = true;
  controls();
  notice(action === 'turn' ? 'Waiting for the gateway...' : 'Contacting WebChat...');
  try {
    if (action === 'login') {
      const {data} = await webChat('login', fields);
      if (ending || !saved) return;
      saved = data;
      checkExpiry();
      if (!saved) return;
      action = 'list';
      fields = {};
    }
    const ticket = saved;
    const result = await webChat(action, fields);
    if (ending || saved !== ticket) return;
    if (action === 'list') {
      saved.list = result.data.data.filter(item => !item.parent && !item.archived);
    } else if (action === 'open') {
      if (result.data.archived || result.data.parent) throw new Error('This conversation is read-only.');
      saved.current = result.data;
      saved.revision = result.revision;
    } else if (action === 'turn') {
      (saved.current.turns ??= []).push(result.data);
      saved.revision = result.revision;
      prompt.value = '';
    }
    notice('');
  } catch (error) {
    if (!ending) notice(error.message);
  } finally {
    if (action === 'logout') forgetSaved();
    busy = false;
    if (!ending) {
      render();
      controls();
      (byId('answer') || prompt).focus({preventScroll: true});
    }
  }
}

function back() {
  if (!saved) return request('cancel');
  if (saved.grant) return savedAction('logout');
  forgetSaved();
  render();
  controls();
  prompt.focus();
}

function openFindings(which) {
  filter = which;
  findings();
  byId('toggle').setAttribute('aria-expanded', 'true');
  drawer.showModal();
}

function showInfo(command) {
  messages.querySelector('#info')?.remove();
  if (command === '/help') commands();
  else card('Session activity', view.log?.join('\n') || 'No repairs yet.').id = 'info';
  messages.scrollTop = messages.scrollHeight;
  controls();
  prompt.focus();
}

function startChat() {
  if (view.offline || !view.allowed) return notice('Chat is unavailable in this session.');
  if (view.kind === 'message') {
    model = true;
    controls();
    return notice('Gateway chat active. Use /back to return.');
  }
  if (view.kind && view.kind !== 'confirm') return notice('Finish or cancel the current field before starting chat.');
  if (!view.webChat) return request('chat');
  saved = {};
  render();
  controls();
  byId('answer').focus();
}

const local = new Map([
  ['/check', 'check'], ['/check --deep', 'deep'], ['/fix', 'fix'], ['/fix --suggestions', 'suggestions'],
  ['/env', 'env'], ['/access', 'access'], ['/temporary', 'temporary'], ['/service', 'service'], ['/serve', 'serve'],
  ['/generate', 'generate'],
]);

function compose(text) {
  const command = text.trim().toLowerCase();
  notice('');
  if (!command.startsWith('/')) {
    const useNotes = !byId('use-notes').disabled && byId('use-notes').checked;
    byId('use-notes').checked = false;
    if (saved?.current) return savedAction('turn', {
      session: saved.current.id, revision: saved.revision, turn: crypto.randomUUID(), text, useNotes,
    });
    if (model && view.kind === 'message') return request('message', text, useNotes);
    return notice('Local commands only. Use /help for commands or /chat to opt into model messages.');
  }
  prompt.value = '';
  controls();
  if (['/q', '/quit', '/exit'].includes(command)) return endSession();
  if (command === '/issues' || command === '/all') return openFindings(command.slice(1));
  if (command === '/back' || command === '/cancel') return back();
  if (command === '/help') return showInfo(command);
  if (command === '/chat' && !saved) return startChat();
  if (saved || ['login', 'message'].includes(view.kind)) return notice('Use /back to return to doctor commands.');
  if (command === '/log') return showInfo(command);
  const action = local.get(command);
  if (!action) return notice('Unknown command. Type /help to see available commands.');
  if (!view.allowed || (view.offline && action === 'deep') || (action === 'access' && !view.canEdit) ||
      (view.kind && view.kind !== 'confirm' && action !== 'generate') ||
      (['generate','temporary','serve','service'].includes(action) && !messages.querySelector(`[data-action="${action}"]`))) {
    return notice('That action is unavailable at this step. Review the current card.');
  }
  request(action);
}

async function endSession() {
  if (!busy && saved?.grant) await savedAction('logout');
  request('end');
}

bindComposer(byId('composer'), prompt, byId('send'), controls, compose);
byId('commands').onclick = () => showInfo('/help');
byId('chat-action').onclick = () => saved || ['login','message'].includes(view.kind) ? back() : startChat();
byId('toggle').onclick = () => openFindings(filter);
byId('close').onclick = () => drawer.close();
drawer.onkeydown = event => {
  if (event.key === 'Escape') {
    event.preventDefault();
    drawer.close();
  }
};
drawer.onclick = event => { if (event.clientX > drawer.getBoundingClientRect().right) drawer.close(); };
drawer.onclose = () => {
  byId('toggle').setAttribute('aria-expanded', 'false');
  prompt.focus({preventScroll: true});
};
document.addEventListener('visibilitychange', checkExpiry);
document.addEventListener('click', event => {
  const target = event.target.closest('button');
  if (target?.dataset.action === 'back') back();
  else if (target?.dataset.action === 'list') savedAction('list');
  else if (target?.dataset.action === 'reload') savedAction('open', {session: saved.current.id});
  else if (target?.dataset.action) request(target.dataset.action);
  if (target?.dataset.filter) {
    filter = target.dataset.filter;
    findings();
  }
});
byId('end').addEventListener('click', endSession);
byId('refresh').addEventListener('click', () => request('state'));
function connect() {
  if (location.hash) {
    key = location.hash.slice(1);
    history.replaceState(null, '', '/');
  }
  request('state');
}
window.addEventListener('hashchange', connect);
connect();

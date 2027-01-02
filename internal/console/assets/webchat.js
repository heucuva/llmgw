import { icons } from './vendor.js';
import { mountApp } from './mcp-app.js';
import { mediaPanel } from './media.js';
import { dailyPanel } from './daily.js';

icons();
const byId = id => document.getElementById(id);
const storageKey = 'llmgw.webchat.grant';
const composer = byId('composer');
const prompt = byId('prompt');
const list = byId('list');
const messages = byId('messages');
const workspace = byId('workspace');
const notice = byId('notice');
const date = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' });
let grant, expiryTimer, current, draft, active;
const daily = dailyPanel({byId, request, run, status, prompt, controls, canLeave, select, loadList,
  current: () => current, ticket: () => grant, clearDraft: () => { draft = null; }});
const closeMedia = mediaPanel(() => grant, () => current, () => {
  if (grant && current) byId('refresh').click();
}, () => reset('Sign-in expired.'));
let appLease, unmount, appExpiry;
const appDialog = byId('app-dialog');
const appList = byId('app-list');
function closeApp() {
  const lease = appLease;
  appLease = null;
  clearTimeout(appExpiry);
  unmount?.();
  unmount = null;
  appList.replaceChildren();
  appDialog.close();
  if (lease && grant) request('mcp/revoke', 'POST', {grant: lease}).catch(error => status(error.message, true));
}
byId('close-app').onclick = closeApp;
appDialog.oncancel = closeApp;
byId('apps').onclick = () => run(async () => {
  const {data} = await request('mcp/list', 'POST', {});
  appList.replaceChildren();
  for (const peer of data.connections || []) {
    for (const app of Object.keys(peer.apps || {})) {
      for (const agent of peer.agents?.length ? peer.agents : ['']) {
        const button = document.createElement('button');
        button.textContent = [peer.name, agent, app].filter(Boolean).join(' / ');
        button.onclick = () => run(async () => {
          const selection = {connection: peer.name, agent, app, resources: [app], tools: peer.tools || []};
          const {data: preview} = await request('mcp/review', 'POST', selection);
          if (!confirm('Start this app connection and allow the listed tools with confirmation?\n' + JSON.stringify(preview.selection))) return;
          const {data: lease} = await request('mcp/grant', 'POST', {...selection, review: preview.review});
          appLease = lease.grant;
          if (!appDialog.open) return closeApp();
          appExpiry = setTimeout(closeApp, Date.parse(lease.expires_at) - Date.now());
          try {
            const {data: page} = await request('mcp/app', 'POST', {grant: lease.grant});
            if (appLease !== lease.grant) return;
            unmount = mountApp(appList, {
              title: app, html: page.html, tools: selection.tools, close: closeApp,
              approve: async (_, tool, args) => {
                const name = `${peer.name}__${tool}`;
                const {data} = await request('mcp/app-review', 'POST', {grant:lease.grant, name, arguments:args});
                if (appLease !== lease.grant) return false;
                const details = JSON.stringify({name:data.name, arguments:data.arguments});
                return confirm(`Allow this call once?\n${details}`) && data.review;
              },
              call: async (tool, args, review) => {
                const name = `${peer.name}__${tool}`;
                const result = await request('mcp/call', 'POST', {grant:lease.grant, name, arguments:args, review, approved:true});
                return result.data;
              },
            });
          } catch (error) {
            closeApp();
            throw error;
          }
        });
        appList.append(button);
      }
    }
  }
  if (!appList.childElementCount) appList.textContent = 'No approved apps available.';
  appDialog.showModal();
});
byId('address').textContent = location.host;

function navigation(open) {
  workspace.classList.toggle('open', open);
  byId('toggle').setAttribute('aria-expanded', String(open));
}

function status(text = '', error = false) {
  notice.textContent = text;
  notice.classList.toggle('error', error);
  byId('list-error').textContent = error ? text : '';
}

function controls() {
  const busy = Boolean(active);
  for (const element of workspace.querySelectorAll('button, input, textarea')) {
    element.disabled = busy && element.id !== 'stop';
  }
  const empty = !prompt.value.trim();
  byId('send').disabled = busy || empty;
  byId('save').disabled = busy || empty || draft?.user === prompt.value;
  byId('discard').hidden = !draft;
  byId('draft-state').textContent = draft ? (draft.user === prompt.value ? 'Draft saved' : 'Edited') : '';
}

function reset(message = '') {
  daily.reset();
  closeMedia();
  closeApp();
  active?.abort();
  active = grant = current = draft = null;
  clearTimeout(expiryTimer);
  sessionStorage.removeItem(storageKey);
  byId('create').close();
  for (const id of ['name', 'query', 'code', 'prompt']) byId(id).value = '';
  list.replaceChildren();
  messages.replaceChildren();
  byId('title').textContent = 'Private chat';
  byId('detail').textContent = '';
  byId('empty-title').textContent = 'No conversation selected';
  byId('start').hidden = byId('empty').hidden = false;
  byId('stop').hidden = true;
  byId('send').hidden = false;
  workspace.hidden = byId('logout').hidden = byId('toggle').hidden = composer.hidden = true;
  byId('entry').hidden = false;
  byId('login-error').textContent = message;
  status();
  navigation(false);
  controls();
  byId('code').focus();
}

function checkExpiry() {
  if (!grant) return;
  byId('apps').hidden = !grant.apps;
  byId('daily').hidden = !grant.daily;
  byId('media').hidden = !grant.media;
  const remaining = Date.parse(grant.expires_at) - Date.now();
  if (!(remaining > 0)) {
    reset('Sign-in expired.');
    return;
  }
  clearTimeout(expiryTimer);
  expiryTimer = setTimeout(checkExpiry, Math.min(remaining, 2147483647));
}

async function request(path, method = 'GET', body, headers = {}) {
  const ticket = grant;
  const response = await fetch('/v1/' + path, {
    method, credentials: 'omit', redirect: 'error', cache: 'no-store', signal: active?.signal,
    headers: { Authorization: 'Bearer ' + ticket.grant, 'Content-Type': 'application/json', ...headers },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (ticket !== grant) throw new Error('Signed out.');
  if (response.status === 401) {
    reset('Sign-in expired.');
    throw new Error('Sign-in expired.');
  }
  if (!response.ok) {
    if (response.status === 404 && method === 'GET' && path.endsWith('/draft')) draft = null;
    const reason = {
      403: 'Permission denied.', 404: path.endsWith('/draft') ? 'No saved draft.' : 'Conversation unavailable.',
      409: 'Conversation busy, archived or awaiting an agent update.', 412: 'Conversation or draft changed. Refresh the conversation or load the saved draft.',
      413: 'Message too large.', 429: 'Request limit reached.', 507: 'Assistant storage full.',
    };
    throw new Error(reason[response.status] || `Request failed (${response.status}).`);
  }
  if (response.status === 204) return;
  const data = await response.json();
  if (ticket !== grant) throw new Error('Signed out.');
  return { data, tag: response.headers.get('ETag') };
}

async function run(action) {
  if (active || !grant) return;
  const controller = new AbortController();
  active = controller;
  controls();
  status();
  try {
    await action();
  } catch (error) {
    if (active === controller) status(controller.signal.aborted ? 'Stopped. Refresh to check for a committed reply.' : error.message, true);
  } finally {
    if (active === controller) {
      active = null;
      byId('stop').hidden = true;
      byId('send').hidden = false;
      controls();
      if (!composer.hidden && !workspace.classList.contains('open')) prompt.focus();
    }
  }
}

function title(item) {
  return item.title || (item.agent ? `agent:${item.agent}` : 'Conversation') + ' / ' + item.id.slice(0, 7);
}

function canLeave() {
  return !prompt.value || draft?.user === prompt.value || confirm('Discard unsaved message?');
}

async function loadList() {
  const query = byId('query').value.trim();
  const { data } = query ? await request('sessions/search', 'POST', { query }) : await request('sessions');
  list.replaceChildren();
  for (const item of data.data) {
    const button = document.createElement('button');
    const label = document.createElement('span');
    const updated = document.createElement('small');
    label.textContent = title(item);
    updated.textContent = date.format(new Date(item.updated_at));
    button.title = label.textContent;
    button.dataset.id = item.id;
    button.setAttribute('aria-current', String(item.id === current?.id));
    button.append(label, updated);
    button.onclick = () => {
      if (item.id === current?.id) return navigation(false);
      if (canLeave()) run(async () => select(await request('sessions/' + item.id)));
    };
    list.append(button);
  }
  if (!list.childElementCount) {
    const empty = document.createElement('p');
    empty.textContent = query ? 'No matches' : 'No conversations';
    list.append(empty);
  }
}

function render() {
  byId('title').textContent = title(current);
  byId('detail').textContent = [current.agent && `agent:${current.agent}`, current.project, current.id, current.archived && 'Archived', current.parent && 'Child task'].filter(Boolean).join(' / ');
  composer.hidden = Boolean(current.parent || current.archived);
  messages.replaceChildren();
  for (const turn of current.turns || []) {
    for (const role of ['user', 'assistant']) {
      const article = document.createElement('article');
      article.className = role;
      const name = document.createElement('b');
      name.textContent = role === 'user' ? 'You' : current.agent || 'llmgw';
      const text = document.createElement('p');
      text.textContent = turn[role];
      article.append(name, text);
      if (role === 'assistant' && grant.daily) daily.rich(article, turn.assistant);
      messages.append(article);
    }
  }
  byId('empty').hidden = messages.childElementCount > 0;
  byId('empty-title').textContent = 'No messages yet';
  byId('start').hidden = true;
  messages.scrollTop = messages.scrollHeight;
  for (const button of list.querySelectorAll('button')) button.setAttribute('aria-current', String(button.dataset.id === current.id));
}

function select({ data, tag }) {
  if (data.id !== current?.id) {
    daily.leave();
    prompt.value = '';
    draft = null;
  }
  current = { ...data, tag };
  navigation(false);
  render();
}

function enter(ticket) {
  grant = ticket;
  checkExpiry();
  if (!grant) return;
  sessionStorage.setItem(storageKey, JSON.stringify(ticket));
  byId('entry').hidden = true;
  workspace.hidden = byId('logout').hidden = byId('toggle').hidden = false;
  navigation(matchMedia('(max-width: 700px)').matches);
  run(async () => {
    await loadList();
    if (ticket.daily) await daily.start();
  });
}

byId('login').onsubmit = async event => {
  event.preventDefault();
  const code = byId('code').value.trim();
  byId('code').value = '';
  byId('login-error').textContent = '';
  const button = event.currentTarget.querySelector('button');
  button.disabled = true;
  try {
    const response = await fetch('/v1/login', { method: 'POST', headers: { Authorization: 'Code ' + code }, credentials: 'omit', redirect: 'error' });
    if (!response.ok) throw new Error(response.status === 429 ? 'Sign-in capacity reached.' : 'Invalid or expired code.');
    enter(await response.json());
  } catch (error) {
    byId('login-error').textContent = error.message;
    byId('code').focus();
  } finally {
    button.disabled = false;
  }
};
byId('logout').onclick = () => {
  const token = grant.grant;
  reset();
  fetch('/v1/logout', { method: 'POST', credentials: 'omit', redirect: 'error', headers: { Authorization: 'Bearer ' + token }, keepalive: true }).then(response => {
    if (!response.ok && response.status !== 401) throw new Error('Sign-out unavailable.');
  }).catch(() => {
    if (!grant) byId('login-error').textContent = 'Local sign-out complete. Server unavailable.';
  });
};
byId('toggle').onclick = () => navigation(!workspace.classList.contains('open'));
byId('new').onclick = byId('start').onclick = () => {
  if (canLeave()) byId('create').showModal();
};
byId('back').onclick = () => byId('create').close();
byId('new-form').onsubmit = event => {
  event.preventDefault();
  byId('create').close();
  run(async () => {
    select(await request('sessions', 'POST', { title: byId('name').value.trim() }));
    byId('name').value = byId('query').value = '';
    await loadList();
  });
};
byId('find').onsubmit = event => { event.preventDefault(); run(loadList); };
byId('query').onsearch = () => { if (!byId('query').value) run(loadList); };
byId('refresh').onclick = () => run(async () => {
  if (current) select(await request('sessions/' + current.id));
  await loadList();
});
byId('restore').onclick = () => {
  if (canLeave()) run(async () => {
    const { data, tag } = await request(`sessions/${current.id}/draft`);
    draft = { ...data, tag };
    prompt.value = draft.user;
  });
};
byId('save').onclick = () => run(async () => {
  const conditions = draft ? { 'If-Match': draft.tag } : { 'If-None-Match': '*' };
  const { data, tag } = await request(`sessions/${current.id}/draft`, 'PUT', { user: prompt.value }, conditions);
  draft = { ...data, tag };
});
byId('discard').onclick = () => {
  if (confirm('Delete the saved draft?')) run(async () => {
    await request(`sessions/${current.id}/draft`, 'DELETE', undefined, { 'If-Match': draft.tag });
    if (prompt.value === draft.user) prompt.value = '';
    draft = null;
    status('Draft deleted.');
  });
};
byId('stop').onclick = () => active?.abort();
prompt.oninput = controls;
prompt.onkeydown = event => {
  if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) {
    event.preventDefault();
    if (!byId('send').disabled) composer.requestSubmit();
  }
};
composer.onsubmit = event => {
  event.preventDefault();
  if (grant.daily && daily.command(prompt.value)) return;
  run(async () => {
    const input = { id: crypto.randomUUID(), user: prompt.value };
    if (draft?.user === input.user) input.draft_revision = draft.revision;
    byId('send').hidden = true;
    byId('stop').hidden = false;
    status('Waiting for reply...');
    const { data, tag } = daily.custom() ? await daily.send(input) :
      await request(`sessions/${current.id}/turns`, 'POST', input, { 'If-Match': current.tag });
    current.tag = tag;
    (current.turns ??= []).push(data);
    if (input.draft_revision) draft = null;
    prompt.value = '';
    status();
    render();
    await loadList();
  });
};
document.addEventListener('visibilitychange', checkExpiry);
const saved = sessionStorage.getItem(storageKey);
if (saved) {
  try { enter(JSON.parse(saved)); } catch { reset(); }
} else reset();
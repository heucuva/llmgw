export function inferenceView({ api, byID, show, text, element, workflows, dirty, saved }) {
  const path = 'inference-workflows';
  const tabs = ['chat', 'run', 'definition', 'history'];
  const editor = byID('flow-editor');
  const source = byID('flow-json');
  const name = byID('flow-name');
  const filter = byID('flow-search');
  const picker = byID('flow-picker');
  const inputs = byID('flow-inputs');
  const choice = byID('listener-choice');
  const token = byID('listener');
  const time = value => new Date(value).toLocaleString();
  const report = error => text('flow-error', error.message);
  let library, selected, running, pending, request, local = false, deleted = false, busy = false;
  let tab = 'run', generation = 0, initial;
  let keyed = false, remember = false, savingListener = false, keyGeneration = 0;

  function listenerHeaders() {
    if (!keyed) return {};
    return choice.value === 'manual' ? { 'X-LLMGW-Key': token.value.trim() } : { 'X-LLMGW-Key-Name': choice.value };
  }

  function listenerControls() {
    show('listener-field', keyed && (tab === 'chat' || tab === 'run'));
    const manual = choice.value === 'manual';
    token.hidden = !manual;
    token.disabled = busy;
    choice.disabled = busy || savingListener;
    token.required = keyed && manual;
    return !keyed || (manual ? !!token.value.trim() : !!choice.value);
  }

  async function loadListeners() {
    if (!keyed) return;
    const current = ++keyGeneration;
    const value = key => `${key.username}/${key.name}`;
    try {
      const { keys, selectable, remember_listener, last_listener } = await (await api('keys')).json();
      if (current !== keyGeneration) return;
      remember = remember_listener;
      const previous = choice.value;
      const active = selectable ? keys.filter(key => key.status === 'active') : [];
      choice.replaceChildren(new Option('Select a key', ''));
      for (const key of active) choice.add(new Option(`${key.username || 'Unassigned'} / ${key.name}`, value(key)));
      choice.add(new Option('Enter manually', 'manual'));
      choice.hidden = !selectable;
      byID('listener-field').querySelector('label').htmlFor = selectable ? choice.id : token.id;
      const preferred = previous || (last_listener && value(last_listener));
      if (!selectable || !active.length || preferred === 'manual') choice.value = 'manual';
      else if (active.some(key => value(key) === preferred)) choice.value = preferred;
    } catch (error) {
      if (current !== keyGeneration) return;
      choice.replaceChildren(new Option('Enter manually', 'manual'));
      report(error);
    }
    controls();
  }
  choice.onchange = async () => {
    token.value = '';
    savingListener = remember && !!choice.value && choice.value !== 'manual';
    controls();
    if (!token.hidden) token.focus();
    if (!savingListener) return;
    try {
      await api('keys/selection', { method: 'PUT', headers: listenerHeaders(), keepalive: true });
    } catch (error) { report(error); }
    finally { savingListener = false; controls(); }
  };
  token.oninput = controls;

  function status(snapshot) {
    running = snapshot.server_state === 'running';
    pending = snapshot.profile_change?.state;
    if (keyed !== (running && snapshot.keyed)) {
      keyed = running && snapshot.keyed;
      keyGeneration++;
      remember = false;
      choice.value = token.value = '';
      if (!local && !byID('workflows').hidden) loadListeners();
    }
    const host = running && snapshot.workflows;
    show('local-tab', host);
    if (local && !host) switchMode(false);
    controls();
  }

  function switchMode(useLocal, preferred) {
    local = useLocal;
    byID('inference-tab').setAttribute('aria-pressed', String(!local));
    byID('local-tab').setAttribute('aria-pressed', String(local));
    for (const id of ['local-panel', 'workflow-dir', 'workflow-storage']) show(id, local);
    show('inference-panel', !local);
    load(preferred, !!preferred);
  }
  byID('inference-tab').onclick = () => switchMode(false);
  byID('local-tab').onclick = () => switchMode(true);

  function inputValues() {
    if (!inputs.childElementCount) return undefined;
    return Object.fromEntries(Array.from(inputs.querySelectorAll('select'), menu => [menu.name, menu.value]));
  }

  function renderInputs() {
    inputs.replaceChildren();
    for (const [key, input] of Object.entries(selected.effective.inputs || {})) {
      if (input.type !== 'select') continue;
      const row = element('div', null, 'flow-input');
      const label = element('label', input.label);
      const menu = element('select');
      menu.id = `flow-input-${key}`;
      menu.name = key;
      menu.autocomplete = 'off';
      label.htmlFor = menu.id;
      row.append(label, menu);
      for (const option of input.options) menu.add(new Option(option.label, option.value));
      menu.value = input.default;
      if (input.options.length <= 5 && input.options.every(option => option.label.length <= 12)) {
        const group = element('div', null, 'flow-options');
        group.setAttribute('role', 'group');
        group.setAttribute('aria-label', input.label);
        for (const option of input.options) {
          const button = element('button', option.label);
          button.type = 'button';
          button.value = option.value;
          button.onclick = () => { menu.value = option.value; sync(); };
          group.append(button);
        }
        function sync() {
          for (const button of group.children) button.setAttribute('aria-pressed', String(button.value === menu.value));
        }
        menu.onchange = sync;
        sync();
        row.append(group);
      }
      inputs.append(row);
    }
  }

  function controls() {
    const ready = listenerControls();
    byID('flow-new').disabled = busy || !library?.create;
    picker.disabled = busy || !picker.options.length;
    for (const id of ['flow-refresh', 'flow-edit', 'flow-delete', 'flow-restore', 'flow-deleted', 'local-tab', 'flow-prompt', 'flow-save']) byID(id).disabled = busy;
    for (const button of byID('flow-list').children) button.disabled = busy;
    if (!selected) return;
    const permissions = selected.permissions;
    byID('flow-enabled').disabled = busy || !permissions.toggle;
    const planning = selected.definition.steps?.[0]?.type !== 'direct';
    const reason = !running ? 'Gateway stopped' : pending ? 'Profile changes pending' : !library.enabled ? 'Router disabled' :
      selected.status !== 'enabled' ? 'Workflow disabled' : !permissions.run ? 'Run not permitted' :
      planning && !library.planner ? 'Planner pool unavailable' :
      planning && selected.effective.client_contract === 'todo' ? 'Requires a client with a todo tool' : '';
    const chat = selected.name === 'chat';
    for (const control of inputs.querySelectorAll('select, button')) control.disabled = busy || !!reason;
    byID('message').disabled = !chat || !!reason;
    byID('send').disabled = busy || !ready || !chat || !!reason;
    text('chat-state', reason);
    byID('flow-submit').disabled = busy || !ready || chat || !!reason;
    show('flow-submit', !request);
    show('flow-stop', !!request);
    text('flow-state', request ? 'Running' : reason);
  }

  function list() {
    const box = byID('flow-list');
    box.replaceChildren();
    picker.replaceChildren();
    const search = filter.value.trim().toLowerCase();
    for (const entry of library.entries) {
      if ((entry.status === 'deleted') !== deleted) continue;
      picker.add(new Option(`${entry.name} / ${entry.status}`, entry.name, false, entry === selected));
      if (!entry.name.toLowerCase().includes(search)) continue;
      const button = element('button');
      button.append(element('span', entry.name, 'mono'), element('small', entry.status));
      button.setAttribute('aria-pressed', String(entry.name === selected?.name));
      button.disabled = busy;
      button.onclick = () => { if (entry !== selected) select(entry); };
      box.append(button);
    }
    if (!box.childNodes.length) box.append(element('p', 'No matching workflows', 'muted'));
    picker.disabled = busy || !picker.options.length;
    show('flow-deleted', library.entries.some(item => item.status === 'deleted'));
    byID('flow-deleted').setAttribute('aria-pressed', String(deleted));
  }

  function select(entry) {
    generation++;
    selected = entry;
    list();
    text('flow-error', '');
    text('flow-notice', '');
    show('flow-selected', !!entry);
    if (!entry) return;
    const archived = entry.status === 'deleted';
    const chat = entry.name === 'chat';
    show('flow-chat-tab', chat && !archived);
    show('flow-run-tab', !chat && !archived);
    text('flow-title', entry.name);
    text('flow-origin', archived ? 'Deleted built-in' : entry.overridden ? 'Built-in override' : entry.builtin ? 'Built-in' : 'Profile');
    byID('flow-enabled').checked = entry.status === 'enabled';
    byID('flow-enabled').parentElement.hidden = archived;
    show('flow-delete', !archived && entry.permissions.manage);
    show('flow-edit', !archived && entry.permissions.manage);
    show('flow-restore', entry.builtin && (archived || entry.overridden) && entry.permissions.manage);
    const stages = byID('flow-stages');
    stages.replaceChildren();
    const flow = entry.effective;
    renderInputs();
    for (const step of flow.steps || []) {
      const stage = element('li');
      const target = step.pool ? `Pool: ${step.pool}` : step.pool_from ? `Input: ${step.pool_from}` : step.workload;
      stage.append(element('strong', step.name), element('small', [step.type, step.role, target].filter(Boolean).join(' / ')));
      if (step.depends_on?.length) stage.append(element('small', `After ${step.depends_on.join(', ')}`));
      stages.append(stage);
    }
    const limits = byID('flow-limits');
    limits.replaceChildren();
    if (flow.max_concurrent && flow.steps?.[0]?.type !== 'direct') {
      for (const [label, value] of [['Concurrent', flow.max_concurrent], ['Queue', flow.max_queued], ['Task limit', flow.max_tasks || 'Unlimited'], ['Client', flow.client_contract]]) {
        const item = element('span', label);
        item.append(element('strong', value));
        limits.append(item);
      }
    }
    byID('flow-result').replaceChildren();
    byID('flow-prompt').value = '';
    controls();
    view(archived ? 'history' : chat ? 'chat' : 'run');
  }

  function view(next) {
    tab = next;
    listenerControls();
    show('new-chat', next === 'chat');
    show('flow-inputs', inputs.childElementCount && (next === 'chat' || next === 'run'));
    show('flow-summary', selected.status !== 'deleted' && next !== 'chat');
    for (const key of tabs) {
      show(`flow-${key}`, key === next);
      byID(`flow-${key}-tab`).setAttribute('aria-pressed', String(key === next));
    }
    if (tab === 'definition') text('flow-source', JSON.stringify(byID('flow-effective').checked ? selected.effective : selected.definition, null, 2));
    if (tab === 'history') history().catch(report);
  }
  for (const key of tabs) byID(`flow-${key}-tab`).onclick = () => view(key);
  byID('flow-effective').onchange = () => view('definition');
  filter.oninput = () => { if (library) list(); };
  picker.onchange = () => select(library.entries.find(entry => entry.name === picker.value));
  byID('flow-deleted').onclick = () => {
    deleted = !deleted;
    filter.value = '';
    select(library.entries.find(entry => (entry.status === 'deleted') === deleted));
  };

  async function load(preferred = selected?.name, force = false) {
    if (local) return workflows.load();
    if (busy || editor.open) return;
    loadListeners();
    const current = ++generation;
    try {
      const data = await (await api(path)).json();
      if (current !== generation) return;
      if (!force && library?.revision === data.revision && selected?.name === preferred) {
        if (tab === 'history' && selected) await history();
        return;
      }
      library = data;
      const entry = data.entries.find(item => item.name === preferred) || data.entries.find(item => item.name === 'chat' && item.status === 'enabled') ||
        data.entries.find(item => item.builtin && item.status !== 'deleted') ||
        data.entries.find(item => item.status !== 'deleted') || data.entries[0];
      deleted = entry?.status === 'deleted';
      select(entry);
      controls();
    } catch (error) { report(error); }
  }
  byID('flow-refresh').onclick = () => load(selected?.name, true);

  function edit(create) {
    if (dirty()) return report(new Error('Save or discard your Configuration edits first.'));
    text('flow-editor-title', create ? 'Create workflow' : 'Edit workflow');
    text('flow-edit-error', '');
    name.disabled = !create;
    name.value = create ? '' : selected.name;
    const definition = create ? { steps: library.default_steps } : { ...selected.definition };
    delete definition.disabled;
    delete definition.deleted;
    source.value = JSON.stringify(definition, null, 2);
    initial = [name.value, source.value];
    editor.showModal();
    (create ? name : source).focus();
  }
  const changed = () => editor.open && (initial[0] !== name.value || initial[1] !== source.value);
  byID('flow-close').onclick = () => { if (!busy && (!changed() || confirm('Discard workflow edits?'))) editor.close(); };
  editor.oncancel = event => { event.preventDefault(); byID('flow-close').click(); };
  window.addEventListener('beforeunload', event => { if (changed()) { event.preventDefault(); event.returnValue = true; } });
  byID('flow-edit').onclick = () => edit(false);
  byID('flow-new').onclick = () => edit(true);

  function send(method, data, signal) {
    return api(path + (method === 'POST' ? '/run' : ''), { method, signal, body: JSON.stringify(data),
      headers: { 'Content-Type': 'application/json', 'If-Match': library.revision, ...(method === 'POST' ? listenerHeaders() : {}) } });
  }
  async function change(action, target = selected.name, definition) {
    if (busy) return;
    if (dirty()) return report(new Error('Save or discard your Configuration edits first.'));
    busy = true;
    controls();
    let result;
    try {
      result = await (await send('PUT', { action, name: target, definition })).json();
      editor.close();
      saved();
    } catch (error) {
      text(editor.open ? 'flow-edit-error' : 'flow-error', error.message);
    } finally { busy = false; controls(); }
    if (!result) return;
    filter.value = '';
    await load(target, true);
    text('flow-notice', `${running ? 'Saved' : 'Saved for next start:'} ${target}. Backup: ${result.backup}`);
  }
  byID('flow-edit-form').onsubmit = event => {
    event.preventDefault();
    try { change(name.disabled ? 'edit' : 'create', name.value.trim(), JSON.parse(source.value)); }
    catch (error) { text('flow-edit-error', error.message); }
  };
  byID('flow-enabled').onchange = async event => {
    const toggle = event.target;
    await change(toggle.checked ? 'enable' : 'disable');
    toggle.checked = selected?.status === 'enabled';
  };
  byID('flow-delete').onclick = () => {
    const message = selected.builtin ? 'Its override will be lost. You can restore the built-in definition.' : 'Its definition will be removed from the profile.';
    if (confirm(`Delete ${selected.name}? ${message}`)) change('delete');
  };
  byID('flow-restore').onclick = () => {
    if (confirm(`Restore the built-in ${selected.name} and discard any override?`)) change('restore');
  };

  function renderResult(id, result) {
    const box = byID(id);
    const settings = Object.entries(result.inputs || {}).map(([key, value]) => `${key}: ${value}`);
    const summary = [result.state, result.progress?.stage, ...settings, `${result.duration_ms} ms`, result.id];
    box.replaceChildren(element('p', summary.filter(Boolean).join(' / '), 'muted mono'));
    if (id === 'flow-past') box.append(element('pre', result.prompt));
    if (result.error) box.append(element('p', result.error, 'error'));
    if (result.output) box.append(element('pre', result.output));
    const tasks = result.progress?.tasks || [];
    if (!tasks.length) return;
    const list = element('ol', '', 'flow-tasks');
    list.setAttribute('aria-label', 'Pipeline tasks');
    for (const task of tasks) {
      const item = element('li');
      const title = task.title && task.title !== task.id ? `${task.id}: ${task.title}` : task.id;
      item.append(element('strong', title), element('small', [task.role, task.pool, task.status].filter(Boolean).join(' / ')));
      if (task.depends_on?.length) item.append(element('small', `After ${task.depends_on.join(', ')}`));
      list.append(item);
    }
    box.append(list);
  }
  byID('flow-run').onsubmit = async event => {
    event.preventDefault();
    if (busy || byID('flow-submit').disabled) return;
    const prompt = byID('flow-prompt').value.trim();
    if (!prompt) return;
    busy = true;
    request = new AbortController();
    controls();
    text('flow-error', '');
    byID('flow-result').replaceChildren();
    try {
      const response = await send('POST', { name: selected.name, prompt, inputs: inputValues() }, request.signal);
      renderResult('flow-result', await response.json());
      if (response.headers.get('X-LLMGW-History') === 'failed') text('flow-error', 'Could not save encrypted history.');
    } catch (error) { text('flow-error', request.signal.aborted ? 'Cancelled' : error.message); }
    finally { busy = false; request = null; controls(); }
  };
  byID('flow-stop').onclick = () => request?.abort();

  const runs = byID('flow-runs');
  async function history() {
    const current = ++generation;
    runs.replaceChildren();
    byID('flow-past').replaceChildren();
    const routed = byID('flow-routed');
    routed.replaceChildren();
    const data = await (await api(`${path}/runs`)).json();
    if (current !== generation) return;
    const manual = (data.manual || []).filter(item => item.name === selected.name);
    runs.disabled = !manual.length;
    runs.append(new Option(manual.length ? 'Select a run' : data.persistent ? 'No saved runs' : 'History unavailable without a vault', ''));
    for (const item of manual) runs.append(new Option(`${time(item.started)} / ${item.state} / ${item.id}`, item.id));
    for (const item of data.routed || []) {
      if (item.name !== selected.name) continue;
      const row = element('p', `${time(item.updated)} / ${item.state} / ${item.completed} of ${item.tasks} tasks`);
      row.append(element('small', item.id, 'mono'));
      routed.append(row);
    }
    if (!routed.childNodes.length) routed.append(element('p', 'No retained requests', 'muted'));
  }
  byID('flow-refresh-history').onclick = () => history().catch(report);
  runs.onchange = async () => {
    const current = ++generation;
    byID('flow-past').replaceChildren();
    if (!runs.value) return;
    try {
      const result = await (await api(`${path}/runs/${encodeURIComponent(runs.value)}`)).json();
      if (current === generation) renderResult('flow-past', result);
    } catch (error) { report(error); }
  };
  function openChat() {
    filter.value = '';
    switchMode(false, 'chat');
  }
  function chatBusy(active) {
    busy = active;
    controls();
  }
  return { status, load, openChat, chatBusy, listenerHeaders, loadListeners, inputValues, resetInputs: renderInputs, get revision() { return library?.revision; } };
}
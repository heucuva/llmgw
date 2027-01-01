import { icons } from './vendor.js';

const setupStages = {
  quick: ['select', 'models', 'mapping', 'review'],
  full: ['select', 'models', 'gateway', 'policies', 'mapping', 'review'],
  repair: ['select', 'restore', 'review'],
};
const stageLabels = {
  select: 'Start', models: 'Models', gateway: 'Gateway', policies: 'Policies',
  mapping: 'Pools', restore: 'Repair', review: 'Review',
};
const flowTitles = {
  setup: 'Gateway setup', repair: 'Repair profile',
  'quick-new': 'Quick setup', 'quick-edit': 'Quick edit',
  'full-new': 'Full setup', 'full-edit': 'Full edit',
};

function poolBadge(element, pool) {
  if (!pool.tasks?.length) return element('span', pool.name, 'pill');
  const details = element('details', null, 'setup-pool-tasks');
  details.append(element('summary', `${pool.name} (${pool.tasks.length})`, 'pill'));
  const tasks = element('ul');
  for (const task of pool.tasks) tasks.append(element('li', task.replaceAll('-', ' ')));
  details.append(tasks);
  return details;
}

function poolAssignments(element, assignments) {
  const list = element('div', null, 'setup-assignments');
  const levels = ['', 'Basic', 'General', 'Advanced', 'Expert'];
  let section = list;
  let names, previous;
  for (const [index, { pool, rank, capability }] of assignments.entries()) {
    if (section === list && rank > assignments[0].rank) {
      section = element('details', null, 'setup-more');
      const count = assignments.length - index;
      section.append(element('summary', `${count} more ${count === 1 ? 'pool' : 'pools'}`));
      list.append(section);
    }
    const label = [rank && `Rank ${rank}`, levels[capability]].filter(Boolean).join(' · ');
    if (label !== previous) {
      if (label) section.append(element('div', label, 'setup-rating'));
      names = element('div', null, 'memberships');
      section.append(names);
      previous = label;
    }
    names.append(poolBadge(element, pool));
  }
  return list;
}

function routeTable(element, icon, { pools, destinations }) {
  const table = element('table', null, 'setup-routes');
  if (destinations) table.classList.add('setup-destinations');
  const body = table.createTBody();
  const groups = new Map();
  if (destinations) {
    for (const { name, endpoint } of destinations) {
      if (!groups.has(endpoint)) groups.set(endpoint, element('div', null, 'memberships'));
      groups.get(endpoint).append(element('span', name, 'pill'));
    }
    for (const [endpoint, names] of groups) {
      const row = body.insertRow();
      row.insertCell().append(names, icon('arrow-right'));
      row.insertCell().append(element('code', endpoint, 'setup-endpoint'));
    }
  } else {
    // Rank and capability belong to the assignment, not the registration.
    for (const pool of pools) {
      for (const { name, model, rank = 0, capability = 0 } of pool.members) {
        if (!groups.has(name)) groups.set(name, { name, model, assignments: [] });
        groups.get(name).assignments.push({ pool, rank, capability });
      }
    }
    const models = [...groups.values()];
    for (const { assignments } of models) {
      assignments.sort((a, b) => a.rank - b.rank || b.capability - a.capability);
    }
    models.sort((a, b) => a.assignments[0].rank - b.assignments[0].rank);
    for (const { name, model, assignments } of models) {
      const row = body.insertRow();
      row.insertCell().append(poolAssignments(element, assignments), icon('arrow-right'));
      const target = row.insertCell();
      target.className = 'setup-model';
      target.append(element('strong', name), element('code', model));
    }
  }

  const columns = destinations ?
    [['cpu', `Models (${destinations.length})`], ['server', `Endpoints (${groups.size})`]] :
    [['layers', `Pools (${pools.length})`], ['cpu', `Models (${groups.size})`]];
  const header = table.createTHead().insertRow();
  for (const [symbol, title] of columns) {
    const cell = element('th');
    cell.scope = 'col';
    cell.append(icon(symbol), title);
    header.append(cell);
  }
  return table;
}

function reviewPanel(element, { review, destinations }, standalone) {
  const panel = element('section', null, 'setup-review');
  panel.setAttribute('aria-label', destinations ? 'Remote routing destinations' : 'Configuration review');
  panel.tabIndex = 0;
  function icon(name) {
    const node = element('i');
    node.dataset.lucide = name;
    node.setAttribute('aria-hidden', 'true');
    return node;
  }

  if (destinations) {
    panel.append(routeTable(element, icon, { destinations }));
    return panel;
  }

  const checks = element('div', null, 'setup-checks');
  checks.append(icon('shield-check'), 'Offline checks passed', element('small', 'No providers contacted'));
  const facts = element('dl', null, 'setup-facts');
  function fact(symbol, label, value) {
    const item = element('div');
    const term = element('dt');
    term.append(icon(symbol), label);
    item.append(term, element('dd', value));
    facts.append(item);
  }
  fact('server', 'Listener', review.listen);
  fact('key-round', 'Local access', review.require_keys ? 'API key required' : 'No API key');
  fact('activity', 'Remote routing', review.allow_remote ? 'Allowed' : 'Disabled');
  if (review.admin_mode) {
    const modes = { ephemeral: 'Temporary key', rsa: 'RSA public key', vault: 'Admin vault' };
    fact('lock-keyhole', 'Administration', modes[review.admin_mode] || review.admin_mode);
    fact('monitor', 'Web console', review.web ? 'Enabled' : 'Disabled');
  }
  panel.append(checks, facts);

  if (review.require_keys || review.key_envs?.length) {
    const tasks = element('section', null, 'setup-tasks');
    const heading = element('h3');
    heading.append(icon('key-round'), 'Before serving');
    tasks.append(heading);
    if (review.require_keys) {
      if (review.passphrase && !standalone) {
        tasks.append(element('div', 'A passphrase-only listener vault requires llmgw setup or llmgw setup --web in a terminal.'));
      } else {
        tasks.append(element('div', 'Saving prepares the listener vault and issues a key if none is active.'));
        if (review.passphrase) tasks.append(element('div', 'After Finish, enter the vault passphrase in the terminal.'));
      }
    }
    if (review.key_envs?.length) {
      const keys = element('ul');
      for (const name of review.key_envs) {
        const item = element('li');
        item.append(element('code', name), review.missing_envs?.includes(name) ? ' Missing' : ' Set');
        keys.append(item);
      }
      tasks.append(element('div', 'Provider environment variables:'), keys);
    }
    panel.append(tasks);
  }

  if (review.pools?.length) panel.append(routeTable(element, icon, review));
  for (const note of review.notes || []) panel.append(element('div', note, 'setup-note'));
  return panel;
}

function modelList(element, models, act) {
  const panel = element('section', null, 'setup-choices setup-catalog');
  const toolbar = element('div', null, 'setup-catalog-bar');
  const heading = element('h3', 'Models');
  const enabled = models.filter(model => model.enabled).length;
  const total = element('small', `${enabled} of ${models.length} enabled`);
  total.setAttribute('role', 'status');
  heading.append(total);

  function command(label, action, className, symbol) {
    const button = element('button', null, className);
    button.type = 'button';
    if (symbol) {
      const icon = element('i');
      icon.dataset.lucide = symbol;
      icon.setAttribute('aria-hidden', 'true');
      button.append(icon);
    }
    button.append(label);
    button.onclick = () => act(action);
    return button;
  }

  const add = command('New Model', 'new', 'primary', 'plus');
  toolbar.append(heading, command('Import', 'import'), add);
  const scroller = element('div', null, 'setup-catalog-scroll');
  const table = element('table');
  table.setAttribute('aria-label', 'Configured models');
  const header = table.createTHead().insertRow();
  for (const title of ['Model', 'Provider', 'Enable', '']) {
    const cell = element('th', title);
    cell.scope = 'col';
    if (!title) cell.setAttribute('aria-label', 'Actions');
    header.append(cell);
  }
  const body = table.createTBody();
  for (const model of models) {
    const row = body.insertRow();
    const name = row.insertCell();
    name.className = 'setup-model';
    name.append(element('strong', model.name));
    if (model.model !== model.name) name.append(element('code', model.model));
    name.append(element('small', model.provider, 'setup-compact-provider'));
    row.insertCell().textContent = model.provider;

    const toggle = command('', `${model.enabled ? 'disable' : 'enable'}:${model.name}`, 'setup-enable');
    toggle.setAttribute('role', 'switch');
    toggle.setAttribute('aria-checked', String(model.enabled));
    toggle.setAttribute('aria-label', `Enable ${model.name}`);
    toggle.title = `${model.enabled ? 'Disable' : 'Enable'} ${model.name}`;
    toggle.dataset.name = model.name;
    row.insertCell().append(toggle);
    const edit = command('Edit', `edit:${model.name}`, 'setup-edit');
    edit.setAttribute('aria-label', `Edit ${model.name}`);
    edit.dataset.name = model.name;
    row.insertCell().append(edit);
  }
  scroller.append(table);
  if (!models.length) scroller.append(element('p', 'No models configured.', 'muted'));
  panel.append(toolbar, scroller);
  return panel;
}

function modelEditor(element, prompt) {
  const panel = element('section', null, 'setup-choices setup-model-editor');
  panel.append(element('h3', prompt.title));
  const values = prompt.edit;
  function field(title, value, type = 'text') {
    const label = element('label', title);
    const input = element('input');
    input.type = type;
    input.spellcheck = false;
    input.required = true;
    input.value = value;
    label.append(input);
    panel.append(label);
    return input;
  }
  const model = field('Model ID', values.model);
  const url = values.base_url != null ? field('Local base URL', values.base_url, 'url') : null;
  const key = values.key_env != null ? field('Credential environment variable', values.key_env) : null;
  if (key) {
    key.required = false;
    key.pattern = '[A-Za-z_][A-Za-z0-9_]*';
    key.placeholder = 'Variable name only';
  }
  const capacity = field('Capacity', values.capacity === 'unlimited' ? 1 : values.capacity, 'number');
  capacity.min = 1;
  const limits = element('div', null, 'setup-model-capacity');
  panel.append(limits);
  limits.append(capacity.parentElement);
  const unlimited = element('input');
  unlimited.type = 'checkbox';
  unlimited.checked = capacity.disabled = values.capacity === 'unlimited';
  unlimited.onchange = () => { capacity.disabled = unlimited.checked; };
  const limit = element('label', null, 'setup-unlimited');
  limit.append(unlimited, 'Unlimited');
  limits.append(limit);
  return {
    panel, model,
    get value() {
      return JSON.stringify({
        model: model.value.trim(), capacity: unlimited.checked ? 'unlimited' : capacity.valueAsNumber,
        base_url: url?.value.trim(), key_env: key?.value.trim(),
      });
    },
  };
}

export function setupWizard({ api, element, dirty, saved, copyKey, standalone = false }) {
  const dialog = element('dialog');
  dialog.id = 'setup-dialog';
  dialog.setAttribute('aria-labelledby', 'setup-title');
  const form = element('form');
  form.autocomplete = 'off';
  const title = element('h2');
  title.id = 'setup-title';
  const heading = element('div', null, 'setup-heading');
  const count = element('span', null, 'pill');
  count.setAttribute('role', 'status');
  count.hidden = true;
  heading.append(title, count);
  const steps = element('ol', null, 'setup-steps');
  steps.setAttribute('aria-label', 'Setup progress');
  const fields = element('div', null, 'setup-fields');
  const error = element('p', '', 'error');
  error.setAttribute('role', 'alert');
  const buttons = element('div', null, 'actions');
  const cancel = element('button', 'Cancel');
  const back = element('button', 'Back');
  const next = element('button', 'Continue', 'primary');
  cancel.type = back.type = 'button';
  buttons.append(cancel, back, next);
  form.append(heading, steps, fields, error, buttons);
  dialog.append(form);
  document.body.append(dialog);
  let answers = [], version, question, control, terminalPrompt;

  function updateGuide(complete = false) {
    const mode = question.stage === 'select' ? control.value : question.flow.split('-')[0];
    const stages = setupStages[mode] || setupStages.quick;
    const active = complete ? stages.length : stages.indexOf(question.stage);
    count.hidden = complete;
    if (!complete) {
      count.textContent = `Step ${active + 1} of ${stages.length}`;
      count.append(element('span', `: ${stageLabels[question.stage]}`, 'setup-compact-label'));
    }
    steps.replaceChildren(...stages.map((stage, index) => {
      const item = element('li');
      const done = index < active;
      item.classList.toggle('done', done);
      if (index === active) item.setAttribute('aria-current', 'step');
      item.setAttribute('aria-label', `${stageLabels[stage]}${done ? ', completed' : ''}`);
      const marker = element('span', done ? '' : index + 1, 'setup-marker');
      marker.setAttribute('aria-hidden', 'true');
      item.append(marker, element('span', stageLabels[stage], 'setup-step-label'));
      return item;
    }));
  }

  function choiceButtons(prompt, previous) {
    const group = element('fieldset', null, 'setup-choices');
    const legend = element('legend', prompt.title);
    if (prompt.review?.backup) legend.append(element('small', 'A verified backup will be kept before replacement.'));
    if (prompt.review) terminalPrompt = standalone && prompt.review.passphrase;
    if (prompt.id === 'format' && terminalPrompt) legend.append(element('small', 'Finish will prompt for the listener vault passphrase in the terminal.'));
    const options = element('div', null, 'setup-options');
    group.append(legend, options);
    const selected = previous?.id === prompt.id ? previous.value : prompt.default;
    for (const [index, choice] of prompt.choice_buttons.entries()) {
      const button = element('button');
      button.type = 'button';
      button.value = choice.value;
      const label = element('strong', choice.label);
      const detail = element('small', choice.description);
      label.id = `setup-option-${index}`;
      detail.id = `setup-detail-${index}`;
      button.setAttribute('aria-labelledby', label.id);
      button.setAttribute('aria-describedby', detail.id);
      button.setAttribute('aria-pressed', String(choice.value === selected));
      button.append(label, detail);
      button.onclick = () => {
        if (next.disabled) return;
        control.setAttribute('aria-pressed', 'false');
        control = button;
        button.setAttribute('aria-pressed', 'true');
        if (prompt.stage === 'select') updateGuide();
      };
      options.append(button);
    }
    control = options.querySelector('[aria-pressed=true]');
    if (!control) throw new Error('Setup did not provide a valid selection.');
    return group;
  }

  function render(prompt, previous) {
    const returning = question?.id;
    question = prompt;
    title.textContent = flowTitles[prompt.flow];
    if (prompt.id === 'model-list') {
      const scrollTop = fields.querySelector('.setup-catalog-scroll')?.scrollTop || 0;
      const focused = document.activeElement?.dataset.name;
      control = { value: 'continue' };
      const panel = modelList(element, prompt.models || [], value => {
        if (!next.disabled) advance([...answers, { id: 'model-list', value }]);
      });
      updateGuide();
      fields.replaceChildren(panel);
      icons();
      panel.querySelector('.setup-catalog-scroll').scrollTop = scrollTop;
      const change = answers[lastModelChange()]?.value;
      let target;
      if (returning === 'model-list' && focused) {
        target = [...panel.querySelectorAll('[role=switch]')].find(button => button.dataset.name === focused);
      } else if (returning === 'model-edit' && change?.startsWith('edit:')) {
        target = [...panel.querySelectorAll('.setup-edit')].find(button => button.dataset.name === change.slice(5));
      } else if (change === 'new' && !previous) {
        target = panel.querySelector('tr:last-child .setup-edit');
      }
      (target || panel.querySelector('.primary')).focus({ preventScroll: true });
      target?.closest('tr').scrollIntoView({ block: 'nearest' });
      return;
    }
    if (prompt.id === 'model-edit') {
      control = modelEditor(element, prompt);
      updateGuide();
      fields.replaceChildren(control.panel);
      control.model.focus();
      return;
    }
    if (prompt.choice_buttons) {
      const group = choiceButtons(prompt, previous);
      updateGuide();
      if (prompt.review || prompt.destinations?.length) {
        const panel = reviewPanel(element, prompt, standalone);
        fields.replaceChildren(panel, group);
        icons();
        panel.focus();
      } else {
        fields.replaceChildren(group);
        fields.scrollTop = 0;
        control.focus();
      }
      return;
    }
    const label = element('label', prompt.title);
    label.htmlFor = 'setup-answer';
    if (prompt.id === 'file') {
      control = element('input');
      control.type = 'file';
      control.accept = '.json,.yaml,.yml';
      control.required = true;
    } else {
      control = element(prompt.multiline ? 'textarea' : 'input');
      control.spellcheck = false;
    }
    control.id = label.htmlFor;
    if (control.type !== 'file') control.value = previous?.id === prompt.id ? previous.value : prompt.default || '';
    updateGuide();
    fields.replaceChildren(label, control);
    control.focus();
  }

  function showListenerKey(name, value) {
    const label = element('label', `Listener key ${name} (shown once)`);
    const input = element('input', null, 'mono');
    input.readOnly = true;
    input.value = value;
    label.append(input);
    const copy = element('button');
    copy.type = 'button';
    const icon = element('i');
    icon.dataset.lucide = 'clipboard';
    copy.append(icon, 'Copy key');
    const status = element('span', '', 'muted');
    status.setAttribute('role', 'status');
    copy.onclick = () => copyKey(input, status);
    const actions = element('div', null, 'actions');
    actions.append(copy, status);
    fields.append(label, actions);
    icons();
  }

  async function advance(updated, cancelRun = false) {
    error.textContent = '';
    next.disabled = back.disabled = cancel.disabled = true;
    try {
      if (dirty?.()) throw new Error('Save or discard your profile edits first.');
      const headers = { 'Content-Type': 'application/json' };
      if (version) headers['If-Match'] = version;
      const body = JSON.stringify(cancelRun ? { cancel: true } : { answers: updated, model_table: true });
      const response = await api('setup', { method: 'POST', headers, body });
      version = response.headers.get('etag');
      const result = await response.json();
      const previous = answers[updated.length];
      answers = updated;
      if (result.prompt) {
        render(result.prompt, previous);
      } else {
        count.hidden = true;
        if (result.canceled) steps.replaceChildren();
        else updateGuide(true);
        question = null;
        answers = [];
        control = null;
        title.textContent = result.canceled ? 'Setup canceled' : 'Configuration saved';
        fields.replaceChildren(element('p', result.canceled ? 'Profile unchanged.' : `Saved: ${result.file}`));
        if (result.backup) fields.append(element('p', `Backup: ${result.backup}`));
        if (result.missing_envs?.length) {
          fields.append(element('p', `Set before serving: ${result.missing_envs.join(', ')}`, 'setup-tasks'));
        }
        if (standalone) {
          buttons.hidden = true;
          if (result.key_name) fields.append(element('p', `Listener key ${result.key_name} is shown once in the terminal.`));
          fields.append(element('p', 'You can close this tab.', 'muted'));
        } else if (!result.canceled) {
          if (result.listener_key) showListenerKey(result.key_name, result.listener_key);
          const message = result.created || result.migrated ?
            'Stop this console and run llmgw serve with the saved profile. If you use -c, update the filename.' :
            'Reload or restart the gateway to apply changes.';
          fields.append(element('p', message));
        }
        if (!result.canceled && !result.migrated) saved?.();
      }
    } catch (failure) {
      error.textContent = failure.message;
    } finally {
      next.hidden = !question;
      back.hidden = !question || !answers.length;
      back.textContent = question?.id === 'model-list' && lastModelChange() >= 0 ? 'Undo change' : 'Back';
      next.textContent = question?.id === 'format' ? 'Finish' : question?.id === 'model-edit' ? 'Apply changes' : 'Continue';
      cancel.textContent = question || standalone ? 'Cancel' : 'Close';
      next.disabled = back.disabled = cancel.disabled = false;
    }
  }

  form.onsubmit = async event => {
    event.preventDefault();
    if (!question || next.disabled) return;
    try {
      const value = control.type === 'file' ? await control.files[0].text() : control.value;
      await advance([...answers, { id: question.id, value }]);
    } catch (failure) {
      error.textContent = failure.message;
    }
  };
  function lastModelChange() {
    return answers.findLastIndex(answer => answer.id === 'model-list');
  }
  back.onclick = () => advance(answers.slice(0, question.id === 'model-list' ? lastModelChange() : -1));
  cancel.onclick = () => standalone ? advance([], true) : dialog.close();
  dialog.oncancel = event => {
    if (cancel.disabled || standalone) event.preventDefault();
    if (standalone && !buttons.hidden && !cancel.disabled) cancel.click();
  };
  dialog.onclose = () => {
    fields.replaceChildren();
    steps.replaceChildren();
    count.hidden = true;
    answers = [];
    question = version = control = null;
  };
  return function run() {
    if (dialog.open) return;
    title.textContent = 'Opening setup...';
    if (standalone) {
      // Keep the header theme controls interactive during setup.
      dialog.setAttribute('closedby', 'closerequest');
      dialog.show();
    } else {
      dialog.showModal();
    }
    advance([]);
  };
}

export function setupCommands(options) {
  const { byID, show, text } = options;
  const run = setupWizard(options);
  byID('run-setup').onclick = run;
  function command(line) {
    switch (line) {
      case '/setup':
        run();
        return true;
      case '/workflows unhide setup':
        show('setup-workflow', true);
        location.hash = 'workflows';
        return true;
      case '/workflows hide setup':
        show('setup-workflow', false);
        text('command-result', 'Workflow hidden');
        return true;
      default:
        return false;
    }
  }
  byID('admin-command').onsubmit = event => {
    event.preventDefault();
    const input = byID('command-line');
    text('command-result', '');
    if (command(input.value.trim())) input.value = '';
    else text('command-result', 'Unknown console command');
  };
  return command;
}

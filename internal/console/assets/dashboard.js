import { Chart, ChevronDown, ChevronUp, ChevronsUpDown, icon } from './vendor.js';

const byID = id => document.getElementById(id);
const text = (id, value) => { byID(id).textContent = value; };
const number = value => value.toLocaleString();
const prefixes = ['', 'k', 'M', 'G', 'T', 'P', 'E', 'Z', 'Y', 'R', 'Q'];
const significant = new Intl.NumberFormat([], {maximumSignificantDigits: 3});

function quantity(value, digits, unit = '') {
  if (Math.abs(value) < 1000) return (digits == null ? number(value) : value.toFixed(digits)) + (unit ? ` ${unit}` : '');
  let index = 0;
  while (Math.abs(+value.toPrecision(3)) >= 1000 && index < prefixes.length - 1) {
    value /= 1000;
    index++;
  }
  return `${significant.format(value)} ${prefixes[index]}${unit}`;
}

const sum = (rows, field) => rows.reduce((total, row) => total + (row[field] || 0), 0);
const duration = ms => ms >= 1000 ? quantity(ms / 1000, 2, 's') : `${Math.round(ms)} ms`;
const rate = value => value ? `${value.toFixed(1)} tok/s` : 'N/A';
const percent = (value, limit) => limit ? `${(value / limit * 100).toFixed(1)}%` : 'N/A';
const matches = (field, values) => values.join(' ').toLowerCase().includes(byID(field).value.trim().toLowerCase());
const clock = new Intl.DateTimeFormat([], {hour: '2-digit', minute: '2-digit', hourCycle: 'h23'});
const compact = new Intl.NumberFormat([], {notation: 'compact', maximumFractionDigits: 1});
const graphs = new Map();
const measured = new Set(['mean_ms', 'first_output_ms', 'output_rate']);
const blocked = [['queue_full', 'Queue full', '--failed'], ['queue_timeout', 'Timeout', '--secondary'],
  ['queue_disabled', 'Queue disabled', '--muted'], ['pool_inactive', 'Inactive']];
const outcomes = [['gateway_busy', 'Busy responses', '--failed'], ['capacity_recoveries', 'Planner recoveries']];
const series = [
  ['Requests', 'requests', [['requests', 'Finished'], ['failed', 'Failed', '--failed'], ['canceled', 'Canceled', '--secondary']]],
  ['Token usage', 'tokens', [['input_tokens', 'Input', '--secondary'], ['output_tokens', 'Output']]],
  ['Response latency', 'ms', [['mean_ms', 'Mean'], ['first_output_ms', 'First output', '--secondary']]],
  ['Output throughput', 'tok/s', [['output_rate', 'Output rate', '--secondary']]],
  ['Model calls', 'calls', [['calls', 'Generations']]],
  ['Reasoning watchdog', 'events', [['reasoning_warnings', 'Warnings', '--secondary'], ['reasoning_stops', 'Stops', '--failed']]],
  ['Blocked reservations', 'events', blocked],
  ['Capacity outcomes', 'events', outcomes],
];

function node(tag, content) {
  const result = document.createElement(tag);
  if (content != null) result.append(content);
  return result;
}

function bytes(value) {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let index = 0;
  while (value >= 1024 && index < units.length - 1) { value /= 1024; index++; }
  return `${number(+value.toFixed(2))} ${units[index]}`;
}

function usedSlots({active, available}) {
  return `${quantity(active)} / ${available === 'unlimited' ? available : quantity(active + available)}`;
}

function meter(row) {
  const {name, active, available, capacity, disabled} = row;
  const slots = node('span');
  slots.className = 'slot-count';
  slots.title = `${number(active)} used, ${number(available)} available, ${number(capacity)} configured`;
  if (available !== 'unlimited') {
    const progress = node('progress');
    progress.max = active + available || 1;
    progress.value = active;
    progress.setAttribute('aria-label', `${name} slots used`);
    progress.setAttribute('aria-valuetext', slots.title);
    slots.append(progress);
  }
  slots.append(usedSlots(row));
  if (available !== 'unlimited') slots.append(node('small', `${quantity(available)} available${disabled ? ' (disabled)' : ''}`));
  return slots;
}

function table(id, rows, empty) {
  const body = byID(id);
  const focused = document.activeElement;
  const focusRow = body.contains(focused) && focused.matches('a, .membership-toggle') ? focused.closest('tr').cells[0].textContent : null;
  body.replaceChildren();
  for (const values of rows) {
    const row = node('tr');
    for (const value of values) row.append(node('td', value));
    body.append(row);
    if (focusRow !== null && row.cells[0].textContent === focusRow) {
      const target = focused.matches('a') ? Array.from(row.querySelectorAll('a')).find(link => link.href === focused.href) : null;
      (target?.hidden === false ? target : row.querySelector('.membership-toggle'))?.focus({preventScroll: true});
    }
  }
  if (!rows.length) {
    const cell = node('td', empty);
    cell.colSpan = body.closest('table').tHead.rows[0].cells.length;
    cell.className = 'empty';
    body.append(node('tr', cell));
  }
}

function options(select, items) {
  const current = select.value;
  if (select.options.length === items.length && items.every(([key], index) => select.options[index].value === key)) return;
  select.replaceChildren(...items.map(([key, name]) => new Option(name, key)));
  select.value = items.some(([key]) => key === current) ? current : items[0][0];
}

const poolHash = name => `#pools?${new URLSearchParams({name})}`;
const meanTime = model => model.calls ? duration(model.mean_ms) : 'N/A';

function poolLink(name) {
  const link = node('a', name);
  link.href = poolHash(name);
  return link;
}

const elapsed = ms => ms < 60000 ? duration(ms) : `${Math.floor(ms / 60000)}m ${Math.floor(ms / 1000) % 60}s`;

function summarizeProgress(requests) {
  if (!requests.length) return text('progress-summary', 'None in flight');
  const stages = new Map();
  let longest = 0;
  for (const request of requests) {
    stages.set(request.stage, (stages.get(request.stage) || 0) + 1);
    longest = Math.max(longest, request.elapsed_ms);
  }
  const parts = [...stages.keys()].sort().map(stage => `${number(stages.get(stage))} ${stage.replaceAll('_', ' ')}`);
  parts.push(`Longest ${elapsed(longest)}`);
  text('progress-summary', parts.join(' / '));
}

function renderProgress(requests) {
  const rows = [];
  const outputLabels = {reasoning: 'Reasoning', response: 'Writing response', tool_call: 'Tool call'};
  let visible = 0;
  function matchesTask(task) {
    return matches('progress-filter', [task.id, task.api, task.username, task.workflow, task.stage.replaceAll('_', ' '),
      outputLabels[task.output_kind], task.pool, task.phase, task.reason]) ||
      (task.workers || []).some(matchesTask);
  }
  function addTask(label, task) {
    const output = outputLabels[task.output_kind];
    const stage = node('span', task.stage === 'generating' && output ? output : task.stage.replaceAll('_', ' '));
    stage.className = task.stage === 'queued' ? 'pill waiting' : 'pill';
    if (task.output_kind === 'reasoning') stage.classList.add('reasoning');
    const details = [];
    if (task.round) details.push(`Round ${number(task.round)}`);
    if (task.phase) details.push(task.phase);
    if (task.pass) details.push(`Pass ${number(task.pass)}`);
    if (task.reason === 'summary') details.push('Specialist summary');
    if (output && task.stage !== 'generating') details.push(output);
    if (task.stage === 'queued') {
      details.push(`#${number(task.position)} in queue`, `Waiting ${elapsed(task.queued_ms || 0)}`);
      if (task.reason === 'cooldown') details.push(task.cooldown_ms ? `Cooldown ${elapsed(task.cooldown_ms)}` : 'Cooldown');
      if (task.reason === 'schedule') details.push('Outside schedule');
      if (task.reason === 'capacity') details.push('At capacity');
    }
    let received = '';
    if (task.stage === 'generating' || task.reason === 'summary' || task.received_bytes) {
      const count = task.received_bytes || 0;
      received = node('span', `${number(count)} B`);
      received.title = count ? `${bytes(count)} received from the model in this call` : 'Waiting for the first upstream byte';
    }
    const user = task.id ? task.username || 'Unnamed' : '';
    const workflow = task.id ? task.workflow || 'Pending' : '';
    rows.push([label, user, workflow, stage, task.pool ? poolLink(task.pool) : '', details.join(' / '), received,
      task.elapsed_ms == null ? '' : elapsed(task.elapsed_ms)]);
    for (const [index, worker] of (task.workers || []).entries()) addTask(node('small', `Worker ${index + 1}`), worker);
  }
  for (const request of requests.toSorted((left, right) => right.elapsed_ms - left.elapsed_ms || left.id.localeCompare(right.id))) {
    if (!matchesTask(request)) continue;
    visible++;
    const label = node('span', request.api === 'responses' ? 'Responses' : 'Chat');
    const id = node('small', request.id);
    id.className = 'mono';
    label.append(' ', id);
    addTask(label, request);
  }
  text('progress-count', visible === requests.length ? `${number(visible)} in flight` : `${number(visible)} of ${number(requests.length)}`);
  table('progress-rows', rows, requests.length ? 'No matching requests' : 'No live requests');
}

const failureHash = fields => `#failures?${new URLSearchParams(fields)}`;
const failureTime = new Intl.DateTimeFormat([], {month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23'});
const failureStatus = item => item.error_status ? `HTTP ${item.status} / error ${item.error_status}` :
  item.status >= 200 && item.status < 300 ? `HTTP ${item.status} / stream failed` : `HTTP ${item.status}`;
const blockers = {
  capacity: 'Eligible slots busy', pool_limit: 'Pool concurrency limit reached',
  queue_order: 'Earlier requests waiting', schedule: 'Outside schedule', cooldown: 'In cooldown',
};
let dismissedFailure;

function failureNotice(failures, page) {
  const latest = failures[0];
  const notice = byID('failure-notice');
  byID('failure-badge').hidden = !latest;
  text('failure-badge', number(failures.length));
  if (!latest) {
    notice.hidden = true;
    dismissedFailure = undefined;
    return;
  }
  const key = `${latest.time}/${latest.number}`;
  notice.hidden = page === 'failures' || dismissedFailure === key;
  if (notice.hidden || notice.dataset.failure === key) return;
  notice.dataset.failure = key;
  text('failure-title', `Request #${latest.number} failed · ${failureStatus(latest)} · ${failureTime.format(new Date(latest.time))}`);
  text('failure-detail', [latest.username, latest.workflow, latest.stage, latest.pool, latest.model, latest.reason].filter(Boolean).join(' · '));
  byID('dismiss-failure').onclick = () => {
    dismissedFailure = key;
    notice.hidden = true;
  };
}

function renderFailures(failures) {
  const query = new URLSearchParams(location.hash.split('?')[1]);
  const model = query.get('model'), pool = query.get('pool');
  byID('failure-clear').hidden = !model && !pool;
  const rows = [];
  for (const item of failures) {
    if ((model && item.model !== model) || (pool && item.pool !== pool)) continue;
    const when = failureTime.format(new Date(item.time));
    const status = failureStatus(item);
    const context = [item.pinned && `Pinned to ${item.pinned}`, blockers[item.blocked],
      item.upstream_status && `Upstream HTTP ${item.upstream_status}`].filter(Boolean).join(' · ');
    if (!matches('failure-filter', [when, `#${item.number}`, item.id, item.api, status, item.username, item.workflow,
      item.stage, item.pool, item.model, item.reason, item.code, context])) continue;
    const request = node('span', when);
    request.append(node('small', `#${item.number} · ${item.api}`));
    if (item.id) {
      const id = node('small', item.id);
      id.className = 'mono';
      request.append(id);
    }
    const outcome = node('span', status);
    outcome.className = 'pill expired';
    const detail = node('div', outcome);
    detail.append(' ', node('strong', item.code), node('div', item.reason));
    if (context) detail.append(node('small', context));
    const stage = node('span', item.stage.replaceAll('_', ' '));
    if (item.round) stage.append(node('small', `Round ${item.round}`));
    rows.push([request, detail, item.username || '—', item.workflow || '—', stage,
      item.pool ? poolLink(item.pool) : '—', item.model || '—', elapsed(item.elapsed_ms)]);
  }
  text('failure-count', [`${number(rows.length)} of ${number(failures.length)}`, model, pool].filter(Boolean).join(' · '));
  table('failure-rows', rows, failures.length ? 'No matching failures' : 'No failed requests');
}

function renderPoolSummary(pools) {
  const rows = [];
  for (const pool of pools) {
    const members = (pool.members || []).map(model => model.name);
    if (!matches('pool-filter', [pool.name, pool.strategy, ...members])) continue;
    rows.push([poolLink(pool.name), members.join(', ') || 'No enabled models', pool.strategy,
      meter(pool), number(pool.queued),
      ...blocked.map(([field]) => number(pool[field] ?? 0))]);
  }
  text('pool-count', `${rows.length} of ${pools.length}`);
  table('pool-rows', rows, pools.length ? 'No matching pools' : 'No active pools');
}

function warmupMeter({name, warmup}) {
  if (!warmup) return 'N/A';
  const {samples, target, failed, stale} = warmup;
  const meter = node('span', `${quantity(samples)} / ${quantity(target)}`);
  meter.title = `${number(samples)} / ${number(target)}`;
  meter.className = 'warmup';
  const bar = node('progress');
  bar.max = target;
  bar.value = samples;
  bar.setAttribute('aria-label', `${name} latency samples`);
  bar.setAttribute('aria-valuetext', `${number(samples)} of ${number(target)} samples`);
  meter.append(bar);
  if (failed || stale) {
    meter.classList.add(failed ? 'failed' : 'stale');
    meter.append(node('small', failed ? 'Last call failed' : 'Expired'));
  }
  return meter;
}

const visibleMemberships = 5;
const expandedModels = new Set();
const modelSort = {column: 'Registration', direction: 1};
const names = new Intl.Collator([], {numeric: true});

function memberships(model) {
  const tags = node('div');
  tags.className = 'memberships';
  const links = model.pools.map(name => {
    const link = poolLink(name);
    link.className = 'pill';
    return link;
  });
  tags.append(...links);
  const overflow = links.slice(visibleMemberships);
  if (overflow.length) {
    const toggle = node('button');
    toggle.type = 'button';
    toggle.className = 'membership-toggle';
    function update() {
      const open = expandedModels.has(model.name);
      for (const link of overflow) link.hidden = !open;
      toggle.title = open ? `Collapse pools for ${model.name}` : `Show ${number(overflow.length)} more pools for ${model.name}`;
      toggle.setAttribute('aria-label', toggle.title);
      toggle.setAttribute('aria-expanded', String(open));
      toggle.replaceChildren(open ? 'Less' : `+${quantity(overflow.length)}`, icon(open ? ChevronUp : ChevronDown, {'aria-hidden': true}));
    }
    toggle.onclick = () => {
      if (expandedModels.has(model.name)) expandedModels.delete(model.name);
      else expandedModels.add(model.name);
      update();
    };
    update();
    tags.append(toggle);
  }
  return tags;
}

function metric(value, digits) {
  const label = quantity(value, digits);
  if (Math.abs(value) < 1000) return label;
  const result = node('span', label);
  result.title = number(value);
  return result;
}

function sortModels(header, models, columns, empty) {
  const {column, direction} = modelSort;
  for (const [index, [label, , , hint]] of columns.entries()) {
    const cell = header.cells[index];
    const button = cell.firstElementChild;
    const active = column === label;
    const next = active ? -direction : 1;
    cell.setAttribute('aria-sort', active ? (direction === 1 ? 'ascending' : 'descending') : 'none');
    button.title = `${hint ? hint + '. ' : ''}Sort ${next === 1 ? 'ascending' : 'descending'}`;
    button.onclick = () => {
      modelSort.column = label;
      modelSort.direction = next;
      modelTable(models, empty);
    };
    const arrow = active ? (direction === 1 ? ChevronUp : ChevronDown) : ChevronsUpDown;
    button.replaceChildren(label, icon(arrow, {'aria-hidden': true}));
  }
  const [, , value] = columns.find(([label]) => label === column);
  return models.toSorted((left, right) => {
    const first = value(left), second = value(right);
    if ((first == null) !== (second == null)) return first == null ? 1 : -1;
    let order = typeof first === 'string' ? names.compare(first, second) : first - second;
    if (!order && column === 'Slots') {
      const free = model => model.available === 'unlimited' ? Infinity : model.available;
      order = free(left) - free(right);
    }
    return direction * order || names.compare(left.name, right.name);
  });
}

function modelTable(models, empty, pool) {
  const columns = [['Registration', model => model.name, model => model.name]];
  if (!pool) columns.push(['Memberships', memberships, model => model.pools.length, 'Number of pools']);
  columns.push(['Slots', meter, model => model.active, 'Slots in use, then available slots']);
  columns.push(['Failures', model => {
    if (!model.failures) return '0';
    const link = node('a', number(model.failures));
    link.href = failureHash(pool ? {model: model.name, pool: pool.name} : {model: model.name});
    link.className = 'pill expired';
    link.title = `View recent failed requests for ${model.name}`;
    return link;
  }, model => model.failures, 'Recent failed requests associated with this model, excluding queue failures']);
  if (pool?.strategy === 'fastest') {
    columns.push(['Warm-up', warmupMeter, null, 'Current successful latency samples / configured target for this pool']);
  }
  const count = (label, field, hint) => [label, model => metric(model[field] ?? 0), model => model[field] ?? 0, hint];
  columns.push(
    count('Assignments', 'assignments', 'New worker reservations, including work still in progress'),
    count('Continuations', 'continuations', 'Resumed work pinned to the same worker, excluding retries'),
    count('Retries', 'retries', 'Worker reservations for another attempt, including pinned retries'),
    count('Calls', 'calls', 'Finished generations, including failed attempts'),
    ['Mean time', meanTime, model => model.calls ? model.mean_ms : null],
    count('Input', 'input_tokens'), count('Output', 'output_tokens'),
    ['Tok/s', model => model.output_rate ? metric(model.output_rate, 1) : 'N/A', model => model.output_rate || null],
    count('Warnings', 'reasoning_warnings', 'Reasoning watchdog warnings only'),
    count('Stops', 'reasoning_stops', 'Reasoning watchdog stops only'),
  );
  const header = byID(pool ? 'pool-columns' : 'model-columns');
  if (header.cells.length !== columns.length) {
    header.replaceChildren(...columns.map(([label, , , hint]) => {
      const cell = node('th', pool ? label : node('button'));
      cell.scope = 'col';
      if (pool && hint) cell.title = hint;
      return cell;
    }));
  }
  const ordered = pool ? models : sortModels(header, models, columns, empty);
  const rows = ordered.map(model => columns.map(([, render]) => render(model)));
  table(pool ? 'pool-members' : 'model-rows', rows, empty);
}

function withFailures(models, failures) {
  const counts = new Map();
  for (const {model} of failures) {
    if (model) counts.set(model, (counts.get(model) || 0) + 1);
  }
  return models.map(model => ({...model, failures: counts.get(model.name) || 0}));
}

function renderPool(pools, failures) {
  const select = byID('pool-select');
  const link = byID('pool-failures');
  link.hidden = true;
  options(select, pools.length ? pools.map(pool => [pool.name, pool.name]) : [['', 'No active pools']]);
  select.disabled = !pools.length;
  byID('pool-view').hidden = !pools.length;
  if (!pools.length) {
    text('pool-strategy', '');
    return;
  }
  const requested = new URLSearchParams(location.hash.split('?')[1]).get('name');
  const pool = pools.find(pool => pool.name === requested) || pools[select.selectedIndex];
  if (requested !== pool.name) window.history.replaceState(null, '', poolHash(pool.name));
  if (select.value !== pool.name) select.value = pool.name;
  select.onchange = () => { location.hash = poolHash(select.value); };
  text('pool-strategy', `Strategy: ${pool.strategy}`);
  text('pool-slots', usedSlots(pool));
  text('pool-queued', number(pool.queued));
  text('pool-full', number(pool.queue_full));
  text('pool-timeouts', number(pool.queue_timeout));
  text('pool-disabled', number(pool.queue_disabled));
  text('pool-inactive', number(pool.pool_inactive));
  const recent = failures.filter(item => item.pool === pool.name);
  link.hidden = !recent.length;
  link.href = failureHash({pool: pool.name});
  link.textContent = `${number(recent.length)} recent failure${recent.length === 1 ? '' : 's'}`;
  const members = withFailures(pool.members || [], recent);
  text('pool-member-count', number(members.length));
  modelTable(members, 'No enabled models', pool);
  renderDistribution('pool-distribution', members);
}

function renderModels(models) {
  const pool = byID('model-pool').value;
  const selected = models.filter(model => (!pool || model.pools.includes(pool)) && matches('model-filter', [model.name, ...model.pools]));
  text('capacity', `${quantity(selected.length)} of ${quantity(models.length)} models`);
  modelTable(selected, models.length ? 'No matching models' : 'No active models');
  renderDistribution('distribution', selected);
}

function renderDistribution(id, selected) {
  const distribution = byID(id);
  distribution.replaceChildren();
  for (const [field, title] of [['calls', 'Generation calls'], ['output_tokens', 'Output tokens']]) {
    const group = node('section');
    group.className = 'details';
    group.append(node('h2', title));
    const total = sum(selected, field);
    for (const model of selected.toSorted((left, right) => right[field] - left[field])) {
      const line = node('div');
      line.className = 'share';
      const bar = node('progress');
      bar.value = model[field];
      bar.max = total || 1;
      bar.setAttribute('aria-label', `${model.name} ${title}`);
      line.append(node('span', model.name), bar, node('b', percent(model[field], total)));
      group.append(line);
    }
    if (!selected.length) group.append(node('p', 'No selected models'));
    distribution.append(group);
  }
}

function graph(canvas, bins, fields, spark = false) {
  const style = getComputedStyle(canvas);
  const spending = fields[0][0] === 'cost';
  const color = name => style.getPropertyValue(name).trim();
  const labels = bins.map(bin => clock.format(bin.time * 1000));
  const datasets = fields.map(([field, label, variable = '--accent']) => {
    const data = bins.map(bin => bin[field] ?? 0);
    return {
      label, data, borderColor: color(variable), backgroundColor: `${color(variable)}20`,
      fill: true, borderWidth: 2, pointRadius: data.length === 1 ? 3 : 0, pointHoverRadius: 4, cubicInterpolationMode: 'monotone',
    };
  });
  const existing = graphs.get(canvas);
  if (existing) {
    existing.data.labels = labels;
    datasets.forEach((dataset, index) => Object.assign(existing.data.datasets[index], dataset));
    existing.update('none');
    return;
  }
  const tick = { color: color('--muted'), font: { family: 'Manrope', size: 11 } };
  const chart = new Chart(canvas, {
    type: 'line', data: { labels, datasets },
    options: {
      animation: false, responsive: true, maintainAspectRatio: false, normalized: true,
      interaction: { mode: 'index', intersect: false },
      scales: {
        x: { display: !spark, grid: {display: false}, ticks: {...tick, maxRotation: 0, maxTicksLimit: 6} },
        y: { display: !spark, beginAtZero: true, suggestedMax: spending ? undefined : 1, border: {display: false}, grid: { color: color('--rule') },
          ticks: { ...tick, precision: spending || measured.has(fields[0][0]) ? undefined : 0, maxTicksLimit: 5,
            callback: value => spending ? costNumber.format(value) : compact.format(value) } },
      },
      plugins: {
        tooltip: {
          enabled: !spark,
          filter: point => !measured.has(fields[point.datasetIndex][0]) || point.parsed.y > 0,
          callbacks: { label: point => `${point.dataset.label}: ${spending ? costNumber.format(point.parsed.y) : number(+point.parsed.y.toFixed(2))}` },
        },
        legend: { display: !spark, position: 'bottom', align: 'start', labels: {
          color: color('--muted'), usePointStyle: true, pointStyle: 'line', boxWidth: 16, font: { family: 'Manrope', size: 12 },
        } },
      },
    },
  });
  graphs.set(canvas, chart);
}

function renderGraphs(container, bins, definitions) {
  for (const [index, [title, unit, fields]] of definitions.entries()) {
    let section = container.children[index];
    if (!section) {
      section = node('section');
      const heading = node('h2', title);
      heading.append(node('small', unit));
      const canvas = node('canvas');
      canvas.setAttribute('role', 'img');
      canvas.setAttribute('aria-label', `${title} per minute`);
      const plot = node('div', canvas);
      plot.className = 'chart';
      section.append(heading, plot, node('small', 'No recent samples'));
      container.append(section);
    }
    section.lastChild.hidden = bins.some(bin => fields.some(([key]) => bin[key] > 0));
    graph(section.querySelector('canvas'), bins, fields);
  }
}

function details(id, entries) {
  byID(id).replaceChildren(...entries.flatMap(([label, value]) => [node('dt', label), node('dd', value)]));
}

function fileCount(ranges) {
  return new Set(ranges.map(file => file.path)).size;
}

function viewButton(label, action) {
  const button = node('button', 'View');
  button.setAttribute('aria-label', `View ${label}`);
  button.onclick = action;
  return button;
}

const documentSize = file => file.live && !file.bytes ? 'Not saved' : bytes(file.bytes);
let filePage = 0, documentView;
export function cacheTables(rows, preview, notice = '') {
  const user = byID('cache-user'), key = byID('cache-key');
  const users = [...new Set(rows.map(row => row.username))].sort();
  options(user, [['', 'All users'], ...users.map(name => [name || '-', name || 'Unassigned'])]);
  const spaces = rows.map(row => {
    const keyName = row.key || `Removed key ${row.namespace?.slice(0, 8) || ''}`;
    const name = `${row.username || 'Unassigned'} / ${keyName}`;
    return { ...row, name, keyName, id: row.namespace || `${row.username}/${row.key}`, items: row.items || [] };
  }).sort((left, right) => left.name.localeCompare(right.name));
  const selected = spaces.filter(row => !user.value || (row.username || '-') === user.value);
  options(key, [['', 'All keys'], ...selected.filter(row => row.id).map(row => [row.id, row.name])]);
  const all = rows.flatMap(row => row.ranges);
  text('cache-size', bytes(sum(all, 'bytes')));
  details('cache-counts', [['Files across keys', number(rows.reduce((count, row) => count + fileCount(row.ranges), 0))],
    ['Ranges', number(all.length)], ['Handoffs', number(all.filter(file => !file.saved).length)],
    ['Saved snapshots', number(all.filter(file => file.saved).length)]]);
  text('namespace-count', `${selected.length} of ${rows.length}`);
  const reset = () => { filePage = 0; cacheTables(rows, preview, notice); };
  const switchView = documents => {
    documentView = documents;
    byID('file-filter').value = '';
    byID('file-rows').closest('.scroll').scrollLeft = 0;
    reset();
  };
  user.onchange = () => { key.value = ''; switchView(undefined); };
  key.onchange = () => switchView(undefined);
  byID('show-documents').onclick = () => switchView(true);
  byID('show-ranges').onclick = () => switchView(false);
  byID('file-limit').onchange = byID('file-filter').oninput = reset;
  table('namespaces', selected.map(row => [row.username || 'Unassigned', row.keyName,
    number(fileCount(row.ranges)), number(row.ranges.length), bytes(sum(row.ranges, 'bytes')), number(row.documents),
    number(row.checkpoints), bytes(row.bytes), viewButton(row.name, () => {
      key.value = row.id;
      switchView(undefined);
      byID('cached-files').scrollIntoView({block: 'start'});
      byID('file-filter').focus({preventScroll: true});
    })]), notice || 'No cached documents');

  const scope = selected.filter(row => !key.value || key.value === row.id);
  const ranges = scope.reduce((count, row) => count + row.ranges.length, 0);
  const documents = scope.reduce((count, row) => count + row.items.length, 0);
  if (!rows.length) documentView = undefined;
  const showDocuments = documentView ?? (ranges === 0 && documents > 0);
  text('document-total', number(documents));
  text('range-total', number(ranges));
  byID('show-documents').setAttribute('aria-pressed', String(showDocuments));
  byID('show-ranges').setAttribute('aria-pressed', String(!showDocuments));
  const search = showDocuments ? 'Search documents' : 'Search file paths';
  byID('file-filter').placeholder = search;
  byID('file-filter').setAttribute('aria-label', search);
  const columns = showDocuments
    ? ['Document', 'Username / key', 'State', 'Disk size', 'Ranges', 'Last accessed', 'Expires', 'Actions']
    : ['Path', 'Username / key', 'Lines', 'Size', 'State', 'Fetched', 'Expires', 'Actions'];
  byID('cache-columns').replaceChildren(...columns.map(title => node('th', title)));
  const timeField = showDocuments ? 'accessed' : 'fetched';
  const files = scope.flatMap(row => (showDocuments ? row.items : row.ranges).map(file => ({ ...file, name: row.name })))
    .filter(file => matches('file-filter', showDocuments ? [file.label, file.state, file.checkpoint ? 'checkpoint' : 'plan'] : [file.path, file.document]))
    .sort((left, right) => Number(!!right.live) - Number(!!left.live) || Date.parse(right[timeField]) - Date.parse(left[timeField]));
  const limit = Number(byID('file-limit').value) || files.length || 1;
  filePage = Math.min(filePage, Math.max(0, Math.ceil(files.length / limit) - 1));
  const start = filePage * limit, end = Math.min(start + limit, files.length);
  const stamp = value => {
    const date = new Date(value);
    const time = node('time', showDocuments ? date.toLocaleString() : date.toLocaleTimeString());
    time.dateTime = value;
    time.title = date.toLocaleString();
    return time;
  };
  const empty = showDocuments ? 'No stored documents' : 'No cached file ranges';
  table('file-rows', files.slice(start, end).map(file => showDocuments ? [
    file.label, file.name, file.checkpoint ? `Checkpoint / ${file.state}` : file.state, documentSize(file), number(file.ranges),
    stamp(file.accessed), file.live ? '-' : stamp(file.expires), file.details ? viewButton(file.label, () => preview(file)) : 'Metadata only',
  ] : [file.path, file.name, `${file.start}-${file.end}`,
    bytes(file.bytes), file.saved ? 'Snapshot' : 'Handoff', stamp(file.fetched), stamp(file.expires),
    file.ref ? viewButton(`${file.path} lines ${file.start}-${file.end}`, () => preview(file)) : 'Metadata only']),
  notice || (byID('file-filter').value ? 'No matching entries' : empty));
  text('file-count', files.length ? `${start + 1}-${end} of ${files.length}` : showDocuments ? '0 documents' : '0 ranges');
  byID('file-prev').disabled = start === 0;
  byID('file-next').disabled = end === files.length;
  byID('file-prev').onclick = () => { filePage--; cacheTables(rows, preview, notice); };
  byID('file-next').onclick = () => { filePage++; cacheTables(rows, preview, notice); };
}

export function cacheDetails(file, summary) {
  if (!file.label) {
    details('document-info', [['Type', file.saved ? 'Snapshot' : 'Handoff'], ['Document', file.document],
      ['Lines', `${file.start}-${file.end}`], ['Text size', bytes(file.bytes)],
      ['Fetched', new Date(file.fetched).toLocaleString()], ['Expires', new Date(file.expires).toLocaleString()]]);
    return;
  }
  details('document-info', [['Type', summary.kind], ['State', file.state], ['API', summary.api || 'N/A'],
    [file.live && file.bytes ? 'Last saved size' : 'Disk size', documentSize(file)], [file.live ? 'Last updated' : 'Last accessed', new Date(file.accessed).toLocaleString()],
    ['Expires', file.live ? '-' : new Date(file.expires).toLocaleString()], ['Planner rounds', number(summary.rounds)],
    ['Planner messages', number(summary.messages)], ['Component messages', number(summary.component_messages)],
    ['Completed components', `${summary.completed} / ${summary.components}`], ['Pending tool calls', number(summary.pending)],
    ['Document lookups', number(summary.lookups)], ['Current file ranges', number(file.ranges)]]);
}

const costNumber = new Intl.NumberFormat([], {maximumSignificantDigits: 5});
const costLabels = {input: 'Input', cached_input: 'Cached input', cache_write: 'Cache writes', cache_write_5m: 'Cache writes (5m)', cache_write_1h: 'Cache writes (1h)', cache_write_12h: 'Cache writes (12h)', output: 'Output'};

function renderCosts(report, history, home) {
  if (home) byID('cost-summary').hidden = !report;
  else byID('cost-report').hidden = !report;
  if (!report) return;

  const {currency, estimated, monthly_budget: budget, models, unpriced_tokens: unpriced, missing_usage: missing} = report;
  const normal = new Intl.NumberFormat([], {style: 'currency', currency, minimumFractionDigits: 2, maximumFractionDigits: 2});
  const small = new Intl.NumberFormat([], {style: 'currency', currency, maximumSignificantDigits: 4});
  const money = value => value > 0 && value < 0.01 ? small.format(value) : normal.format(value);
  const amount = row => {
    if (row.tokens && row.tokens === row.unpriced_tokens) return 'Unpriced';
    if (!row.tokens && row.missing_usage) return 'Unavailable';
    return money(row.estimated);
  };
  const since = new Date(report.since * 1000);
  const bins = [];
  for (const {time, cost} of history) {
    const inPeriod = time + 60 > report.since;
    if (home || inPeriod) bins.push({time, cost: inPeriod ? cost ?? 0 : 0});
  }
  const over = budget > 0 && estimated > budget;
  const tracked = since.toLocaleString([], {month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', timeZone: 'UTC'}) + ' UTC';
  graph(byID(home ? 'cost-trend' : 'cost-chart'), bins, [['cost', currency, over ? '--danger' : '--accent']], home);
  if (home) {
    text('cost-total', amount(report));
    byID('cost-total').classList.toggle('over-budget', over);
    byID('cost-partial').hidden = !unpriced && !missing;
    details('cost-overview', [['Since', tracked], budget ? ['Monthly budget', money(budget)] : ['Priced tokens', number(report.tokens - unpriced)]]);
    return;
  }

  text('cost-since', `Tracked since ${tracked}`);
  text('cost-currency', currency);
  text('cost-spent', amount(report));
  text('cost-window', `Last ${number(bins.length)} min`);
  text('cost-budget', budget ? `of ${money(budget)} monthly budget` : 'No monthly budget');
  const meter = byID('cost-meter');
  meter.hidden = !budget;
  meter.max = budget || 1;
  meter.value = estimated;
  meter.setAttribute('aria-valuetext', `${money(estimated)} of ${money(budget)}`);
  byID('cost-report').classList.toggle('over-budget', over);
  const coverage = [['Priced tokens', number(report.tokens - unpriced)], ['Unpriced tokens', number(unpriced)],
    ['Calls without usage', `${number(missing)} of ${number(report.calls)}`]];
  if (budget) coverage.unshift([over ? 'Over budget' : 'Budget used', over ? money(estimated - budget) : percent(estimated, budget)]);
  details('cost-coverage', coverage);

  const byModel = byID('cost-models').getAttribute('aria-pressed') === 'true';
  const columns = ['Model', ...(byModel ? ['Calls', 'No usage'] : ['Line item']), 'Tokens', 'Unpriced tokens', 'Share', 'Estimate'];
  byID('cost-columns').replaceChildren(...columns.map(title => node('th', title)));
  const entries = byModel ? models : models.flatMap(model => (model.lines || []).map(line => ({...line, name: model.name})))
    .sort((left, right) => right.estimated - left.estimated || left.name.localeCompare(right.name));
  const rows = [];
  for (const entry of entries) {
    const item = costLabels[entry.item];
    if (!matches('cost-filter', [entry.name, item])) continue;
    const share = node('span');
    if (estimated && entry.tokens > entry.unpriced_tokens) {
      const bar = node('progress');
      bar.max = estimated;
      bar.value = entry.estimated;
      bar.setAttribute('aria-hidden', 'true');
      share.append(bar, percent(entry.estimated, estimated));
    } else share.append('N/A');
    rows.push([entry.name, ...(byModel ? [number(entry.calls), number(entry.missing_usage)] : [item]),
      number(entry.tokens), number(entry.unpriced_tokens), share, amount(entry)]);
  }
  text('cost-count', `${number(rows.length)} of ${number(entries.length)}`);
  table('cost-rows', rows, entries.length ? 'No matching costs' : 'No reported usage');
}

let lastPage;
export function resetGraphs() {
  for (const chart of graphs.values()) chart.destroy();
  graphs.clear();
}

export function dashboard(status, page, controlling) {
  if (page !== lastPage) resetGraphs();
  lastPage = page;
  const { completed, failed, canceled, active, server_state: state, uptime_seconds: up, cache } = status;
  const models = status.models || [], pools = status.pools || [], bins = status.history || [];
  const failures = status.recent_failures || [];
  failureNotice(failures, page);
  const used = sum(models, 'active'), queued = sum(pools, 'queued');
  const unlimited = models.some(model => model.available === 'unlimited');
  const available = unlimited ? 'unlimited' : sum(models, 'available');
  const capacity = unlimited ? 0 : used + available;
  const uptime = `${Math.floor(up / 3600)}h ${Math.floor(up / 60) % 60}m ${up % 60}s`;
  byID('load').hidden = unlimited;
  byID('load').value = capacity ? used / capacity * 100 : 0;
  text('load-value', unlimited ? 'Unlimited' : capacity ? `${Math.round(used / capacity * 100)}%` : 'N/A');
  options(byID('model-pool'), [['', 'All pools'], ...pools.map(pool => [pool.name, pool.name])]);
  if (page === 'overview') {
    const media = Object.entries(status.media || {});
    const summary = byID('media-summary');
    summary.hidden = !media.length;
    summary.replaceChildren(...media.map(([name, stats]) => {
      const row = document.createElement('p');
      const cost = stats.usd_per_unit == null ? 'price unknown' : `est. $${(stats.quantity * stats.usd_per_unit).toFixed(4)}`;
      row.textContent = `${name} · ${stats.operation} · ${stats.remote ? 'hosted' : 'local'} · ${stats.active}/${stats.capacity} active · ${stats.calls} admitted · ${stats.failed} failed · ${stats.quantity.toFixed(2)} ${stats.unit} · ${cost}`;
      return row;
    }));
    const total = completed + failed + canceled;
    text('uptime', state === 'running' ? `Up ${uptime}` : '');
    text('requests', number(total));
    text('success', percent(completed, total));
    text('recent', number(bins.at(-1)?.requests || 0));
    for (const key of ['completed', 'failed', 'canceled', 'active']) text(key, number(status[key]));
    text('queued', number(queued));
    text('slots', usedSlots({active: used, available}));
    if (!byID('live-summary').hidden) summarizeProgress(status.progress || []);
    text('latency', completed ? duration(status.mean_ms) : 'N/A');
    text('percentile', completed ? duration(status.p95_ms) : 'N/A');
    text('first', status.first_output_ms ? duration(status.first_output_ms) : 'N/A');
    text('rate', rate(status.output_rate));
    text('tokens-in', number(status.input_tokens));
    text('tokens-out', number(status.output_tokens));
    text('calls', number(sum(models, 'calls')));
    text('warnings', number(sum(models, 'reasoning_warnings')));
    text('stops', number(sum(models, 'reasoning_stops')));
    for (const [field] of [...outcomes, ...blocked]) text(field, number(status[field] ?? 0));
    text('traffic-window', bins.length ? `Last ${number(bins.length)} min` : '');
    graph(byID('latency-trend'), bins, [['mean_ms', 'Mean']], true);
    graph(byID('rate-trend'), bins, [['output_rate', 'Output rate', '--secondary']], true);
    graph(byID('calls-trend'), bins, [['calls', 'Calls', '--failed']], true);
    renderCosts(status.costs, bins, true);
    renderPoolSummary(pools);
    byID('no-models').hidden = !!models.length;
    byID('model-means').replaceChildren(...models.map(model => {
      const row = node('div', node('dt', model.name));
      row.append(node('dd', meanTime(model)));
      return row;
    }));
    renderGraphs(byID('home-charts'), bins, series.slice(0, 2));
  } else if (page === 'live-requests') {
    renderProgress(status.progress || []);
  } else if (page === 'failures') {
    renderFailures(failures);
  } else if (page === 'models') {
    renderModels(withFailures(models, failures));
  } else if (page === 'pools') {
    renderPool(pools, failures);
  } else if (page === 'cache') {
    const hits = status.reads_cached || 0, misses = status.reads_missed || 0;
    text('cache-mode', cache?.quota ? (cache.persistent ? 'Persistent' : 'Temporary') : (state === 'running' ? 'Planner disabled' : 'Not open'));
    text('cache-used', bytes(cache?.bytes || 0));
    byID('cache-meter').max = cache?.quota || 1;
    byID('cache-meter').value = cache?.bytes || 0;
    details('cache-storage', [['Quota', bytes(cache?.quota || 0)], ['Utilization', percent(cache?.bytes, cache?.quota)],
      ['Available', bytes(Math.max(0, (cache?.quota || 0) - (cache?.bytes || 0)))], ['Documents', number(cache?.documents || 0)]]);
    text('cache-ratio', percent(hits, hits + misses));
    graph(byID('cache-trend'), bins, [['reads_cached', 'Hits'], ['reads_missed', 'Misses', '--secondary']], true);
    details('cache-lookups', [['Hits', number(hits)], ['Misses', number(misses)],
      ['Native conversions', number(status.reads_native || 0)], ['Merged reads', number(status.reads_merged || 0)]]);
  } else if (page === 'costs') {
    const ops = status.operations;
    text('cost-notice', ops ? (ops.unavailable ? 'Operations ledger unavailable; check diagnostics' :
      `UTC month: ${number(ops.month.calls)} attempts, ${ops.month.estimated.toFixed(6)} ${ops.currency} estimated, ${ops.month.held.toFixed(6)} held, ${ops.alerts?.length || 0} budget alerts`) :
      status.costs ? '' : state === 'running' ? 'Cost tracking is disabled' : 'Gateway is not running');
    if (!status.costs) text('cost-since', '');
    renderCosts(status.costs, bins, false);
  } else if (page === 'telemetry') {
    const select = byID('time-window');
    const ranges = [5, 15, 30, 60].filter(minutes => minutes < bins.length).map(minutes => [String(minutes), `Last ${minutes} min`]);
    options(select, [['', bins.length ? `Last ${bins.length} min` : 'No history'], ...ranges]);
    select.options[0].text = bins.length ? `Last ${bins.length} min` : 'No history';
    renderGraphs(byID('charts'), bins.slice(-Number(select.value)), series);
  } else if (page === 'administration') {
    const messages = {running: 'Running', starting: 'Starting...', stopping: 'Stopping...', stopped: 'Stopped', restarting: 'Restarting...', failed: 'Unavailable. Check the serve terminal for details.'};
    text('server-state', messages[state] || 'Unavailable');
    byID('server-state').dataset.state = state;
    byID('start-server').disabled = controlling || !['stopped', 'failed'].includes(state);
    byID('restart-server').disabled = byID('stop-server').disabled = controlling || state !== 'running';
    const runtimes = Object.entries(status.local_runtimes || {});
    byID('local-runtime').hidden = state !== 'running' || !runtimes.length;
    if (runtimes.length) options(byID('runtime-name'), runtimes.map(([name, kind]) => [name, `${name} (${kind})`]));
    const statements = Object.values(status.provider_accounts || {}).map(a => a.imported_statement).filter(Boolean);
    byID('provider-statements').hidden = !statements.length;
    details('statement-details', statements.map(s => {
      const amounts = [];
      if (s.billed_micros != null) amounts.push(`${s.billed_micros / 1e6} ${s.currency} billed`);
      if (s.limit != null) amounts.push(`${s.remaining} of ${s.limit} ${s.unit} remaining`);
      return [s.account, `${amounts.join(', ')} as of ${new Date(s.as_of).toLocaleString()}`];
    }));
    details('server-details', [['Listener', status.listen], ['Profile', status.profile], ['Uptime', state === 'running' ? uptime : 'N/A'],
      ['Requests in flight', number(active)], ['Queued', number(queued)], ['Authentication', status.keyed ? 'API key' : 'Off']]);
    details('storage-details', cache?.quota ? [['Mode', cache.persistent ? 'Persistent' : 'Temporary'], ['Encryption', 'AES-256-GCM'],
      ['Documents', number(cache.documents)], ['Used', bytes(cache.bytes)], ['Quota', bytes(cache.quota)], ['Utilization', percent(cache.bytes, cache.quota)]]
      : [['Mode', state === 'running' ? 'Planner disabled' : 'Not open']]);
  }
}
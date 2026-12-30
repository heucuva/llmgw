export function workflowView({ api, byID, show, text, element }) {
  const form = byID('workflow-form');
  const fields = byID('workflow-fields');
  const name = byID('workflow-name');
  const team = byID('workflow-team');
  const runs = byID('workflow-runs');
  const steps = byID('workflow-steps');
  const post = async (path, body) => (await api(`workflows/${path}`, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
  })).json();
  const time = value => new Date(value).toLocaleString();
  const report = error => text('workflow-error', error.message);
  let persistent = false;
  let busy = false;
  let selected;
  let approval;
  let expiry;

  function clear() {
    clearTimeout(expiry);
    approval = selected = undefined;
    show('workflow-approve', false);
    show('workflow-resume', false);
    text('workflow-title', 'Backends');
    show('workflow-inventory', true);
    text('workflow-meta', '');
    text('workflow-error', '');
    steps.replaceChildren();
    runs.value = '';
  }

  function options() {
    const review = name.value === 'repository-review';
    show('review-options', review);
    show('workflow-args-field', !review);
  }

  function setBusy(value, running = false) {
    fields.disabled = runs.disabled = byID('workflow-reload').disabled = busy = value;
    show('workflow-cancel', running);
    byID('workflow-cancel').disabled = false;
  }

  function renderSteps(items, preview) {
    show('workflow-inventory', false);
    steps.replaceChildren();
    for (const [index, step] of (items || []).entries()) {
      const detail = element('details');
      detail.open = preview || !!step.error || index === items.length - 1;
      const label = step.reused ? 'reused' : preview ? step.execution : `${step.duration_ms} ms`;
      const summary = element('summary', `${index + 1}. ${step.name}`);
      summary.append(element('small', [step.type, step.role, label].filter(Boolean).join(' / ')));
      detail.append(summary);
      if (preview) {
        const facts = [];
        if (step.depends_on) facts.push(`After: ${step.depends_on.join(', ')}`);
        if (step.for_each) facts.push(`For each: ${step.for_each}`);
        if (step.timeout) facts.push(`Timeout: ${step.timeout}`);
        if (step.source) facts.push(`Source: ${step.source}`, `Rollback: ${step.rollback_on_failure !== false ? 'yes' : 'no'}`);
        for (const target of step.targets || []) {
          const command = target.command && JSON.stringify([target.command, ...(target.args || [])]);
          facts.push([target.name, target.model || command, target.remote && 'remote', target.timeout,
            target.max_retries && `${target.max_retries} retries`, target.problem].filter(Boolean).join(' / '));
        }
        if (facts.length) detail.append(element('p', facts.join('\n'), 'muted'));
        detail.append(element('pre', step.run || step.prompt || `Verify: ${step.verify}`));
      } else {
        if (step.inputs?.length) detail.append(element('pre', step.inputs.join('\n'), 'muted'));
        for (const call of step.calls || []) {
          const usage = call.input_tokens == null ? 'usage unknown' : `${call.input_tokens} in / ${call.output_tokens} out`;
          const cost = call.cost == null ? 'cost unknown' : `est. ${call.cost}`;
          detail.append(element('p', [call.backend, call.model, `${call.duration_ms} ms`, usage, cost].filter(Boolean).join(' / '), 'muted'));
          if (call.error) detail.append(element('p', call.error, 'error'));
        }
        if (step.error) detail.append(element('p', step.error, 'error'));
        if (step.output) detail.append(element('pre', step.output));
      }
      steps.append(detail);
    }
  }

  function display(run) {
    selected = run;
    text('workflow-title', `${run.name} / ${run.state}`);
    text('workflow-meta', `${time(run.started)} / ${run.id}${run.parent ? ` / from ${run.parent}` : ''}`);
    renderSteps(run.steps, false);
    show('workflow-resume', run.persistent && run.state !== 'completed');
  }

  async function history() {
    show('workflow-history', persistent);
    if (!persistent) return;
    const list = await (await api('workflows/runs')).json();
    runs.replaceChildren(new Option(list.length ? 'Select a run' : 'No saved runs', ''),
      ...list.map(run => new Option(`${time(run.started)} / ${run.name} / ${run.state}`, run.id)));
    if (selected && list.some(run => run.id === selected.id)) runs.value = selected.id;
  }

  function request() {
    const args = Object.create(null);
    if (name.value === 'repository-review') {
      args.base = byID('review-base').value || 'HEAD';
      args.scope = byID('review-scope').value;
      args.apply = String(byID('review-apply').checked);
    } else {
      for (const line of byID('workflow-args').value.split('\n')) {
        if (!line.trim()) continue;
        const split = line.indexOf('=');
        const key = line.slice(0, split).trim();
        if (split < 1 || !key || key in args) throw new Error('Expected one distinct name=value per line.');
        args[key] = line.slice(split + 1);
      }
    }
    return { name: name.value, team: team.value, args };
  }

  async function preview(resume) {
    clear();
    setBusy(true);
    try {
      const response = await post('preview', resume ? { resume } : request());
      const { plan, expires } = response;
      text('workflow-title', `${plan.name} / ${resume ? 'Resume' : 'Preview'}`);
      text('workflow-meta', [resume, plan.team, `Expires ${time(expires)}`].filter(Boolean).join(' / '));
      renderSteps(plan.steps, true);
      if (!persistent && plan.steps.some(step => step.type === 'store')) throw new Error('Store requires an unlocked listener vault.');
      approval = response.approval;
      show('workflow-approve', true);
      expiry = setTimeout(() => {
        approval = undefined;
        show('workflow-approve', false);
        text('workflow-error', 'Preview expired.');
      }, Math.max(0, Date.parse(expires) - Date.now()));
    } catch (error) { report(error); }
    finally { setBusy(false); }
  }

  form.oninput = () => { clear(); options(); };
  form.onsubmit = event => { event.preventDefault(); preview(); };
  byID('workflow-approve').onclick = async () => {
    if (!approval || busy) return;
    const token = approval;
    clear();
    setBusy(true, true);
    show('workflow-inventory', false);
    text('workflow-title', 'Running');
    try {
      const result = await post('run', { approval: token });
      display(result.run);
      if (result.error) text('workflow-error', result.error);
      await history();
    } catch (error) { text('workflow-title', 'Run unavailable'); report(error); }
    finally { setBusy(false); }
  };
  byID('workflow-cancel').onclick = async () => {
    byID('workflow-cancel').disabled = true;
    try { await api('workflows/cancel', { method: 'POST' }); }
    catch (error) { byID('workflow-cancel').disabled = false; report(error); }
  };
  byID('workflow-resume').onclick = () => preview(selected.id);
  byID('workflow-reload').onclick = () => history().catch(report);
  runs.onchange = async () => {
    const id = runs.value;
    clear();
    if (!id) return;
    runs.value = id;
    setBusy(true);
    try { display(await (await api(`workflows/runs/${encodeURIComponent(id)}`)).json()); }
    catch (error) { report(error); }
    finally { setBusy(false); }
  };

  async function load() {
    if (busy) return;
    setBusy(true);
    try {
      const config = await (await api('workflows')).json();
      persistent = config.persistent;
      text('workflow-dir', config.directory);
      text('workflow-storage', persistent ? 'Encrypted history' : 'Memory only');
      const previous = name.value;
      name.replaceChildren(...config.names.map(value => new Option(value, value)));
      if (config.names.includes(previous)) name.value = previous;
      const teams = Object.keys(config.teams || {});
      show('workflow-team-field', teams.length > 0);
      const activeTeam = team.value || config.team;
      team.replaceChildren(new Option('Automatic', ''), ...teams.map(value => new Option(value, value)));
      if (teams.includes(activeTeam)) team.value = activeTeam;
      const { roles, backends, ecosystem, ecosystems } = config;
      byID('workflow-backends').replaceChildren(...(backends || []).map(backend => {
        const row = element('tr');
        row.append(element('td', backend.name), element('td', backend.model || backend.command, 'mono'),
          element('td', backend.problem || (backend.remote ? 'Remote' : 'Configured'), backend.problem ? 'error' : ''));
        return row;
      }));
      byID('workflow-config').querySelector('pre').textContent = JSON.stringify({ roles, backends, ecosystem, ecosystems }, null, 2);
      options();
      await history();
    } catch (error) { report(error); }
    finally { setBusy(false); }
  }
  return { load };
}
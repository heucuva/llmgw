const utf8 = new TextEncoder();
const encode = bytes => btoa(Array.from(bytes, n => String.fromCharCode(n)).join(''));
const decode = text => Uint8Array.from(atob(text), c => c.charCodeAt(0));

async function draftCipher(passphrase, identity, value, envelope) {
  if (!passphrase) throw new Error('Enter the separate draft passphrase.');
  const salt = envelope ? decode(envelope.salt) : crypto.getRandomValues(new Uint8Array(16));
  const iv = envelope ? decode(envelope.iv) : crypto.getRandomValues(new Uint8Array(12));
  const secret = await crypto.subtle.importKey('raw', utf8.encode(passphrase), 'PBKDF2', false, ['deriveKey']);
  const key = await crypto.subtle.deriveKey({name:'PBKDF2', salt, iterations:600000, hash:'SHA-256'},
    secret, {name:'AES-GCM', length:256}, false, ['encrypt','decrypt']);
  const params = {name:'AES-GCM', iv, additionalData:utf8.encode(identity)};
  if (envelope) {
    const bytes = await crypto.subtle.decrypt(params, key, decode(envelope.data));
    return new TextDecoder().decode(bytes);
  }
  const bytes = await crypto.subtle.encrypt(params, key, utf8.encode(value));
  return JSON.stringify({salt:encode(salt), iv:encode(iv), data:encode(new Uint8Array(bytes))});
}

function element(tag, text) {
  const node = document.createElement(tag);
  if (text !== undefined) node.textContent = text;
  return node;
}

function chart(parent, values) {
  const rows = Object.entries(values).slice(0, 32);
  if (!rows.length || rows.some(([,n]) => !Number.isFinite(n) || n < 0)) return;
  const max = Math.max(1, ...rows.map(([,n]) => n));
  for (const [name, value] of rows) {
    const row = element('div', `${name.slice(0,64)}: ${value} `);
    const meter = element('meter');
    meter.max = max;
    meter.value = value;
    row.append(meter);
    parent.append(row);
  }
}

export function dailyPanel({byId, request, run, status, prompt, controls, canLeave, select, loadList, current, ticket, clearDraft}) {
  const panel = byId('daily-panel'), actions = byId('daily-actions'), details = byId('daily-details');
  const widget = byId('widget-panel'), view = byId('widget-view'), pass = byId('draft-pass');
  let caps, effort = '', file, watch, heartbeat, epoch = 0;
  const supports = name => caps?.methods.includes(name);
  const call = async (name, data = {}) => (await request(`daily/${name}`, 'POST', data)).data;
  const selected = () => ({session:current().id, revision:current().tag.slice(1,-1)});
  const key = () => `llmgw.live.${caps.owner}`;
  const say = text => { byId('daily-status').textContent = text; };
  function show(data) {
    byId('daily-result').textContent = JSON.stringify(data, null, 2);
    details.replaceChildren();
  }
  function closeWidget() {
    clearInterval(heartbeat);
    view.replaceChildren();
    widget.close();
  }
  function leave() {
    epoch++;
    clearTimeout(watch);
    closeWidget();
    file = null;
    effort = pass.value = '';
    actions.replaceChildren();
    byId('daily-summary').replaceChildren();
    show('');
    say('');
    panel.close();
  }
  function reset() {
    if (caps) sessionStorage.removeItem(key());
    caps = null;
    leave();
  }
  function handle(action) {
    return async () => {
      const before = epoch;
      try { await action(); }
      catch (error) {
        if (before === epoch) {
          if (panel.open) say(error.message);
          else status(error.message, true);
        }
      }
    };
  }
  function button(parent, title, action) {
    const b = element('button',title);
    b.onclick = handle(async () => {
      b.disabled = true;
      try { await action(); } finally { b.disabled = false; }
    });
    parent.append(b);
    return b;
  }
  async function openSession(id) {
    select(await request(`sessions/${id}`));
    await loadList();
  }
  async function resume(session, turn) {
    clearTimeout(watch);
    const version = epoch;
    const state = await call('sessions.resume',{session,turn});
    if (version !== epoch || current()?.id !== session) return;
    if (state.active === turn) {
      status(`Live ${turn}${state.gap ? ' (earlier text omitted)' : ''}: ${state.provisional || 'Waiting for text...'}`);
      watch = setTimeout(handle(() => resume(session,turn)), 850);
      return;
    }
    const loaded = await request(`sessions/${session}`);
    if (version !== epoch) return;
    select(loaded);
    const saved = current().turns?.some(t => t.id === turn);
    status(saved ? 'Reply committed.' : `Turn ${turn} is not active or committed. Check activity before sending again.`, !saved);
    if (sessionStorage.getItem(key()) === JSON.stringify({session,turn})) sessionStorage.removeItem(key());
    await loadList();
  }
  async function start() {
    caps = await call('capabilities');
    const pending = sessionStorage.getItem(key());
    if (!supports('sessions.resume') || !pending) return;
    const {session,turn} = JSON.parse(pending);
    await openSession(session);
    await resume(session,turn);
  }
  async function send(input) {
    const extra = file;
    file = null;
    const data = await call('sessions.send',{...selected(),turn:input.id,user:input.user,
      draft_revision:input.draft_revision,effort,...extra});
    return {data,tag:`"${data.revision}"`};
  }
  async function submit(text, mode, after) {
    if (!text.trim()) throw new Error('Enter a message first.');
    const turn = crypto.randomUUID();
    const scope = selected();
    if (mode === 'live') {
      const extra = file;
      file = null;
      sessionStorage.setItem(key(), JSON.stringify({session:scope.session,turn}));
      await call('sessions.send',{...scope,turn,user:text,resume:true,effort,...extra});
      prompt.value = '';
      await resume(scope.session,turn);
    } else if (mode === 'side') {
      if (file) throw new Error('Remove the pending attachment before branching.');
      const branch = await call('sessions.fork',{...scope,title:'Side question'});
      await openSession(branch.id);
      prompt.value = text;
      await send({id:turn,user:text});
      prompt.value = '';
      await openSession(branch.id);
    } else {
      if (file || effort) throw new Error('Clear attachment and reasoning choices before steering.');
      const receipt = await call('sessions.steer',{...scope,turn,after,user:text,mode});
      prompt.value = '';
      status(`Follow-up: ${JSON.stringify(receipt)}`);
    }
  }
  function command(text) {
    const match = /^\/(help|dashboard|usage|activity|notifications|approvals|files|agents|side|live|resume|stop|steer|queue|stop_and_send|fork)(?:\s+([\s\S]*))?$/.exec(text);
    if (!match) return false;
    const [,name,arg = ''] = match;
    const [after,...body] = arg.split(' ');
    if (name === 'help') {
      status('/dashboard /usage /activity /notifications /approvals /files /agents /side TEXT /live TEXT /resume ID /stop ID /steer ID TEXT /queue ID TEXT /stop_and_send ID TEXT /fork ID TEXT');
      prompt.value = '';
      controls();
    } else if (['side','live','resume','stop','steer','queue','stop_and_send','fork'].includes(name)) {
      run(async () => {
        if (name === 'resume' || name === 'stop') {
          if (!after) throw new Error('Supply the turn ID shown in Activity.');
          if (name === 'stop') await call('sessions.stop',{...selected(),turn:after});
          else await resume(current().id,after);
          prompt.value = '';
        } else await submit(['side','live'].includes(name) ? arg : body.join(' '),name,after);
      });
    } else {
      prompt.value = '';
      controls();
      handle(() => dashboard(name))();
    }
    return true;
  }
  async function agents() {
    const rows = await call('agents.list');
    show(rows);
    for (const [agent, info] of Object.entries(rows)) {
      for (const project of ['', ...(info.projects || [])]) {
        button(details, `New: ${agent} ${project}`, async () => {
          if (!canLeave()) return;
          const branch = await call('sessions.create',{agent,agent_revision:info.revision,project});
          await openSession(branch.id);
          controls();
        });
      }
    }
  }
  async function files() {
    const rows = await call('attachments.list');
    show(rows);
    for (const row of rows || []) {
      button(details, `Preview ${row.name}`, async () => {
        const item = await call('attachments.get',{attachment:row.id});
        show(item);
        if (!caps.route_files) return;
        button(details,'Allow this file in the next routed message', () => {
          file = {attachment:item.id,file_revision:item.revision,allow_file:true};
          panel.close();
          status(`${item.name} will accompany your next message, including on a hosted route.`);
        });
      });
    }
  }
  async function approvals() {
    const rows = await call('approvals.list');
    show(rows);
    for (const row of rows || []) {
      for (const decision of ['approve','deny']) {
        button(details,`${decision} ${row.id}`,async () => {
          if (confirm(`${decision} this request?\n${JSON.stringify(row)}`)) {
            show(await call('approvals.decide',{approval:row.id,decision}));
          }
        });
      }
    }
  }
  async function dashboard(section) {
    if (!caps) caps = await call('capabilities');
    const session = current()?.id;
    actions.replaceChildren();
    const summary = byId('daily-summary');
    summary.replaceChildren();
    show(null);
    byId('daily-result').textContent = '';
    byId('daily-offline').hidden = !session || !caps.policy.offline_drafts;
    say(session ? current().title || session : 'Select a conversation or start one with an agent.');
    panel.showModal();
    const entries = {
      agents:['agents.list', agents], approvals:['approvals.list',approvals],
      notifications:['notifications.list'], jobs:['jobs.list'], channels:['channels.list'],
    };
    if (session) {
      Object.assign(entries,{activity:['sessions.activity'],usage:['usage.session'],files:['attachments.list',files],shares:['sessions.shares']});
      const activity = await call('sessions.activity',{session});
      if (current()?.id !== session || !panel.open) return;
      summary.append(element('p', `${activity.turns} turns / ${activity.pending} waiting / ${activity.measured_turns} with token counts`));
      chart(summary, {'Input tokens':activity.input_tokens,'Output tokens':activity.output_tokens});
      if (activity.thread) summary.append(element('p',`Thread: ${JSON.stringify(activity.thread)}`));
      if (activity.active) {
        const turn = activity.active;
        summary.append(element('p', `Active: ${turn}`));
        if (supports('sessions.stop')) button(actions,'Stop turn',async () => {
          await call('sessions.stop',{session,turn});
          say('Cancellation requested.');
        });
        if (supports('sessions.resume')) button(actions,'Resume',async () => {
          panel.close();
          await resume(session,turn);
        });
        if (supports('sessions.steer')) {
          for (const mode of ['steer','queue','stop_and_send','fork']) {
            button(actions,mode.replaceAll('_',' '),() => {
              panel.close();
              prompt.value = `/${mode} ${turn} ${prompt.value}`;
              controls();
              prompt.focus();
            });
          }
        }
      }
      if (supports('sessions.send')) {
        const label = element('label','Reasoning ');
        const level = element('select');
        for (const value of ['','low','medium','high']) level.add(new Option(value || 'Default', value));
        level.value = effort;
        level.onchange = () => { effort = level.value; };
        label.append(level);
        summary.append(label);
        for (const [mode,name] of [['side','Ask on a branch'],['live','Send resumable']]) {
          if (mode === 'live' && !supports('sessions.resume')) continue;
          button(actions,name,() => {
            if (!prompt.value.trim()) throw new Error('Enter your question in the message box first.');
            panel.close();
            run(() => submit(prompt.value,mode));
          });
        }
      }
      if (file) button(actions,'Remove attachment',() => { file = null; say('Attachment removed.'); });
      if (supports('sessions.share')) {
        for (const mode of ['share','unshare']) button(actions,mode,async () => {
          const recipient = window.prompt('Recipient username');
          if (!recipient) return;
          const approval = mode === 'share' ? window.prompt('Existing approval ID (blank to request review)') : '';
          if (approval !== null) show(await call('sessions.'+mode,{...selected(),recipient,approval}));
        });
      }
    }
    if (supports('sessions.shared')) button(actions,'Open snapshot',async () => {
      const approval = window.prompt('Received snapshot grant ID');
      if (approval) show(await call('sessions.shared',{approval}));
    });
    for (const [title,[method,action]] of Object.entries(entries)) {
      if (!supports(method)) continue;
      const open = action || (async () => show(await call(method,{session})));
      button(actions,title,open);
      if (title === section) await open();
    }
  }
  function rich(article, value) {
    if (typeof value !== 'string' || value.length > 65536) return;
    for (const [,kind,text] of Array.from(value.matchAll(/```(diff|chart|diagram|widget|widget-js)\r?\n([\s\S]*?)```/g)).slice(0,6)) {
      const box = element('details');
      box.append(element('summary',`View ${kind}`));
      if (kind === 'widget-js') {
        if (!caps?.policy.interactive_widgets || text.length > 8192) continue;
        button(box,'Launch isolated widget',async () => {
          if (!confirm('Run this untrusted code in a network-disabled worker?\n'+text)) return;
          await call('capabilities');
          closeWidget();
          const frame = element('iframe');
          frame.sandbox = 'allow-scripts';
          frame.title = 'Widget canvas';
          frame.src = '/widget-host';
          frame.onload = () => {
            frame.onload = closeWidget;
            frame.contentWindow.postMessage(text,'*');
          };
          view.append(frame);
          widget.showModal();
          heartbeat = setInterval(handle(async () => {
            try { await call('capabilities'); }
            catch (error) { closeWidget(); throw error; }
          }),2000);
        });
      } else if (kind === 'diff' || kind === 'diagram') {
        for (const line of text.split('\n').slice(0,128)) {
          const row = element('div',kind === 'diagram' ? line.replaceAll('->',' \u2192 ') : line);
          if (kind === 'diff') row.className = line.startsWith('+') ? 'addition' : line.startsWith('-') ? 'deletion' : '';
          box.append(row);
        }
      } else {
        try {
          const data = JSON.parse(text);
          if (kind === 'widget') box.append(element('strong',String(data.title || '').slice(0,128)));
          chart(box,kind === 'chart' ? data : data.values);
        } catch (error) { box.append(element('p',`Invalid ${kind}: ${error.message}`)); }
      }
      article.append(box);
    }
  }
  byId('daily').onclick = handle(() => dashboard());
  byId('daily-close').onclick = () => panel.close();
  panel.onclose = () => { pass.value = ''; };
  byId('widget-close').onclick = closeWidget;
  widget.oncancel = closeWidget;
  for (const action of ['save','open','clear']) {
    byId('local-'+action).onclick = handle(async () => {
      const session = current()?.id;
      if (!caps?.policy.offline_drafts || !session) return;
      const identity = `llmgw.draft.v1.${caps.owner}.${session}`;
      const version = epoch, secret = pass.value;
      pass.value = '';
      if (action === 'clear') {
        localStorage.removeItem(identity);
        say('Browser draft removed.');
        return;
      }
      const stored = localStorage.getItem(identity);
      if (action === 'open' && !stored) throw new Error('No encrypted draft on this device.');
      if (action === 'save' && (!prompt.value || prompt.value.length > 65536)) throw new Error('Enter a draft of 1 to 65,536 characters.');
      const result = await draftCipher(secret,identity,prompt.value,action === 'open' ? JSON.parse(stored) : null);
      if (epoch !== version || !panel.open) return;
      if (action === 'save') {
        if (stored !== localStorage.getItem(identity)) throw new Error('Browser draft changed.');
        localStorage.setItem(identity,result);
        say('Encrypted on this browser.');
      } else if (canLeave()) {
        prompt.value = result;
        clearDraft();
        controls();
        panel.close();
        prompt.focus();
      }
    });
  }
  return {reset,leave,start,command,rich,send,custom:() => Boolean(effort || file)};
}

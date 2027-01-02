const byId = id => document.getElementById(id);
const value = id => byId(id).value;
const text = (id, message) => { byId(id).textContent = message; };
const bytes = data => Uint8Array.from(atob(data), char => char.charCodeAt(0));
function encode(data) {
  const parts = [];
  for (let pos = 0; pos < data.length; pos += 16384) parts.push(String.fromCharCode(...data.subarray(pos, pos + 16384)));
  return btoa(parts.join(''));
}

function wave(chunks, length) {
  const buffer = new ArrayBuffer(44 + length * 2);
  const view = new DataView(buffer);
  const raw = new Uint8Array(buffer);
  raw.set(new TextEncoder().encode('RIFF    WAVEfmt '));
  raw.set(new TextEncoder().encode('data'), 36);
  for (const [offset, n] of [[4, buffer.byteLength - 8], [16, 16], [20, 65537], [24, 24000], [28, 48000], [32, 1048578], [40, length * 2]]) {
    view.setUint32(offset, n, true);
  }
  const pcm = new Int16Array(buffer, 44);
  let start = 0;
  for (const chunk of chunks) {
    pcm.set(chunk, start);
    start += chunk.length;
    chunk.fill(0);
  }
  const result = encode(raw);
  raw.fill(0);
  return result;
}

export function mediaPanel(ticket, selected, refresh, logout) {
  const panel = byId('media-panel'), preview = byId('media-preview'), hold = byId('talk-hold');
  let config, controller, objectURL, audio, capture, session, dirty, muted = false, playAt = 0;
  const state = message => text('media-state', message);
  const mic = (message, recording = false) => {
    text('talk-status', message);
    byId('talk-status').classList.toggle('recording', recording);
  };
  function clearPreview() {
    preview.querySelector('audio, video')?.pause();
    preview.replaceChildren();
    if (objectURL) URL.revokeObjectURL(objectURL);
    objectURL = null;
  }
  function disconnect(input) {
    clearTimeout(input.timer);
    input.stream?.getTracks().forEach(track => track.stop());
    input.node?.disconnect();
    input.node?.port.close();
    input.source?.disconnect();
    capture = null;
    mic(muted ? 'Muted' : 'Mic off');
  }
  function stop(message = 'Stopped. Refresh to check for a committed turn.') {
    controller?.abort();
    controller = null;
    if (capture) {
      for (const chunk of capture.chunks) chunk.fill(0);
      disconnect(capture);
    }
    preview.querySelector('audio, video')?.pause();
    if (audio) audio.close().catch(error => state(error.message));
    audio = null;
    playAt = 0;
    mic(muted ? 'Muted' : 'Mic off');
    state(message);
  }
  function close(reload = true) {
    stop('');
    clearPreview();
    panel.close();
    for (const id of ['media-file', 'media-name', 'media-prompt', 'talk-text']) byId(id).value = '';
    for (const id of ['media-files', 'media-result', 'talk-result', 'talk-session', 'talk-agent']) text(id, '');
    byId('talk-history').checked = false;
    config = session = null;
    if (dirty) {
      dirty = false;
      if (reload === true) refresh();
    }
  }
  function start(label) {
    stop(label);
    controller = new AbortController();
    return controller.signal;
  }
  function handle(signal, work) {
    work().catch(error => {
      if (!signal.aborted) stop(error.message);
    });
  }
  async function post(signal, path, body, headers = {}) {
    signal.throwIfAborted();
    const response = await fetch('/v1/' + path, {
      method: 'POST', credentials: 'omit', redirect: 'error', cache: 'no-store', signal,
      headers: {Authorization: 'Bearer ' + ticket().grant, 'Content-Type': 'application/json', ...headers},
      body: JSON.stringify(body),
    });
    signal.throwIfAborted();
    if (response.status === 401) logout();
    if (!response.ok) throw new Error(`Request rejected (${response.status}). Check permissions, limits and the conversation revision.`);
    return response;
  }
  async function request(signal, action, input = {}) {
    const result = await (await post(signal, 'media/' + action, input)).json();
    signal.throwIfAborted();
    return result;
  }
  function options(id, entries) {
    byId(id).replaceChildren(...entries.map(([key, title]) => new Option(title, key)));
  }
  async function files(signal, selectedID = '') {
    const list = await request(signal, 'list');
    options('media-files', [['', 'Select a file'], ...list.map(file => [file.id, `${file.name} · ${file.type} · ${file.bytes} B`])]);
    byId('media-files').value = selectedID;
  }
  const realtime = () => config.pools[value('talk-pool')]?.operation === 'realtime';
  function personas() {
    const direct = realtime();
    byId('talk-voice').disabled = direct;
    byId('talk-history-option').hidden = !direct;
    byId('talk-history').checked = false;
    byId('talk-review').hidden = direct;
    for (const [id, pool] of [['media-persona', 'media-pool'], ['talk-persona', direct ? 'talk-pool' : 'talk-voice']]) {
      const names = config.pools[value(pool)]?.personas || [];
      options(id, names.map(name => [name, name]));
      byId(id).disabled = !names.length;
    }
  }
  function remote(pool, purpose) {
    const spec = config.pools[pool];
    if (!spec) throw new Error('Choose a configured pool.');
    if (!spec.remote) return false;
    if (!config.remote || !confirm(`Send ${purpose} to hosted pool ${pool} for this operation? Price per ${spec.unit}: ${spec.usd_per_unit ?? 'unknown'} USD.`)) {
      throw new Error('Hosted processing not authorized.');
    }
    return true;
  }
  byId('media').onclick = () => {
    const signal = start('Opening private library…');
    session = selected() && {id: selected().id, revision: selected().tag.replaceAll('"', '')};
    byId('talk').hidden = byId('media-library').hidden = true;
    panel.showModal();
    handle(signal, async () => {
      config = await request(signal, 'capabilities', {session: session?.id});
      const pools = filter => Object.entries(config.pools).filter(([, p]) => filter(p.operation))
        .map(([name, p]) => [name, `${name} · ${p.operation} · ${p.remote ? 'hosted' : 'local'}`]);
      options('media-pool', pools(op => op !== 'realtime'));
      options('talk-pool', pools(op => op === 'realtime' || op === 'transcribe'));
      options('talk-voice', [['', 'Text only'], ...pools(op => op === 'speech')]);
      const agents = Object.keys(config.agents);
      options('talk-agent', agents.map(name => [name, name]));
      byId('talk-agent').hidden = byId('talk-delegate').hidden = !agents.length;
      byId('talk-queue').hidden = !config.queue;
      byId('talk').hidden = !config.talk;
      text('talk-session', session ? `Selected: ${selected().title || session.id}` : 'Select a conversation before sending text or using Realtime.');
      personas();
      await files(signal);
      byId('media-library').hidden = false;
      for (const id of ['media-upload', 'media-delete', 'media-convert']) byId(id).disabled = !config.write;
      for (const id of ['media-run', 'media-extract']) byId(id).disabled = !config.run;
      state('Ready');
    });
  };
  for (const id of ['media-pool', 'talk-pool', 'talk-voice']) byId(id).onchange = () => { stop('Ready'); personas(); };
  byId('media-files').onchange = clearPreview;
  byId('media-cancel').onclick = () => stop();
  byId('media-close').onclick = () => close();
  panel.oncancel = () => close();
  window.addEventListener('pagehide', close);
  window.addEventListener('offline', () => { if (panel.open) stop('Disconnected. Press again to start a new turn.'); });
  document.addEventListener('visibilitychange', () => { if (panel.open && document.hidden) stop(); });
  window.addEventListener('blur', () => { if (capture) stop(); });

  function show({file, data}) {
    clearPreview();
    objectURL = URL.createObjectURL(new Blob([bytes(data)], {type: file.type}));
    const kind = file.type.split('/')[0];
    if (['image', 'audio', 'video'].includes(kind)) {
      const element = document.createElement(kind === 'image' ? 'img' : kind);
      element.src = objectURL;
      element.alt = file.name;
      element.controls = true;
      preview.append(element);
    } else if (file.type === 'text/plain') {
      const pre = document.createElement('pre');
      pre.textContent = new TextDecoder().decode(bytes(data));
      preview.append(pre);
    }
    const link = document.createElement('a');
    link.href = objectURL;
    link.download = file.name;
    link.textContent = `Download ${file.name}`;
    preview.append(link);
    text('media-result', JSON.stringify(file, null, 2));
  }
  for (const action of ['get', 'upload', 'delete', 'convert', 'extract', 'run']) {
    byId('media-' + action).onclick = () => {
      const signal = start('Working…');
      handle(signal, async () => {
        const id = value('media-files'), name = value('media-name'), pool = value('media-pool');
        let input = {id};
        if (action === 'delete' && !confirm('Delete this private file?')) return state('Canceled.');
        if (action === 'upload') {
          const file = byId('media-file').files[0];
          if (!file || file.size > config.max_file_bytes) throw new Error('Select a file within the size limit.');
          input = {name: file.name, type: file.type.replace('audio/x-wav', 'audio/wav'), data: encode(new Uint8Array(await file.arrayBuffer()))};
        }
        if (action === 'convert') input = {id, name, type: value('media-type')};
        if (action === 'run') {
          const source = ['vision', 'edit', 'video', 'audio', 'transcribe'].includes(config.pools[pool]?.operation);
          input = {id: source ? id : '', name, pool, prompt: value('media-prompt'), persona: value('media-persona'),
            allow_remote: remote(pool, source ? 'the selected file and prompt' : 'this prompt')};
        }
        const result = await request(signal, action, input);
        if (action === 'get') show(result);
        else {
          clearPreview();
          text('media-result', result.pages ? result.pages.map(p => `Page ${p.page}\n${p.text}`).join('\n\n') : JSON.stringify(result, null, 2));
          if (action === 'upload') byId('media-file').value = '';
          if (result.id || action === 'delete') await files(signal, result.id);
        }
        state('Done');
      });
    };
  }

  function output(buffer) {
    const source = audio.createBufferSource();
    source.buffer = buffer;
    source.connect(audio.destination);
    playAt = Math.max(playAt, audio.currentTime);
    source.start(playAt);
    playAt += buffer.duration;
  }
  async function stream(signal, input) {
    const response = await post(signal, 'media/realtime', input);
    let pending = '', transcript = '', done = false;
    for await (const block of response.body.pipeThrough(new TextDecoderStream())) {
      signal.throwIfAborted();
      pending += block;
      const lines = pending.split('\n');
      pending = lines.pop();
      for (const line of lines) {
        const event = JSON.parse(line);
        if (event.event === 'audio') {
          const pcm = new Int16Array(bytes(event.audio).buffer);
          const buffer = audio.createBuffer(1, pcm.length, 24000);
          buffer.copyToChannel(Float32Array.from(pcm, n => n / 32768), 0);
          output(buffer);
        }
        if (event.event === 'user') text('talk-session', `You: ${event.text}`);
        if (event.event === 'delta') text('talk-result', transcript += event.text);
        if (event.event === 'assistant') text('talk-result', event.text);
        if (event.event === 'done') {
          done = true;
          session.revision = event.revision;
        }
      }
    }
    if (!done) throw new Error('Interrupted. Refresh before trying another turn.');
    state('Conversation updated.');
  }
  function press() {
    if (muted || capture || !config) return;
    const signal = start('Requesting microphone…');
    handle(signal, async () => {
      const pool = value('talk-pool'), direct = realtime();
      if (direct && !session) throw new Error('Select a conversation first.');
      const input = {pool, activated: true, persona: value('talk-persona'), allow_remote: remote(pool, 'microphone audio')};
      if (direct) {
        Object.assign(input, {session: session.id, revision: session.revision, turn: crypto.randomUUID(), allow_history: byId('talk-history').checked});
        byId('talk-history').checked = false;
      }
      byId('talk-text').value = '';
      text('talk-result', '');
      clearPreview();
      const recording = capture = {signal, direct, input, chunks: [], length: 0};
      audio = new AudioContext({sampleRate: 24000});
      await audio.resume();
      signal.throwIfAborted();
      const devices = await navigator.mediaDevices.getUserMedia({audio: {channelCount: 1, echoCancellation: true}, video: false});
      if (signal.aborted) {
        devices.getTracks().forEach(track => track.stop());
        return;
      }
      recording.stream = devices;
      for (const track of devices.getTracks()) {
        track.onended = track.onmute = () => { if (capture === recording) stop('Microphone access lost. Audio discarded.'); };
      }
      mic('Mic on', true);
      await audio.audioWorklet.addModule('/media-input.js');
      signal.throwIfAborted();
      recording.source = audio.createMediaStreamSource(devices);
      const node = recording.node = new AudioWorkletNode(audio, 'talk-input');
      node.port.onmessage = ({data}) => {
        if (capture !== recording) return;
        recording.length += data.length;
        if (recording.length * 2 + 44 > config.max_file_bytes) return stop('Recording too large. Audio discarded.');
        recording.chunks.push(data);
      };
      recording.source.connect(node).connect(audio.destination);
      recording.timer = setTimeout(() => stop('Time limit reached. Audio discarded.'), config.max_seconds * 1000);
      state('Release to send. Stop or mute to discard.');
      mic('Recording', true);
    });
  }
  function release() {
    if (!capture) return;
    if (!capture.length) return stop('No audio captured.');
    const {input, signal, chunks, length, direct} = capture;
    disconnect(capture);
    input.data = wave(chunks, length);
    state('Processing speech…');
    handle(signal, async () => {
      if (direct) {
        dirty = true;
        return stream(signal, input);
      }
      const result = await request(signal, 'listen', input);
      byId('talk-text').value = result.text;
      state('Review before sending. Only text goes to chat or a task.');
    });
  }
  hold.onpointerdown = event => {
    if (event.button !== 0 || !event.isPrimary) return;
    hold.setPointerCapture(event.pointerId);
    press();
  };
  hold.onpointerup = event => { if (event.isPrimary) release(); };
  hold.onpointercancel = hold.onlostpointercapture = () => { if (capture) stop(); };
  hold.onkeydown = event => {
    if (event.code === 'Space' && !event.repeat) { event.preventDefault(); press(); }
  };
  hold.onkeyup = event => { if (event.code === 'Space') release(); };
  byId('talk-mute').onclick = () => {
    muted = !muted;
    stop(muted ? 'Microphone muted.' : 'Press to record.');
    hold.disabled = muted;
    text('talk-mute', muted ? 'Unmute' : 'Mute');
    byId('talk-mute').setAttribute('aria-pressed', String(muted));
  };
  for (const action of ['send', 'queue', 'delegate']) {
    byId('talk-' + action).onclick = () => {
      const signal = start('Submitting reviewed text…');
      handle(signal, async () => {
        const prompt = value('talk-text'), turn = crypto.randomUUID(), pool = value('talk-voice');
        if (!session || !prompt.trim()) throw new Error('Select a conversation and review the transcript first.');
        const persona = value('talk-persona'), agent = value('talk-agent');
        if (action !== 'send') {
          if (!confirm(`Submit this text to ${action === 'queue' ? 'the detached queue' : agent}? It continues after closing.`)) return state('Canceled.');
          const result = await request(signal, action, {activated: true, prompt, turn, session: session.id, revision: session.revision,
            agent: action === 'delegate' ? agent : '', agent_revision: action === 'delegate' ? config.agents[agent] : ''});
          byId('talk-text').value = '';
          text('talk-result', JSON.stringify(result, null, 2));
          return state('Handoff accepted.');
        }
        const allow = pool && remote(pool, 'the chat reply, in speech chunks');
        if (pool) {
          audio = new AudioContext();
          await audio.resume();
        }
        dirty = true;
        const response = await post(signal, `sessions/${session.id}/turns`, {id: turn, user: prompt}, {'If-Match': `"${session.revision}"`});
        const reply = await response.json();
        signal.throwIfAborted();
        session.revision = response.headers.get('ETag').replaceAll('"', '');
        byId('talk-text').value = '';
        text('talk-session', `You: ${prompt}`);
        text('talk-result', reply.assistant);
        if (pool) {
          for (const chunk of reply.assistant.match(/[\s\S]{1,350}(?:\s+|$)|[\s\S]{1,350}/gu) || []) {
            if (!chunk.trim()) continue;
            const result = await request(signal, 'say', {pool, persona, activated: true, prompt: chunk, allow_remote: allow});
            const buffer = await audio.decodeAudioData(bytes(result.data).buffer);
            signal.throwIfAborted();
            output(buffer);
          }
        }
        state('Conversation updated.');
      });
    };
  }
  return () => close(false);
}

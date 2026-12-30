const byID = id => document.getElementById(id);
const show = (id, visible) => { byID(id).hidden = !visible; };
const text = (id, value) => { byID(id).textContent = value; };
const flowKey = 'llmgw.oidc.flow';

export async function signIn(connect, session) {
  const input = byID('admin');
  const callback = location.pathname === '/auth/callback';
  const params = new URLSearchParams(location.search);
  let approval = new URLSearchParams(location.hash.slice(1)).get('approve');
  if (callback || approval) history.replaceState(null, '', '/');
  let policy;
  let challenge;

  async function request(path, data, id) {
    const headers = {};
    if (approval) headers['X-LLMGW-CLI'] = approval;
    if (session()) headers.Authorization = `Bearer ${session()}`;
    if (id) headers['X-LLMGW-Challenge'] = id;
    if (data) headers['Content-Type'] = 'application/json';
    const response = await fetch(`/auth/${path}`, {
      method: path === 'info' ? 'GET' : 'POST', headers, body: JSON.stringify(data),
      credentials: 'omit', redirect: 'error', cache: 'no-store',
    });
    if (!response.ok) throw new Error((await response.text()).trim() || 'Sign-in failed');
    if (response.status !== 204) return response.json();
  }

  async function finish(result) {
    if (result.approved) {
      text('login-title', 'Command approved');
      show('use-passkey', false);
      show('use-oidc', false);
      approval = null;
      return;
    }
    await connect(result.token);
  }

  async function run(action, status = 'login-error') {
    const buttons = document.querySelectorAll('#login button, #passkey-management button');
    for (const button of buttons) button.disabled = true;
    text(status, '');
    try {
      await action();
    } catch (error) {
      text(status, error.message);
    } finally {
      for (const button of buttons) button.disabled = false;
    }
  }

  async function newChallenge() {
    challenge = await request('challenge');
    byID('challenge').value = challenge.challenge;
    input.value = '';
  }

  async function passkey(enroll) {
    if (!window.PublicKeyCredential?.parseRequestOptionsFromJSON) throw new Error('This browser does not support passkey sign-in.');
    const endpoint = enroll ? 'enroll' : 'passkey';
    const { options, id } = await request(`${endpoint}/start`);
    const credential = enroll
      ? await navigator.credentials.create({ publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(options.publicKey) })
      : await navigator.credentials.get({ publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(options.publicKey) });
    const result = await request(`${endpoint}/finish`, credential.toJSON(), id);
    if (enroll) text('passkey-status', 'Passkey added');
    else await finish(result);
  }

  byID('login').onsubmit = event => {
    event.preventDefault();
    if (!policy || policy.cli || byID('login').querySelector('button').disabled) return;
    const proof = input.value.trim();
    input.value = '';
    run(async () => {
      if (policy.mode === 'ephemeral') return connect(proof);
      try {
        await finish(await request('login', { proof, id: challenge?.id }));
      } catch (error) {
        if (policy.mode === 'rsa') await newChallenge();
        throw error;
      }
    });
  };
  byID('challenge').onclick = event => event.target.select();
  byID('new-challenge').onclick = () => run(newChallenge);
  byID('use-passkey').onclick = () => run(() => passkey(false));
  byID('add-passkey').onclick = () => run(() => passkey(true), 'passkey-status');
  byID('clear-passkeys').onclick = () => {
    if (!confirm('Remove every administrator passkey for this profile?')) return;
    run(async () => {
      await request('passkey/clear');
      text('passkey-status', 'All passkeys removed');
    }, 'passkey-status');
  };
  byID('use-oidc').onclick = () => run(async () => {
    const { url, state } = await request('oidc/start');
    sessionStorage.setItem(flowKey, JSON.stringify({ state, approval }));
    location.assign(url);
  });
  byID('logout').onclick = async () => {
    try {
      if (policy.mode !== 'ephemeral') await request('logout');
    } finally {
      location.reload();
    }
  };

  await run(async () => {
    policy = await request('info');
    show('use-passkey', policy.passkeys);
    show('use-oidc', policy.oidc);
    show('passkey-management', policy.passkeys && !policy.cli);
    if (policy.cli) {
      text('login-title', 'Approve CLI command');
      text('address', policy.cli);
      input.required = false;
    } else {
      if (policy.mode !== 'ephemeral') {
        text('admin-label', policy.mode === 'rsa' ? 'RSA-PSS signature' : 'Administrator key');
        input.placeholder = policy.mode === 'rsa' ? '' : 'admin_...';
      }
      show('primary-login', true);
      input.focus();
    }
    if (callback) {
      const flow = JSON.parse(sessionStorage.getItem(flowKey));
      sessionStorage.removeItem(flowKey);
      if (!flow || flow.state !== params.get('state') || !params.get('code')) throw new Error('Federated sign-in was cancelled or expired.');
      approval = flow.approval;
      await finish(await request('oidc/finish', { state: flow.state, code: params.get('code') }));
    } else if (!policy.cli && policy.mode === 'rsa') {
      show('rsa-challenge', true);
      show('new-challenge', true);
      await newChallenge();
    }
  });
}
import { setupWizard } from './setup.js';
import { icons } from './vendor.js';

const key = location.hash.slice(1);
history.replaceState(null, '', '/');

function element(tag, content, className) {
  const node = document.createElement(tag);
  if (content != null) node.textContent = content;
  if (className) node.className = className;
  return node;
}

async function api(path, options) {
  const response = await fetch(`/api/${path}`, {
    ...options, redirect: 'error', cache: 'no-store', credentials: 'omit',
    headers: { ...options.headers, Authorization: `Bearer ${key}` },
  });
  if (!response.ok) throw new Error((await response.text()).trim() || `Setup failed (${response.status})`);
  return response;
}

icons();
const run = setupWizard({ api, element, standalone: true });
run();

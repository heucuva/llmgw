// Credentials and grant IDs stay in the host's call closure.
export function mountApp(container, { title, html, tools, approve, call, close }) {
  const frame = document.createElement('iframe');
  frame.title = title;
  frame.sandbox = 'allow-scripts';
  frame.width = '640';
  frame.height = '480';
  let ready = false;
  let pending = false;
  async function receive(event) {
    if (event.origin !== 'null' || event.source !== frame.contentWindow || !frame.isConnected) return;
    const message = event.data;
    if (!message || message.jsonrpc !== '2.0' || !Number.isSafeInteger(message.id)) return;
    const send = response => frame.contentWindow?.postMessage({jsonrpc:'2.0', id:message.id, ...response}, '*');
    const deny = () => send({error:{code:-32000, message:'Unavailable or denied'}});
    if (message.method === 'ui/initialize' && !ready) {
      ready = true;
      send({result:{protocolVersion:'2026-01-26', hostInfo:{name:'llmgw',version:'1'}, hostCapabilities:{serverTools:{}}, hostContext:{}}});
      return;
    }
    const name = message.params?.name;
    if (!ready || pending || message.method !== 'tools/call' || !tools.includes(name)) return deny();
    const args = message.params.arguments ?? {};
    if (!args || Array.isArray(args) || typeof args !== 'object') return deny();
    const details = JSON.stringify({name, args});
    if (details.length > 1000) return deny();
    pending = true;
    try {
      const approval = await approve(details, name, args);
      if (!approval || !frame.isConnected) return deny();
      const result = await call(name, args, approval);
      send({result});
    } catch {
      deny();
    } finally {
      pending = false;
    }
  }
  frame.onload = () => {
    frame.onload = close;
    frame.contentWindow.postMessage({html}, '*');
  };
  frame.src = '/app-host';
  addEventListener('message', receive);
  container.replaceChildren(frame);
  return () => {
    removeEventListener('message', receive);
    frame.remove();
  };
}

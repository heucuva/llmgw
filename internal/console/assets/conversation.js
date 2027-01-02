import { decodeHTMLStrict, marked } from './vendor.js';

export function conversationTitle(item) {
  return item.title || (item.agent ? `agent:${item.agent}` : 'Conversation') + ' / ' + item.id.slice(0, 7);
}

// Build a closed set of elements from GFM tokens. In particular, raw HTML
// cannot create doctor actions, and images never load in the background.
function appendMarkdown(parent, tokens) {
  for (const token of tokens) {
    const add = tag => {
      const child = document.createElement(tag);
      parent.append(child);
      return child;
    };
    switch (token.type) {
      case 'space': break;
      case 'hr': case 'br': add(token.type); break;
      case 'heading': appendMarkdown(add('h' + token.depth), token.tokens); break;
      case 'paragraph': appendMarkdown(add('p'), token.tokens); break;
      case 'blockquote': case 'strong': case 'em': case 'del':
        appendMarkdown(add(token.type), token.tokens);
        break;
      case 'text':
        if (token.tokens) appendMarkdown(parent, token.tokens);
        else parent.append(decodeHTMLStrict(token.text));
        break;
      case 'codespan': add('code').textContent = token.text; break;
      case 'code': {
        const code = document.createElement('code');
        code.textContent = token.text;
        const pre = add('pre');
        pre.tabIndex = 0;
        if (token.lang) pre.dataset.language = token.lang.split(/\s/)[0];
        pre.append(code);
        break;
      }
      case 'list': {
        const list = add(token.ordered ? 'ol' : 'ul');
        if (token.ordered) list.start = token.start;
        for (const item of token.items) {
          const row = document.createElement('li');
          if (item.task) row.className = 'task';
          appendMarkdown(row, item.tokens);
          list.append(row);
        }
        break;
      }
      case 'checkbox': {
        const check = add('input');
        check.type = 'checkbox';
        check.disabled = true;
        check.checked = token.checked;
        parent.append(' ');
        break;
      }
      case 'table': {
        const wrap = add('div');
        wrap.className = 'table-scroll';
        wrap.tabIndex = 0;
        const table = document.createElement('table');
        wrap.append(table);
        const row = (section, cells) => {
          const tr = section.insertRow();
          for (const cell of cells) {
            const node = document.createElement(cell.header ? 'th' : 'td');
            if (cell.align) node.className = cell.align;
            appendMarkdown(node, cell.tokens);
            tr.append(node);
          }
        };
        row(table.createTHead(), token.header);
        const body = table.createTBody();
        for (const cells of token.rows) row(body, cells);
        break;
      }
      case 'image': case 'link': {
        const href = decodeHTMLStrict(token.href);
        const allowed = /^(https?:\/\/|mailto:)/i.test(href) && URL.canParse(href);
        const label = allowed ? add('a') : add('span');
        if (allowed) {
          label.href = href;
          label.target = '_blank';
          label.rel = 'noopener noreferrer';
          label.title = token.title ? decodeHTMLStrict(token.title) : href;
        }
        if (token.type === 'image') label.textContent = `[Image: ${decodeHTMLStrict(token.text || 'open')}]`;
        else appendMarkdown(label, token.tokens);
        break;
      }
      case 'escape': parent.append(token.text); break;
      default: parent.append(token.raw);
    }
  }
}

export function message(role, value, author) {
  const article = document.createElement('article');
  article.className = role;
  const name = document.createElement('b');
  name.textContent = author || (role === 'user' ? 'You' : 'llmgw');
  article.append(name);
  if (value != null && (role === 'assistant' || role === 'user')) {
    const body = document.createElement('div');
    body.className = 'markdown';
    try {
      appendMarkdown(body, marked.lexer(value, {gfm: true}));
    } catch (error) {
      body.className = '';
      const warning = document.createElement('small');
      warning.textContent = `Showing plain text: ${error.message}`;
      const text = document.createElement('p');
      text.textContent = value;
      body.replaceChildren(warning, text);
    }
    article.append(body);
  } else if (value != null) {
    const text = document.createElement('p');
    text.textContent = value;
    article.append(text);
  }
  return article;
}

export function appendTurns(messages, current, rich) {
  for (const turn of current.turns || []) {
    const assistant = message('assistant', turn.assistant, current.agent);
    rich?.(assistant, turn.assistant);
    if (turn.skill_suggestions?.length) {
      const hint = document.createElement('small');
      hint.textContent = `Suggested skills (not attached): ${turn.skill_suggestions.join(', ')}`;
      assistant.append(hint);
    }
    messages.append(message('user', turn.user), assistant);
  }
}

export function bindComposer(form, prompt, send, controls, submit) {
  prompt.oninput = controls;
  prompt.onkeydown = event => {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) {
      event.preventDefault();
      if (!send.disabled) form.requestSubmit();
    }
  };
  form.onsubmit = event => {
    event.preventDefault();
    if (!send.disabled) submit(prompt.value);
  };
}

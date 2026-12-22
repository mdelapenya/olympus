const panel = document.querySelector('#reader');
const body = panel.querySelector('section');
const keyInput = panel.querySelector('input');
const followStatus = panel.querySelector('.follow');
let samples = new Map();
let previous;
let key = '',
  controller,
  history = [],
  village;
function element(tag, text) {
  const node = document.createElement(tag);
  node.textContent = text;
  return node;
}
function button(text, click) {
  const node = element('button', text);
  node.onclick = click;
  return node;
}
function navigate(entry) {
  history.push(entry);
  load();
}
function link(name, item) {
  return button(item.title + ' ›', () => navigate({ name, kind: item.kind, ref: item.ref, page: 0 }));
}
// Each probe publishes the whole fleet. Read only on a new sample of this island.
export function follow(agents) {
  const prior = samples;
  samples = new Map(agents?.map((agent) => [agent.name, agent.at]));
  const entry = history.at(-1);
  if (!panel.open || !entry || entry.page || (!village && !key)) return;
  if (!agents) {
    followStatus.textContent = 'Reconnecting';
    return;
  }
  const agent = agents.find((a) => a.name === entry.name);
  if (!agent) return panel.close();
  if (!village && agent.status !== 'Connected') {
    followStatus.textContent = 'Waiting for island';
    return;
  }
  if (document.hidden || controller || prior.get(entry.name) === agent.at) return;
  load(true);
}

async function load(background = false) {
  controller?.abort();
  controller = new AbortController();
  const { signal } = controller;
  const entry = history.at(-1);
  const { name, kind, ref, page } = entry;
  panel.querySelector('small').textContent = name;
  panel.querySelector('.back').hidden = history.length < 2;
  panel.querySelector('.unlock').hidden = !!village || !!key;
  panel.querySelector('.lock').hidden = !!village || !key;
  if (!background) {
    previous = undefined;
    body.replaceChildren();
    panel.scrollTop = 0;
    followStatus.textContent = '';
    if (!village && !key) {
      controller = undefined;
      return;
    }
    body.textContent = 'Reading…';
  }
  try {
    let data;
    if (village) data = village.read(name, kind, ref, page);
    else {
      const response = await fetch(
        '/read/' + encodeURIComponent(name) + '/' + kind + '/' + ref + '/' + page,
        { headers: { Authorization: 'Bearer ' + key }, signal },
      );
      if (signal.aborted) return;
      if (response.status === 403) {
        previous = undefined;
        body.replaceChildren();
        followStatus.textContent = '';
        panel.querySelector('.lock').hidden = true;
        key = '';
        panel.querySelector('.unlock').hidden = false;
        return;
      }
      if (!response.ok) throw Error();
      data = await response.json();
    }
    if (signal.aborted) return;
    followStatus.textContent = page ? 'History' : village ? 'Simulated live' : 'Live';
    const version = JSON.stringify(data);
    if (background && version === previous) return;
    const nodes = [element('h2', data.title)];
    for (const item of data.links || []) nodes.push(link(name, item));
    if (!data.rows.length) nodes.push(element('p', 'No entries available.'));
    for (const item of data.rows) {
      const row = document.createElement('article');
      row.append(item.kind ? link(name, item) : element('h3', item.title));
      if (item.stamp)
        row.append(element('time', new Date(item.stamp).toLocaleString() + ' · ' + (item.status || '')));
      if (item.text) {
        let text = item.text;
        if (typeof text === 'string' && text.startsWith('{"input":')) {
          try {
            text = JSON.stringify(JSON.parse(text), null, 2);
          } catch {}
        }
        row.append(element('p', text));
      }
      nodes.push(row);
    }
    if (page)
      nodes.push(
        button('Newer', () => {
          entry.page--;
          load();
        }),
      );
    if (data.more)
      nodes.push(
        button('Older', () => {
          entry.page++;
          load();
        }),
      );
    // Newest entries come first. Keep the current row in view when reading below it.
    const top = panel.scrollTop;
    const anchor = top && [...body.children].find(
      (row) => row.getBoundingClientRect().bottom > followStatus.getBoundingClientRect().bottom,
    );
    const offset = anchor && anchor.getBoundingClientRect().top;
    const replacement = anchor && nodes.find((node) => node.isEqualNode(anchor));
    const focused = nodes.find((node) => node.isEqualNode(document.activeElement));
    body.replaceChildren(...nodes);
    previous = version;
    focused?.focus({ preventScroll: true });
    if (replacement) panel.scrollTop += replacement.getBoundingClientRect().top - offset;
    else panel.scrollTop = top;
  } catch {
    if (signal.aborted) return;
    if (!previous) body.textContent = 'Could not read this entry.';
    followStatus.textContent = page ? 'Unavailable' : 'Retrying…';
  } finally {
    if (!signal.aborted) controller = undefined;
  }
}
export async function login(ticket) {
  if (!/^[a-f0-9]{64}$/.test(ticket)) return false;
  try {
    const res = await fetch('/login', {
      method: 'POST', redirect: 'error', headers: { Authorization: 'Bearer ' + ticket },
    });
    if (!res.ok) return false;
    const token = await res.text();
    if (!/^[a-f0-9]{64}$/.test(token)) return false;
    key = token;
    return true;
  } catch {
    return false;
  }
}
export function browse(name, kind, ref, demo, linkOnly = false) {
  keyInput.hidden = linkOnly;
  panel.querySelector('.key-help').hidden = linkOnly;
  panel.querySelector('.link-help').hidden = !linkOnly;
  village = demo;
  history = [];
  panel.showModal();
  navigate({ name, kind, ref, page: 0 });
}
keyInput.onchange = async () => {
  const file = keyInput.files[0];
  keyInput.value = '';
  if (!file || file.size > 128) return;
  const value = (await file.text()).trim();
  if (!/^[a-f0-9]{64}$/.test(value)) {
    body.textContent = 'Choose your Observatory key file.';
    return;
  }
  key = value;
  load();
};
panel.querySelector('.back').onclick = () => {
  history.pop();
  load();
};
panel.querySelector('.exit').onclick = () => panel.close();
panel.querySelector('.lock').onclick = () => {
  key = '';
  panel.close();
};
panel.onclose = () => {
  controller?.abort();
  controller = previous = undefined;
  body.replaceChildren();
  history = [];
};

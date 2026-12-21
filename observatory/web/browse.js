const panel = document.querySelector('#reader');
const body = panel.querySelector('section');
const keyInput = panel.querySelector('input');
let local = false,
  key = '',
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
async function load() {
  controller?.abort();
  controller = new AbortController();
  const { signal } = controller;
  const entry = history.at(-1);
  const { name, kind, ref, page } = entry;
  panel.querySelector('small').textContent = name;
  panel.querySelector('.back').hidden = history.length < 2;
  panel.querySelector('.unlock').hidden = !!village || local || !!key;
  panel.querySelector('.lock').hidden = !!village || !key;
  body.replaceChildren();
  panel.scrollTop = 0;
  if (!village && !local && !key) return;
  body.textContent = 'Reading…';
  try {
    let data;
    if (village) data = village.read(name, kind, ref, page);
    else {
      const response = await fetch(
        '/read/' + encodeURIComponent(name) + '/' + kind + '/' + ref + '/' + page,
        { headers: key ? { Authorization: 'Bearer ' + key } : { 'X-Olympus-Reader': 'local' }, signal },
      );
      if (signal.aborted) return;
      if (response.status === 403) {
        local = false;
        key = '';
        panel.querySelector('.unlock').hidden = false;
      }
      if (!response.ok) throw Error();
      data = await response.json();
    }
    if (signal.aborted) return;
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
    body.replaceChildren(...nodes);
  } catch {
    if (!signal.aborted) body.textContent = 'Could not read this entry. Check access or refresh.';
  }
}
export function browse(name, kind, ref, demo, macReader = false) {
  local = macReader;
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
panel.querySelector('.refresh').onclick = load;
panel.querySelector('.lock').onclick = () => {
  key = '';
  panel.close();
};
panel.onclose = () => {
  controller?.abort();
  body.replaceChildren();
  history = [];
};

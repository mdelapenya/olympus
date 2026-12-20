const $ = (selector) => document.querySelector(selector);
const panel = $('dialog');
const cards = new Map();
let snapshot,
  selected,
  online = false;
const stream = new EventSource('/events');
stream.onmessage = (event) => {
  snapshot = JSON.parse(event.data);
  online = true;
  render();
};
stream.onerror = () => {
  online = false;
  render();
};
const time = (at) => new Date(at).toLocaleTimeString();
function status(a) {
  if (!online) return 'Disconnected';
  if (a.status !== 'Connected') return a.status;
  if (Date.now() - a.at > snapshot.period * 2) return 'Stale';
  const recent = snapshot.events.find((e) => e.name === a.name && Date.now() - e.at < 30000);
  return (
    recent?.kind ||
    (a.files
      ? a.files + ' changed file' + (a.files === 1 ? '' : 's')
      : a.checked < a.total
        ? 'Sample clean'
        : 'Clean workspace')
  );
}
function coverage(a) {
  return a.at ? a.checked + ' of ' + a.total + ' worktrees checked' : 'No observation yet';
}
function render() {
  $('#live').textContent = !online ? 'Reconnecting' : snapshot.demo ? 'Simulated demo' : 'Live feed';
  $('#live').classList.toggle('on', online);
  if (!snapshot) return;
  const { agents, problem, events } = snapshot;
  $('#notice').textContent = problem || (!agents.length ? 'Waiting for the first enrollment' : '');
  $('#count').textContent = agents.length + ' agent' + (agents.length === 1 ? '' : 's');
  for (const [name, card] of cards) {
    if (!agents.some((a) => a.name === name)) {
      card.remove();
      cards.delete(name);
    }
  }
  for (const a of agents) {
    let card = cards.get(a.name);
    if (!card) {
      card = $('template').content.firstElementChild.cloneNode(true);
      card.onclick = () => openPanel(a.name);
      card.querySelector('strong').textContent = a.name;
      cards.set(a.name, card);
      $('main').append(card);
    }
    const label = status(a);
    card.querySelector('.picture').className = 'picture art' + a.art;
    card.querySelector('.status').textContent = label;
    card.querySelector('.summary').textContent = a.source + ' · ' + coverage(a);
    card.classList.toggle('dim', label === a.status || label === 'Stale' || !online);
    const latest = events.find((e) => e.name === a.name);
    if (latest && latest.id !== card.lastEvent) {
      if (card.lastEvent !== undefined && !document.body.classList.contains('paused')) {
        const star = document.createElement('span');
        star.className = 'spark';
        star.textContent = latest.kind === 'Local commit' ? '✦' : '✧';
        star.setAttribute('aria-hidden', 'true');
        card.append(star);
        setTimeout(() => star.remove(), 2200);
      }
    }
    card.lastEvent = latest?.id ?? null;
  }
  if (panel.open) details();
}
function details() {
  const agent = snapshot?.agents.find((a) => a.name === selected);
  if (selected && !agent) return panel.close();
  $('#source').textContent = agent?.source || 'Observatory';
  $('#title').textContent = selected || 'All islands';
  $('#details').textContent = agent
    ? [
        status(agent),
        coverage(agent),
        agent.at &&
          'Last sample · ' +
            time(agent.at) +
            ' · ' +
            agent.files +
            ' changed files' +
            (agent.duration != null ? ' · ' + agent.duration + ' ms' : ''),
      ]
        .filter(Boolean)
        .join('\n')
    : '';
  const rows = (snapshot?.events || []).filter((e) => !selected || e.name === selected);
  const items = rows.map((e) => {
    const li = document.createElement('li');
    li.textContent = time(e.at) + '  ·  ' + (selected ? '' : e.name + '  ·  ') + e.kind;
    return li;
  });
  $('ol').replaceChildren(...(items.length ? items : ['No changes observed this session.']));
}
const profile = $('#soul');
const article = profile.querySelector('article');
let request;
function resetProfile() {
  request?.abort();
  article.replaceChildren();
  profile.open = false;
}
panel.addEventListener('close', () => {
  if (!panel.open) resetProfile();
});
profile.ontoggle = async () => {
  request?.abort();
  if (!profile.open || !selected) return;
  request = new AbortController();
  const { signal } = request;
  article.textContent = 'Reading profile…';
  try {
    const response = await fetch('/soul/' + encodeURIComponent(selected), { signal });
    if (!response.ok) throw Error();
    const text = await response.text();
    if (signal.aborted) return;
    // Render headings and paragraphs only. Links, images and HTML stay inert.
    const blocks = text
      .replace(/^!\[[^\]\n]*\]\((?:\.\/)?portrait\.png\)\s*$/gm, '')
      .trim()
      .split(/\n(?=#)|\n\s*\n/);
    article.replaceChildren(
      ...blocks.map((block) => {
        const heading = /^#{1,6}\s+/.test(block);
        const el = document.createElement(heading ? 'h3' : 'p');
        el.textContent = block.replace(/^#{1,6}\s+/, '');
        return el;
      }),
    );
  } catch {
    if (!signal.aborted) article.textContent = 'No soul.md available for this island.';
  }
};
function openPanel(name) {
  resetProfile();
  profile.hidden = !name || snapshot?.demo;
  const frame = $('#portrait');
  frame.replaceChildren();
  if (!profile.hidden) {
    const photo = new Image();
    photo.alt = name + ' portrait';
    photo.onload = () => {
      if (panel.open && selected === name && frame.photo === photo) frame.replaceChildren(photo);
    };
    frame.photo = photo;
    photo.src = '/portrait/' + encodeURIComponent(name);
  }
  selected = name;
  details();
  panel.showModal();
}
$('#log').onclick = () => openPanel(null);
$('#close').onclick = () => panel.close();
panel.onclick = (e) => {
  if (e.target === panel && !panel.matches(':hover')) panel.close();
};
for (const view of ['list', 'map']) {
  $('#' + view).onclick = () => {
    $('main').classList.toggle('list', view === 'list');
    for (const id of ['list', 'map']) $('#' + id).setAttribute('aria-pressed', id === view);
  };
}
function motion(paused) {
  document.body.classList.toggle('paused', paused);
  $('#motion').textContent = paused ? 'Enable motion' : 'Pause motion';
}
motion(matchMedia('(prefers-reduced-motion: reduce)').matches);
$('#motion').onclick = () => motion(!document.body.classList.contains('paused'));
setInterval(render, 2000);

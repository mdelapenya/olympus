import { browse, follow, login } from './browse.js?v=65de077a551b2fb9';
import { createVillage, villageLabels, reviewStory, reviewFrame } from './demo.js?v=65de077a551b2fb9';
const village = document.documentElement.hasAttribute('data-demo') ? createVillage() : null;
if (!village && location.hash.startsWith('#login=')) {
  const ticket = location.hash.slice(7);
  window.history.replaceState(null, '', location.pathname);
  if (!(await login(ticket))) window.alert('Login failed or expired. Restart serve --login for a fresh link or use your reader key.');
}
const $ = (selector) => document.querySelector(selector);
const panel = $('dialog');
const cards = new Map();
let snapshot,
  selected,
  online = false;
function receive(data) {
  snapshot = data;
  follow(data.agents);
  online = true;
  render();
}
function start() {
  if (village) {
    for (const b of filters) {
      const label = [...b.childNodes].find((n) => n.nodeType === 3 && n.textContent.trim());
      label.textContent = villageLabels[b.dataset.group];
    }
    $('#log').lastChild.textContent = ' Village life';
    $('#archive').textContent = 'Village chronicles ›';
    $('#title').parentElement.querySelector('h2').textContent = 'Village life';
    receive(village.snapshot());
    setInterval(() => {
      village.advance(Date.now());
      receive(village.snapshot());
    }, 4000);
    return;
  }
  const stream = new EventSource('/events');
  stream.onmessage = (event) => receive(JSON.parse(event.data));
  stream.onerror = () => {
    online = false;
    follow(null);
    render();
  };
}
const time = (at) => new Date(at).toLocaleTimeString();
function age(at) {
  const mins = Math.floor((Date.now() - at) / 60000);
  return mins < 1 ? 'just now' : mins < 60 ? mins + 'm ago' : Math.floor(mins / 60) + 'h ago';
}
function status(a) {
  if (!online) return 'Disconnected';
  if (a.status !== 'Connected') return a.status;
  if (Date.now() - a.at > snapshot.period * 2) return 'Stale';
  if (village) return a.source;
  const recent = snapshot.events.find((e) => e.name === a.name && Date.now() - e.at < 30000);
  return (
    recent?.kind ||
    (!a.checked ? 'Repository unavailable' : '') ||
    (a.files
      ? a.files + ' changed file' + (a.files === 1 ? '' : 's')
      : a.checked < a.total
        ? 'Sample clean'
        : 'Clean workspace')
  );
}
function coverage(a) {
  if (village) return a.place;
  return a.at ? a.checked + ' of ' + a.total + ' worktrees checked' : 'No observation yet';
}
const workPanel = $('#supervision');
const storyFrames = village && reviewStory.map((_, i) => reviewFrame(i));
let step = 0;
let playing = false;
let timer;

function playStory(enabled) {
  playing = enabled;
  clearInterval(timer);
  $('#play').textContent = enabled ? 'Pause story' : 'Play story';
  if (enabled) timer = setInterval(() => {
    step = (step + 1) % reviewStory.length;
    render();
  }, 8000);
}

function setupStory() {
  workPanel.open = true;
  $('#story').hidden = false;
  reviewStory.forEach(([label], i) => {
    const button = document.createElement('button');
    button.textContent = label;
    button.onclick = () => {
      playStory(false);
      step = i;
      render();
    };
    $('#steps').append(button);
  });
  $('#play').onclick = () => playStory(!playing);
  workPanel.ontoggle = () => {
    if (!workPanel.open) playStory(false);
  };
  playStory(!document.body.classList.contains('paused'));
}

function element(tag, text) {
  const node = document.createElement(tag);
  node.textContent = text;
  return node;
}

let displayedReport;
function showWork(report) {
  workPanel.hidden = !report;
  if (!report) {
    displayedReport = null;
    $('#signals').replaceChildren();
    $('#tasks').replaceChildren();
    return;
  }
  if (village) {
    const [, title, note] = reviewStory[step];
    $('#story-title').textContent = title;
    $('#story-note').textContent = note;
    Array.from($('#steps').children).forEach((button, i) => {
      button.setAttribute('aria-current', i === step ? 'step' : 'false');
    });
  }
  const x = report.reconciliation;
  const work = report.work || [];
  const stale = !village && Date.now() > Date.parse(x ? report.at : report.nextScan) + 300000;
  const alerts = [];
  if (!online) alerts.push('Disconnected');
  if (report.paused) alerts.push('Paused');
  if (stale) alerts.push('Stale');
  if (x && !x.Available) alerts.push('Store unavailable');
  else if (report.degraded || work.some((w) => w.phase === 'blocked')) alerts.push('Needs attention');
  workPanel.classList.toggle('attention', alerts.length > 0);
  $('#work-title').textContent = village ? 'Simulated review · The village gate'
    : x ? 'Reconciliation · ' + x.Mode + ' · Epoch ' + x.Epoch : 'Supervised work';
  $('#work-health').textContent = [
    alerts.join(' · ') || (village ? 'Step ' + (step + 1) + ' of ' + reviewStory.length : 'Report received'),
    village ? reviewStory[step][0] : time(report.at),
  ].join(' · ');
  if (displayedReport === report) return;
  displayedReport = report;
  const signals = [];
  if (x?.Available) {
    signals.push('Events observed · ' + x.Observed,
      'Recipients · ' + x.Pending + ' pending / ' + x.Queued + ' queued / ' + x.Delivered + ' delivered / ' + x.Rejected + ' rejected',
      'Work acknowledgements · ' + x.WorkAcks);
    if (!village) signals.push('Assignments · ' + x.Assignments + ' total / ' + x.Completed + ' finished / ' + x.Retired + ' retired');
  }
  for (const [provider, health] of Object.entries(report.providers || {})) {
    signals.push(provider + ' · ' + health.Reason + ' · Retry ' + time(health.RetryAt));
  }
  if (x?.Assignments > work.length) signals.push('Showing ' + work.length + ' of ' + x.Assignments);
  $('#signals').replaceChildren(...signals.map((signal) => element('span', signal)));
  const rows = work.map((item) => {
    const target = [item.issue && 'Issue #' + item.issue, item.pr && 'PR #' + item.pr].filter(Boolean).join(' → ');
    const row = document.createElement('li');
    row.dataset.phase = item.phase;
    row.append(element('b', [item.owner, item.role, item.stage].filter(Boolean).join(' · ')),
      element('span', [item.repo, target || 'Mention'].filter(Boolean).join(' · ')),
      element('code', item.head?.slice(0, 10) || '—'),
      element('span', item.attempts + (item.attempts === 1 ? ' attempt' : ' attempts')),
      element('em', item.phase));
    return row;
  });
  for (const q of report.requests || []) {
    const row = document.createElement('li');
    row.append(element('b', (q.Repo || 'PR') + ' #' + q.PR), element('span', q.Action), element('em', q.State));
    rows.push(row);
  }
  if (!rows.length && (!x || x.Available)) rows.push(element('li', 'No work reported'));
  $('#tasks').replaceChildren(...rows);
}
function render() {
  $('#live').textContent = !online ? 'Reconnecting' : snapshot.demo ? 'Simulated demo' : 'Live feed';
  $('#live').classList.toggle('on', online);
  if (!snapshot) return;
  const { agents, problem, events } = snapshot;
  showWork(village ? storyFrames[step] : snapshot.supervision);
  $('#notice').textContent = problem || (!agents.length ? 'Waiting for the first enrollment' : '');
  $('#count').textContent =
    agents.length + (village ? ' deities' : agents.length === 1 ? ' agent' : ' agents');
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
    card.querySelector('.last').textContent = latest
      ? (label === latest.kind ? '' : latest.kind + ' · ') + age(latest.at)
      : a.runtime || '';
    if (latest && latest.id !== card.lastEvent && Date.now() - latest.at < snapshot.period * 2) {
      if (card.lastEvent !== undefined && card.sampled && !document.body.classList.contains('paused')) {
        const star = document.createElement('span');
        star.className = 'spark';
        star.textContent = latest.kind === 'Local commit' ? '✦' : '✧';
        star.setAttribute('aria-hidden', 'true');
        card.append(star);
        setTimeout(() => star.remove(), 2200);
      }
    }
    card.lastEvent = latest?.id ?? null;
    card.sampled = !!a.at;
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
        agent.runtime && agent.runtime + (agent.runtime === 'T3' ? ' · recent activity over 24h' : ''),
        !village &&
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
  $('#archive').hidden = !selected || !snapshot.reader || (!village && !agent?.runtime);
  const activity = (snapshot?.events || []).filter((e) => !selected || e.name === selected);
  for (const button of filters) {
    const group = button.dataset.group;
    button.setAttribute('aria-pressed', group === filter);
    button.querySelector('span').textContent =
      group === 'all' ? activity.length : activity.filter((e) => (e.group || 'git') === group).length;
  }
  const rows = activity.filter((e) => filter === 'all' || (e.group || 'git') === filter);
  const items = rows.map((e) => {
    const li = document.createElement('li');
    const icon = filters
      .find((b) => b.dataset.group === (e.group || 'git'))
      .querySelector('svg')
      .cloneNode(true);
    const label = document.createElement('div');
    label.textContent = (selected ? '' : e.name + ' · ') + e.kind;
    const when = document.createElement('time');
    when.dateTime = new Date(e.at).toISOString();
    when.textContent = age(e.at) + ' · ' + time(e.at);
    label.append(when);
    if (snapshot.reader && e.ref) {
      const open = document.createElement('button');
      open.className = 'open-event';
      open.append(icon, label);
      open.onclick = () => browse(e.name, e.group, e.ref, village, snapshot.linkOnly);
      open.dataset.event = JSON.stringify([e.name, e.id, e.ref]);
      li.append(open);
    } else li.append(icon, label);
    return li;
  });
  const focused = document.activeElement?.dataset.event;
  $('ol').replaceChildren(...(items.length ? items : ['No matching activity observed.']));
  if (focused)
    items
      .map((li) => li.querySelector('button'))
      .find((b) => b?.dataset.event === focused)
      ?.focus({ preventScroll: true });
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
let filter = 'all';
const filters = [...document.querySelectorAll('#filter button')];
for (const button of filters)
  button.onclick = () => {
    filter = button.dataset.group;
    details();
  };
function openPanel(name) {
  filter = 'all';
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
  if (paused && village) playStory(false);
  document.body.classList.toggle('paused', paused);
  $('#motion').textContent = paused ? 'Enable motion' : 'Pause motion';
}
motion(matchMedia('(prefers-reduced-motion: reduce)').matches);
$('#motion').onclick = () => motion(!document.body.classList.contains('paused'));
$('#archive').onclick = () => browse(selected, 'threads', 0, village, snapshot.linkOnly);
if (village) setupStory();
start();
setInterval(render, 2000);

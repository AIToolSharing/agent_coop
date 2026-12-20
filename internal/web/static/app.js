// The page of "coop tui --link". The server sends frames on the stream "feed": the first frame
// of a connection holds the whole timeline of the shown session, and each later frame holds
// only the new items. The page draws each text with textContent, so a text of an agent is
// never markup.
'use strict';

const ALL = '*';
// PAGE is the number of items that a list draws at first, and that "show earlier" adds.
const PAGE = 500;

const $ = (id) => document.getElementById(id);

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text != null) e.textContent = text;
  return e;
}

// ui is what the person chose. The hash of the address keeps the session and the view.
const ui = {
  sid: ALL,
  view: 'transcript',
  system: true,
  follow: true,
  filter: '', // the address of an agent: only its messages
  search: '',
  sel: '', // the id of the selected message
  open: null, // the detail pane: {kind: 'msg' | 'agent', id}
  limit: PAGE,
};

// data is what the stream said about the shown session.
let data = emptyData();
let source = null;

function emptyData() {
  return {
    link: 'connecting',
    sessions: [],
    agents: [],
    asks: [],
    board: null,
    items: [],
    msgs: new Map(), // message id to item
    replies: new Map(), // message id to the items that answer it
    rev: 0, // changes when the items change
  };
}

// --- Times ---------------------------------------------------------------------------------

const two = (n) => String(n).padStart(2, '0');

function day(iso) {
  const t = new Date(iso);
  if (isNaN(t)) return iso.slice(0, 10);
  return t.getFullYear() + '-' + two(t.getMonth() + 1) + '-' + two(t.getDate());
}

function clock(iso) {
  const t = new Date(iso);
  if (isNaN(t)) return iso;
  return two(t.getHours()) + ':' + two(t.getMinutes()) + ':' + two(t.getSeconds());
}

const stamp = (iso) => day(iso) + ' ' + clock(iso);

// age is a short age: 42s, 3m, 2h, 5d.
function age(iso) {
  const t = new Date(iso);
  if (isNaN(t)) return '?';
  const s = Math.max(0, Math.round((Date.now() - t) / 1000));
  if (s < 60) return s + 's';
  if (s < 3600) return Math.floor(s / 60) + 'm';
  if (s < 86400) return Math.floor(s / 3600) + 'h';
  return Math.floor(s / 86400) + 'd';
}

// ageEl is an age that stays current: the timer below writes it again.
function ageEl(iso, before, after) {
  const e = el('span', 'age');
  e.dataset.since = iso;
  e.dataset.before = before || '';
  e.dataset.after = after || '';
  e.textContent = e.dataset.before + age(iso) + e.dataset.after;
  return e;
}

setInterval(() => {
  for (const e of document.querySelectorAll('.age')) {
    e.textContent = e.dataset.before + age(e.dataset.since) + e.dataset.after;
  }
}, 5000);

// --- The stream ----------------------------------------------------------------------------

function connect() {
  if (source) source.close();
  data = emptyData();
  source = new EventSource('feed?sid=' + encodeURIComponent(ui.sid));
  source.onmessage = (e) => take(JSON.parse(e.data));
  // The browser opens the stream again by itself. The first frame of a connection starts over.
  source.onerror = () => {
    data.link = 'closed';
    drawHead();
  };
  draw(true);
}

function take(f) {
  data.link = f.link;
  data.sessions = f.sessions;
  data.agents = f.agents;
  data.asks = f.asks;
  data.board = f.board;
  if (f.reset) {
    data.items = [];
    data.msgs.clear();
    data.replies.clear();
  }
  for (const it of f.items) {
    data.items.push(it);
    if (!it.msg) continue;
    data.msgs.set(it.msg.id, it);
    if (it.msg.reply_to) {
      const list = data.replies.get(it.msg.reply_to) || [];
      list.push(it);
      data.replies.set(it.msg.reply_to, list);
    }
  }
  if (f.reset || f.items.length) data.rev++;
  draw(f.reset);
}

// --- What is visible -----------------------------------------------------------------------

function agentOf(address) {
  return data.agents.find((a) => a.address === address);
}

function matches(m) {
  return (m.from + ' ' + m.to + ' ' + m.text).toLowerCase().includes(ui.search);
}

// msgVisible applies the agent filter. A broadcast involves every agent of the session.
function msgVisible(m) {
  return !ui.filter || m.from === ui.filter || m.to === ui.filter || m.to === 'all';
}

function visible(it) {
  if (it.msg) return msgVisible(it.msg) && (!ui.search || matches(it.msg));
  if (ui.search) return false;
  // A write of the board shows also with the system lines off: it changes the plan.
  return (ui.system || it.sys.board) && (!ui.filter || it.sys.who === ui.filter);
}

// --- Parts ---------------------------------------------------------------------------------

// nameEl is the address of an agent, in a color of its own.
function nameEl(address, cls) {
  const e = el('span', 'name ' + (cls || ''), address);
  if (address !== 'all') {
    // FNV-1a: addresses that differ by a little get hues that differ by much.
    let h = 2166136261;
    for (const ch of address) h = Math.imul(h ^ ch.codePointAt(0), 16777619);
    e.style.setProperty('--hue', (h >>> 0) % 360);
  }
  return e;
}

function note(text) {
  return el('p', 'note', text);
}

function earlier(hidden) {
  const b = el('button', 'earlier', 'show ' + Math.min(PAGE, hidden) + ' earlier (' + hidden + ' not shown)');
  b.type = 'button';
  b.onclick = () => {
    const box = $('main');
    const fromEnd = box.scrollHeight - box.scrollTop;
    ui.limit += PAGE;
    drawMain(true);
    box.scrollTop = box.scrollHeight - fromEnd;
  };
  return b;
}

// els gives the element of each message that the main pane shows.
let els = new Map();

function select(id, reveal) {
  const old = els.get(ui.sel);
  if (old) old.classList.remove('selected');
  ui.sel = id;
  const now = els.get(id);
  if (!now) return;
  now.classList.add('selected');
  if (reveal) now.scrollIntoView({ block: 'nearest' });
}

function openMsg(id, reveal) {
  select(id, reveal);
  ui.open = { kind: 'msg', id };
  drawDetail(true);
}

// msgHead is the first line of a message: time, sender and target, then the reply count and
// the id.
function msgHead(it, withClock) {
  const m = it.msg;
  const h = el('header');
  if (withClock) h.append(el('time', 'dim', clock(it.at)));
  if (ui.sid === ALL) h.append(el('span', 'tag', it.sid));
  h.append(nameEl(m.from, 'from'), el('span', 'dim', '→'), nameEl(m.to));
  const n = (data.replies.get(m.id) || []).length;
  const badge = el('span', 'replies', n ? '↳' + n : '');
  h.append(el('span', 'grow'), badge, el('span', 'dim id', '#' + m.id));
  return [h, badge];
}

function msgEl(it, cls) {
  const m = it.msg;
  const a = el('article', 'msg ' + (cls || ''));
  a.dataset.id = m.id;
  if (m.id === ui.sel) a.classList.add('selected');
  a.onclick = () => {
    // A click at the end of a selection of text must not take the selection away.
    if (String(getSelection())) return;
    openMsg(m.id, false);
  };
  els.set(m.id, a);
  return a;
}

// --- The transcript ------------------------------------------------------------------------

// tr is what the transcript drew, so that a frame adds only the new items.
let tr = null;

function transcriptKey() {
  return [ui.sid, ui.system, ui.filter, ui.search, ui.limit].join('\n');
}

function drawTranscript(box, rebuild) {
  if (rebuild || !tr || tr.key !== transcriptKey() || tr.count === 0) {
    box.replaceChildren();
    els = new Map();
    tr = { key: transcriptKey(), n: data.items.length, day: '', burst: null, badges: new Map(), count: 0 };
    const vis = data.items.filter(visible);
    const hidden = Math.max(0, vis.length - ui.limit);
    if (hidden) box.append(earlier(hidden));
    for (const it of vis.slice(hidden)) addItem(box, it);
    if (!tr.count) {
      box.append(note(data.link === 'live' ? (ui.search ? 'no message has this text' : 'no messages yet') : 'waiting for the hub'));
    }
    return;
  }
  for (; tr.n < data.items.length; tr.n++) {
    const it = data.items[tr.n];
    if (visible(it)) addItem(box, it);
  }
}

function addItem(box, it) {
  tr.count++;
  const d = day(it.at);
  if (d !== tr.day) {
    tr.day = d;
    tr.burst = null;
    box.append(el('div', 'day', d));
  }
  if (it.sys && it.sys.board) {
    tr.burst = null;
    const line = el('div', 'boardline');
    const who = (ui.sid === ALL ? it.sid + '/' : '') + it.sys.who;
    line.append(el('time', 'dim', clock(it.at)), el('span', '', '★ ' + who + ' ' + it.sys.text + ' (rev ' + it.seq + ')'));
    if (ui.sid !== ALL) {
      const b = el('button', 'textlink', 'show the board');
      b.type = 'button';
      b.onclick = () => setView('board');
      line.append(b);
    }
    box.append(line);
    return;
  }
  if (it.sys) {
    // A run of system lines is one dim paragraph.
    if (!tr.burst) {
      tr.burst = el('div', 'sys');
      tr.burst.append(el('time', '', clock(it.at)));
      box.append(tr.burst);
    }
    const who = (ui.sid === ALL ? it.sid + '/' : '') + it.sys.who;
    tr.burst.append(el('span', '', '· ' + who + ' ' + it.sys.text));
    return;
  }
  tr.burst = null;
  const m = it.msg;
  const a = msgEl(it);
  const [head, badge] = msgHead(it, true);
  tr.badges.set(m.id, badge);
  a.append(head);
  if (m.reply_to) {
    const p = data.msgs.get(m.reply_to);
    a.append(el('div', 'quote', '↩ #' + m.reply_to + (p ? ' ' + p.msg.from + ': ' + p.msg.text : '')));
    const parent = tr.badges.get(m.reply_to);
    if (parent) parent.textContent = '↳' + data.replies.get(m.reply_to).length;
  }
  a.append(el('div', 'text', m.text));
  box.append(a);
}

// --- The threads ---------------------------------------------------------------------------

function treeMatches(it) {
  if (matches(it.msg)) return true;
  return (data.replies.get(it.msg.id) || []).some(treeMatches);
}

// drawThreads shows the open asks first (who waits for whom), then each conversation as a
// tree of replies.
function drawThreads(box) {
  box.replaceChildren();
  els = new Map();
  box.append(el('h2', '', 'Open asks (' + data.asks.length + ')'));
  if (!data.asks.length) box.append(note('none'));
  for (const q of data.asks) {
    const it = data.msgs.get(q.id);
    if (!it) continue;
    const a = msgEl(it, 'ask');
    const h = el('header');
    h.append(ageEl(q.since, '⏳ '), nameEl(q.from, 'from'), el('span', 'dim', '→'), nameEl(q.to), el('span', 'grow'), el('span', 'dim id', '#' + q.id));
    a.append(h, el('div', 'text', it.msg.text));
    box.append(a);
  }
  box.append(el('h2', '', 'Threads'));
  const roots = data.items.filter((it) => it.msg && msgVisible(it.msg) && !(it.msg.reply_to && data.msgs.has(it.msg.reply_to)) && (!ui.search || treeMatches(it)));
  const hidden = Math.max(0, roots.length - ui.limit);
  if (hidden) box.append(earlier(hidden));
  const walk = (it, into) => {
    const a = msgEl(it);
    a.append(msgHead(it, true)[0], el('div', 'text', it.msg.text));
    into.append(a);
    const kids = data.replies.get(it.msg.id) || [];
    if (!kids.length) return;
    const sub = el('div', 'replies-of');
    for (const k of kids) walk(k, sub);
    into.append(sub);
  };
  for (const it of roots.slice(hidden)) walk(it, box);
  if (!roots.length) box.append(note('no messages yet'));
}

// --- The board -----------------------------------------------------------------------------

function drawBoard(box) {
  box.replaceChildren();
  els = new Map();
  if (ui.sid === ALL) {
    box.append(note('open a session to see its board'));
    return;
  }
  const b = data.board;
  if (!b) {
    box.append(note('no board: coop -l claude starts the lead of a session, and the lead writes the board'));
    return;
  }
  const h = el('h2', 'boardhead');
  const when = el('span', 'dim', ' · ' + stamp(b.at) + ' (');
  when.append(ageEl(b.at, '', ' ago'), ')');
  h.append(el('span', '', 'Board · rev ' + b.rev + ' · lead '), nameEl(b.lead), when);
  box.append(h, el('pre', 'board', b.text));
}

// --- The main pane -------------------------------------------------------------------------

let mainStamp = '';

function drawMain(rebuild) {
  const box = $('main');
  if (ui.view === 'transcript') {
    const was = mainStamp;
    mainStamp = 'transcript';
    drawTranscript(box, rebuild || was !== 'transcript');
    if (ui.follow) box.scrollTop = box.scrollHeight;
    return;
  }
  // The other views are not lists that grow at the end: draw them again when they change.
  const stampNow = ui.view === 'board'
    ? ['board', ui.sid, JSON.stringify(data.board)].join('\n')
    : ['threads', ui.sid, ui.filter, ui.search, ui.limit, data.rev, JSON.stringify(data.asks)].join('\n');
  if (!rebuild && stampNow === mainStamp) return;
  mainStamp = stampNow;
  const top = box.scrollTop;
  if (ui.view === 'board') drawBoard(box);
  else drawThreads(box);
  box.scrollTop = top;
}

// --- The sidebar ---------------------------------------------------------------------------

let sideStamp = '';

function drawSide() {
  const lead = data.board ? data.board.lead : '';
  const online = ui.sid === ALL ? [] : data.agents.filter((a) => a.online);
  const stampNow = JSON.stringify([ui.sid, ui.open, data.sessions, online, lead]);
  if (stampNow === sideStamp) return;
  sideStamp = stampNow;
  const box = $('side');
  box.replaceChildren();
  box.append(el('h2', '', 'Sessions'));
  for (const s of data.sessions) {
    const b = el('button', 'row');
    b.type = 'button';
    if (s.sid === ui.sid) b.classList.add('current');
    if (s.sid === ALL) {
      b.append(el('span', 'dot dim', '∗'), el('span', 'label', 'all traffic'));
      if (s.per_minute) b.append(el('span', 'dim', s.per_minute + '/min'));
    } else {
      b.append(el('span', 'dot ' + (s.online ? 'on' : 'off'), s.online ? '●' : '○'), el('span', 'label', s.sid), el('span', 'dim', String(s.online)));
      if (s.open_asks) b.append(el('span', 'asks', s.open_asks + (s.open_asks > 1 ? ' asks' : ' ask')));
    }
    b.onclick = () => setSession(s.sid);
    box.append(b);
  }
  if (ui.sid === ALL) return;
  box.append(el('h2', '', 'Agents · ' + ui.sid));
  if (!online.length) box.append(note('none in the session now'));
  for (const a of online) {
    const b = el('button', 'row');
    b.type = 'button';
    if (ui.open && ui.open.kind === 'agent' && ui.open.id === a.address) b.classList.add('current');
    // A session can have more than one lead. The writer of the board is a lead too.
    const isLead = a.lead || a.address === lead;
    b.append(el('span', 'dot on', isLead ? '★' : '●'), nameEl(a.address, 'label'), el('span', 'state ' + a.state, a.state));
    if (isLead) b.title = a.address === lead ? 'a lead of the session: it wrote the board' : 'a lead of the session';
    if (a.waiting) b.append(ageEl(a.waiting.since, '⏳'));
    b.onclick = () => openAgent(a.address);
    box.append(b);
  }
}

// --- The detail pane -----------------------------------------------------------------------

let detailStamp = '';

function kv(key, value) {
  const row = el('div', 'kv');
  row.append(el('span', 'dim', key));
  const v = el('span');
  v.append(...[].concat(value));
  row.append(v);
  return row;
}

// agentLink is the address of an agent. A click shows the agent, when the session knows it.
function agentLink(address) {
  const n = nameEl(address);
  if (ui.sid !== ALL && agentOf(address)) {
    n.classList.add('clickable');
    n.onclick = () => openAgent(address);
  }
  return n;
}

function openAgent(address) {
  ui.open = { kind: 'agent', id: address };
  draw(false);
}

function closeDetail() {
  ui.open = null;
  draw(false);
}

function drawDetail(force) {
  const box = $('detail');
  const o = ui.open;
  const stampNow = o ? JSON.stringify([o, data.rev, ui.filter, o.kind === 'agent' ? agentOf(o.id) : null]) : '';
  if (!force && stampNow === detailStamp) return;
  detailStamp = stampNow;
  box.hidden = !o;
  box.replaceChildren();
  if (!o) return;
  const close = el('button', 'close', '×');
  close.type = 'button';
  close.title = 'close (esc)';
  close.onclick = closeDetail;
  box.append(close);
  if (o.kind === 'msg') detailMsg(box, o.id);
  else detailAgent(box, o.id);
}

// detailMsg shows one message whole, what it answers, and its replies.
function detailMsg(box, id) {
  const it = data.msgs.get(id);
  if (!it) {
    box.append(note('message #' + id + ' is not in this session'));
    return;
  }
  const m = it.msg;
  const jump = (to) => {
    const b = el('button', 'textlink', '#' + to);
    b.type = 'button';
    b.onclick = () => openMsg(to, true);
    return b;
  };
  box.append(el('h2', '', 'Message #' + m.id));
  box.append(kv('from', agentLink(m.from)), kv('to', agentLink(m.to)));
  box.append(kv('sent', [stamp(it.at) + ' (', ageEl(it.at, '', ' ago'), ')']));
  if (ui.sid === ALL) box.append(kv('session', it.sid));
  if (m.reply_to) {
    const p = data.msgs.get(m.reply_to);
    box.append(kv('answers', [jump(m.reply_to), p ? ' from ' + p.msg.from + ': ' + p.msg.text : '']));
  }
  box.append(el('div', 'text whole', m.text));
  const replies = data.replies.get(m.id) || [];
  if (!replies.length) return;
  box.append(el('h3', '', 'Replies (' + replies.length + ')'));
  for (const r of replies) {
    const a = el('article', 'reply');
    const h = el('header');
    h.append(jump(r.msg.id), nameEl(r.msg.from, 'from'), el('time', 'dim', clock(r.at)));
    a.append(h, el('div', 'text', r.msg.text));
    box.append(a);
  }
}

// detailAgent shows one agent: its state, where it runs, and its own timeline.
function detailAgent(box, address) {
  const a = agentOf(address);
  if (!a) {
    box.append(note('no agent ' + address + ' in this session'));
    return;
  }
  const h = el('h2');
  h.append(nameEl(a.address), el('span', a.online ? 'dot on' : 'dot off', a.online ? ' ● online' : ' ○ offline'));
  box.append(h);
  const state = [el('span', 'state ' + a.state, a.state)];
  if (a.state_since) state.push(' for ', ageEl(a.state_since));
  box.append(kv('state', state));
  if (a.note) box.append(kv('note', a.note));
  if (a.waiting) {
    const w = a.waiting;
    const text = (w.on ? 'on ' + w.on : 'for any message') + (w.reply_to ? ' (ask #' + w.reply_to + ')' : '') + ' for ';
    box.append(kv('waiting', [text, ageEl(w.since)]));
  }
  box.append(kv('host', a.host || '?'), kv('directory', a.cwd || '?'), kv('client', a.client || '?'));
  box.append(kv('joined', a.joined_at ? [clock(a.joined_at) + ' (', ageEl(a.joined_at, '', ' ago'), ')'] : '?'));
  if (a.left) box.append(kv('left', clock(a.left.at) + ' (' + a.left.reason + ')'));
  box.append(kv('messages', 'sent ' + a.sent));
  const only = el('button', 'action', ui.filter === address ? 'Show the messages of each agent' : 'Show only the messages of this agent');
  only.type = 'button';
  only.onclick = () => {
    ui.filter = ui.filter === address ? '' : address;
    ui.limit = PAGE;
    draw(false);
  };
  box.append(only);

  const mine = data.items.filter((it) => (it.sys ? it.sys.who === address : it.msg.from === address || it.msg.to === address || it.msg.to === 'all'));
  box.append(el('h3', '', 'Timeline'));
  const cut = Math.max(0, mine.length - 200);
  if (cut) box.append(note(cut + ' earlier lines are not shown'));
  for (const it of mine.slice(cut)) {
    const line = el('div', 'tl');
    line.append(el('time', 'dim', clock(it.at)));
    if (it.sys) {
      line.append(el('span', 'dim', it.sys.text));
    } else {
      const m = it.msg;
      const sent = m.from === address;
      const b = el('button', 'textlink', '#' + m.id);
      b.type = 'button';
      b.onclick = () => openMsg(m.id, true);
      line.append(el('span', sent ? 'sent' : 'got', sent ? 'sent' : 'got'), b, el('span', '', (sent ? '→ ' + m.to : '← ' + m.from) + ': ' + m.text));
    }
    box.append(line);
  }
}

// --- The head ------------------------------------------------------------------------------

const linkText = {
  live: 'live',
  connecting: 'connecting to the hub',
  reconnecting: 'connecting to the hub again',
  closed: 'no answer from coop tui --link',
};

function drawHead() {
  const link = $('link');
  link.textContent = linkText[data.link] || data.link;
  link.className = 'link ' + data.link;
  for (const b of $('tabs').children) b.classList.toggle('current', b.dataset.view === ui.view);
  const chip = $('filter');
  chip.hidden = !ui.filter;
  chip.textContent = 'only ' + ui.filter + ' ×';
  $('follow').checked = ui.follow;
  $('follow').parentElement.hidden = ui.view !== 'transcript';
  $('system').parentElement.hidden = ui.view !== 'transcript';
  document.title = 'coop · ' + (ui.sid === ALL ? 'all traffic' : ui.sid);
}

function draw(rebuild) {
  drawHead();
  drawSide();
  drawMain(rebuild);
  drawDetail(false);
}

// --- What the person does ------------------------------------------------------------------

function writeHash() {
  history.replaceState(null, '', '#' + ui.sid + '/' + ui.view);
}

function readHash() {
  const [sid, view] = decodeURIComponent(location.hash.slice(1)).split('/');
  if (sid === ALL || /^[a-z0-9_-]{1,64}$/.test(sid)) ui.sid = sid;
  if (['transcript', 'threads', 'board'].includes(view)) ui.view = view;
}

function setSession(sid) {
  if (sid === ui.sid) return;
  Object.assign(ui, { sid, filter: '', sel: '', open: null, follow: true, limit: PAGE });
  writeHash();
  connect();
}

function setView(view) {
  ui.view = view;
  ui.limit = PAGE;
  writeHash();
  draw(true);
}

function setFollow(on) {
  ui.follow = on;
  $('follow').checked = on;
  if (on && ui.view === 'transcript') $('main').scrollTop = $('main').scrollHeight;
}

// move selects the next (dir 1) or the previous (dir -1) message of the main pane.
function move(dir) {
  const ids = [...$('main').querySelectorAll('[data-id]')].map((e) => e.dataset.id);
  if (!ids.length) return;
  let i = ids.indexOf(ui.sel);
  i = i < 0 ? (dir > 0 ? 0 : ids.length - 1) : Math.min(ids.length - 1, Math.max(0, i + dir));
  select(ids[i], true);
  if (ui.open && ui.open.kind === 'msg') openMsg(ids[i], false);
}

for (const b of $('tabs').children) b.onclick = () => setView(b.dataset.view);

$('filter').onclick = () => {
  ui.filter = '';
  draw(false);
};

$('search').oninput = (e) => {
  ui.search = e.target.value.trim().toLowerCase();
  ui.limit = PAGE;
  draw(false);
};

$('system').onchange = (e) => {
  ui.system = e.target.checked;
  draw(false);
};

$('follow').onchange = (e) => setFollow(e.target.checked);

// A scroll away from the end stops the follow; a scroll to the end starts it again.
$('main').addEventListener('scroll', () => {
  if (ui.view !== 'transcript') return;
  const box = $('main');
  const atEnd = box.scrollHeight - box.scrollTop - box.clientHeight < 30;
  if (atEnd !== ui.follow) {
    ui.follow = atEnd;
    $('follow').checked = atEnd;
  }
}, { passive: true });

document.addEventListener('keydown', (e) => {
  if (e.ctrlKey || e.metaKey || e.altKey) return;
  const typing = e.target.tagName === 'INPUT';
  if (e.key === 'Escape') {
    if (typing) e.target.blur();
    else if (ui.open) closeDetail();
    else if (ui.search || ui.filter) {
      ui.search = ui.filter = '';
      $('search').value = '';
      draw(false);
    }
    return;
  }
  if (typing) return;
  const keys = {
    '1': () => setView('transcript'),
    '2': () => setView('threads'),
    '3': () => setView('board'),
    '/': () => $('search').focus(),
    'j': () => move(1),
    'k': () => move(-1),
    'ArrowDown': () => move(1),
    'ArrowUp': () => move(-1),
    'Enter': () => ui.sel && openMsg(ui.sel, true),
    ' ': () => ui.view === 'transcript' && setFollow(!ui.follow),
    'G': () => setFollow(true),
  };
  if (keys[e.key]) {
    e.preventDefault();
    keys[e.key]();
  }
});

window.addEventListener('hashchange', () => {
  const before = ui.sid;
  readHash();
  if (ui.sid !== before) {
    Object.assign(ui, { filter: '', sel: '', open: null, follow: true, limit: PAGE });
    connect();
  } else {
    draw(true);
  }
});

readHash();
connect();

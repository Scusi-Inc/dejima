'use strict';
/* Dejima mobile client.
 *
 * Deliberately no terminal. Agent panes are PTY streams — ANSI, cursor moves,
 * full-screen repaints — and rendering that on a phone produces SSH in a web
 * page rather than an app. Everything here is built from the structured state
 * the daemon already reports.
 *
 * No framework and no build step: the whole directory is embedded in the
 * daemon binary, so anything needing a toolchain would have to be built and
 * committed, and would rot silently when nobody reran it. */

var POLL_MS = 5000;
var state = { islands: null, overview: null, error: null, lastOk: null };
var timer = null;

/* ---- status --------------------------------------------------------------
 * The same ladder as the TUI's agentStatus(), in the same order, because two
 * clients disagreeing about whether an agent needs you is worse than either
 * being wrong. If that ladder changes, this changes with it. */
function agentStatus(a) {
  var latest = (a.agent_state && a.agent_state.latest) || '';
  if (a.error || latest === 'error')            return { word:'error',      tone:'r', bucket:'trouble' };
  if (a.state === 'exited')                     return { word:'exited',     tone:'r', bucket:'trouble' };
  if (latest === 'waiting-for-input')           return { word:'needs you',  tone:'a', bucket:'blocked' };
  if (a.auth_state === 'missing-provider-auth') return { word:'no model key',tone:'a',bucket:'trouble' };
  if (a.state === 'running' && (a.restarts|0) >= 3)
                                                return { word:'crash loop', tone:'r', bucket:'trouble' };
  if (a.state === 'stopped')                    return { word:'stopped',    tone:'d', bucket:null };
  if (a.state === 'running' && latest === 'task-complete')
                                                return { word:'idle',       tone:'g', bucket:'done' };
  if (a.state === 'running')                    return { word:'working',    tone:'g', bucket:null };
  if (latest === 'task-complete')               return { word:'done',       tone:'g', bucket:'done' };
  return { word:'', tone:'d', bucket:null };
}

function islandTone(isl) {
  var worst = 'd', agents = isl.agents || [];
  for (var i = 0; i < agents.length; i++) {
    var t = agentStatus(agents[i]).tone;
    if (t === 'r') return 'r';
    if (t === 'a') worst = 'a';
    else if (t === 'g' && worst !== 'a') worst = 'g';
  }
  if (isl.state === 'hibernated' || isl.container === 'exited') return 'd';
  return worst;
}

/* ---- formatting ---------------------------------------------------------- */
function bytes(n) {
  if (!n || n < 0) return '—';
  var u = ['B','KiB','MiB','GiB','TiB'], i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (n < 10 && i > 0 ? n.toFixed(1) : Math.round(n)) + ' ' + u[i];
}
function ago(ts) {
  if (!ts) return '';
  var s = Math.max(0, (Date.now() - new Date(ts).getTime()) / 1000);
  if (s < 60) return Math.round(s) + 's';
  if (s < 3600) return Math.round(s / 60) + 'm';
  if (s < 86400) return Math.round(s / 3600) + 'h';
  return Math.round(s / 86400) + 'd';
}
function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
    return { '&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;' }[c];
  });
}
function el(html) { var d = document.createElement('div'); d.innerHTML = html.trim(); return d.firstChild; }

/* ---- data ---------------------------------------------------------------- */
function getJSON(path) {
  return fetch(path, { headers: { 'Accept': 'application/json' }, credentials: 'same-origin' })
    .then(function (r) {
      if (!r.ok) throw new Error(path + ' → HTTP ' + r.status);
      return r.json();
    });
}

function refresh() {
  return Promise.all([getJSON('/v1/islands'), getJSON('/v1/overview')])
    .then(function (res) {
      state.islands = Array.isArray(res[0]) ? res[0] : (res[0].islands || []);
      state.overview = res[1];
      state.error = null;
      state.lastOk = Date.now();
    })
    .catch(function (e) { state.error = e.message || String(e); })
    .then(render);
}

/* ---- views --------------------------------------------------------------- */
function collectAgents() {
  var out = { blocked: [], done: [], trouble: [] };
  (state.islands || []).forEach(function (isl) {
    (isl.agents || []).forEach(function (a) {
      var st = agentStatus(a);
      if (st.bucket) out[st.bucket].push({ isl: isl, agent: a, st: st });
    });
  });
  return out;
}

function agentCard(x) {
  var a = x.agent, name = a.label || a.id;
  var when = ago((a.agent_state && a.agent_state.updated_at) || a.error_at || '');
  return '<div class="card ' + x.st.tone + '">' +
    '<div class="row"><span class="dot ' + x.st.tone + '"></span>' +
    '<span class="who">' + esc(name) + '</span>' +
    '<span class="pill ' + x.st.tone + '">' + esc(x.st.word) + '</span>' +
    '<span class="when">' + esc(when) + '</span></div>' +
    '<div class="sub">' + esc(x.isl.title || x.isl.name) +
      (a.error ? ' · ' + esc(a.error) : ' · ' + esc(a.type || '')) + '</div></div>';
}

function viewNeeds() {
  var b = collectAgents();
  var total = b.blocked.length + b.trouble.length;
  setMeta(total ? total + ' waiting · ' + (state.islands || []).length + ' islands'
                : (state.islands || []).length + ' islands');
  setBadge(total);

  if (!b.blocked.length && !b.done.length && !b.trouble.length) {
    var n = 0;
    (state.islands || []).forEach(function (i) { n += (i.agents || []).length; });
    return '<div class="empty"><b>Nothing needs you</b>' + n + ' agents, none waiting.</div>';
  }
  var h = '';
  if (b.blocked.length) h += '<div class="sectitle">Waiting on a decision</div>' + b.blocked.map(agentCard).join('');
  if (b.trouble.length) h += '<div class="sectitle">Needs attention</div>' + b.trouble.map(agentCard).join('');
  if (b.done.length)    h += '<div class="sectitle">Finished</div>' + b.done.map(agentCard).join('');
  return h;
}

function viewFleet() {
  var list = (state.islands || []).slice();
  var rank = { r:0, a:1, g:2, d:3 };
  list.sort(function (p, q) {
    var d = rank[islandTone(p)] - rank[islandTone(q)];
    return d !== 0 ? d : (p.name || '').localeCompare(q.name || '');
  });
  setMeta(list.length + ' islands');
  if (!list.length) return '<div class="empty"><b>No islands</b>Create one from the TUI.</div>';

  return list.map(function (isl) {
    var tone = islandTone(isl);
    var agents = isl.agents || [];
    var waiting = agents.filter(function (a) { return agentStatus(a).bucket === 'blocked'; }).length;
    var broken = agents.filter(function (a) { return agentStatus(a).bucket === 'trouble'; }).length;
    var s = isl.stats || {}, d = isl.disk || {};
    var bits = [];
    if (s.memory_usage_bytes) bits.push(bytes(s.memory_usage_bytes));
    if (s.cpu_percent != null) bits.push(Math.round(s.cpu_percent) + '% cpu');
    if (d.total_bytes) bits.push(bytes(d.total_bytes) + ' disk');
    var pill = broken  ? '<span class="pill r">' + broken + ' broken</span>'
             : waiting ? '<span class="pill a">' + waiting + ' need you</span>'
             : (isl.state === 'hibernated' ? '<span class="pill t">hibernated</span>' : '');
    return '<div class="card">' +
      '<div class="row"><span class="dot ' + tone + '"></span>' +
      '<span class="who">' + esc(isl.title || isl.name) + '</span>' + pill +
      '<span class="when">' + agents.length + '</span></div>' +
      '<div class="sub mono">' + esc(bits.join(' · ') || isl.container || isl.state || '') + '</div></div>';
  }).join('');
}

function meter(label, used, total, extra) {
  if (!total) return '';
  var pct = Math.min(100, Math.round(used / total * 100));
  var cls = pct >= 90 ? 'bad' : pct >= 80 ? 'warn' : '';
  return '<div class="meter"><div class="lab"><span>' + esc(label) + '</span>' +
    '<span>' + bytes(used) + ' / ' + bytes(total) + '</span></div>' +
    '<div class="track"><i class="' + cls + '" style="width:' + pct + '%"></i></div>' +
    (extra ? '<div class="note">' + esc(extra) + '</div>' : '') + '</div>';
}

function viewAnalytics() {
  var o = state.overview || {};
  setMeta(o.daemon_version ? 'daemon ' + o.daemon_version : '');
  var h = '<div class="sectitle">Host</div>';
  h += meter('Disk', o.disk_used_bytes, o.disk_capacity_bytes,
             o.disk_free_bytes ? bytes(o.disk_free_bytes) + ' free' : '');
  h += meter('Memory', o.memory_usage_bytes, o.memory_limit_bytes);
  h += '<div class="sectitle">Fleet</div>';
  h += '<div class="card"><div class="row"><span class="who">Islands</span>' +
       '<span class="when">' + (o.total_islands || 0) + '</span></div>' +
       '<div class="sub mono">' + (o.running || 0) + ' running · ' +
       (o.hibernated || 0) + ' hibernated · ' + (o.errored || 0) + ' errored</div></div>';
  h += '<div class="card"><div class="row"><span class="who">CPU</span>' +
       '<span class="when">' + Math.round(o.cpu_percent || 0) + '%</span></div>' +
       '<div class="sub">100% is one core</div></div>';

  var byDisk = (state.islands || []).filter(function (i) { return i.disk && i.disk.total_bytes; })
    .sort(function (p, q) { return q.disk.total_bytes - p.disk.total_bytes; }).slice(0, 5);
  if (byDisk.length) {
    h += '<div class="sectitle">Largest islands</div>';
    h += byDisk.map(function (i) {
      return '<div class="card"><div class="row"><span class="who">' + esc(i.title || i.name) +
        '</span><span class="when">' + bytes(i.disk.total_bytes) + '</span></div>' +
        '<div class="sub mono">workspace ' + bytes(i.disk.workspace_bytes) +
        ' · home ' + bytes(i.disk.home_bytes) + '</div></div>';
    }).join('');
  }
  return h;
}

/* ---- shell --------------------------------------------------------------- */
var VIEWS = {
  needs:     { title: 'Needs you', render: viewNeeds },
  fleet:     { title: 'Fleet',     render: viewFleet },
  analytics: { title: 'Analytics', render: viewAnalytics }
};
function currentView() {
  var k = (location.hash || '').replace(/^#/, '');
  return VIEWS[k] ? k : 'needs';
}
function setMeta(t) { document.getElementById('view-meta').textContent = t || ''; }
function setBadge(n) {
  var b = document.getElementById('badge');
  if (n > 0) { b.textContent = n; b.hidden = false; } else { b.hidden = true; }
}

function render() {
  var key = currentView(), v = VIEWS[key];
  document.getElementById('view-title').textContent = v.title;
  Array.prototype.forEach.call(document.querySelectorAll('.nav a'), function (a) {
    a.classList.toggle('on', a.dataset.view === key);
  });

  var main = document.getElementById('main');
  var head = '';
  if (state.error) {
    /* Say which thing failed. A client that reports its own transport trouble
     * as the agent's problem is the failure this fleet has already paid for. */
    head = '<div class="err"><b>Can’t reach the daemon.</b><br>' + esc(state.error) +
      (state.lastOk ? '<br>Last good reading ' + ago(state.lastOk) + ' ago; showing it below.' : '') +
      '</div>';
  }
  if (!state.islands && !state.error) { main.innerHTML = '<div class="loading">loading…</div>'; return; }
  main.innerHTML = head + (state.islands ? v.render() : '');
}

window.addEventListener('hashchange', render);
document.addEventListener('visibilitychange', function () {
  if (document.visibilityState === 'visible') refresh();
});
refresh();
timer = setInterval(function () { if (document.visibilityState === 'visible') refresh(); }, POLL_MS);

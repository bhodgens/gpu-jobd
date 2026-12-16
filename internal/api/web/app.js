// jobd web SPA — vanilla JS, no dependencies, no CDN (offline appliance).
// All server strings go through textContent; innerHTML is never used with data.
"use strict";

// ---------------------------------------------------------------------------
// tiny DOM helpers (createElement + textContent only — XSS-safe by construction)
// ---------------------------------------------------------------------------
function h(tag, opts, children) {
  const el = document.createElement(tag);
  if (opts) {
    if (opts.cls) el.className = opts.cls;
    if (opts.text !== undefined && opts.text !== null) el.textContent = String(opts.text);
    if (opts.title) el.title = opts.title;
    if (opts.attrs) for (const k in opts.attrs) el.setAttribute(k, opts.attrs[k]);
    if (opts.on) for (const k in opts.on) el.addEventListener(k, opts.on[k]);
  }
  if (children) for (const c of children) if (c) el.appendChild(c);
  return el;
}
function $(sel) { return document.querySelector(sel); }

// ---------------------------------------------------------------------------
// formatting
// ---------------------------------------------------------------------------
function fmtTime(unix) {
  if (unix === null || unix === undefined) return "—";
  const d = new Date(unix * 1000);
  return d.toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });
}
function fmtDur(s) {
  if (s === null || s === undefined) return "—";
  s = Math.round(s);
  if (s < 60) return s + "s";
  if (s < 3600) return Math.floor(s / 60) + "m" + (s % 60 ? " " + (s % 60) + "s" : "");
  return Math.floor(s / 3600) + "h" + (Math.floor((s % 3600) / 60) ? " " + Math.floor((s % 3600) / 60) + "m" : "");
}
function fmtMB(mb) {
  if (mb === null || mb === undefined) return "—";
  if (mb >= 1024) return (mb / 1024).toFixed(1).replace(/\.0$/, "") + "G";
  return mb + "M";
}
// "45m" / "2h" / "3600s" / "1h30m" -> seconds; "" / null -> null; NaN -> undefined (invalid)
function parseDur(str) {
  str = (str || "").trim();
  if (!str) return null;
  if (/^\d+$/.test(str)) return parseInt(str, 10); // bare number = seconds
  if (!/^(\d+[hms])+$/.test(str)) return undefined;
  let total = 0;
  for (const m of str.matchAll(/(\d+)([hms])/g)) {
    total += parseInt(m[1], 10) * { h: 3600, m: 60, s: 1 }[m[2]];
  }
  return total;
}
function shortModel(model) {
  if (!model) return "";
  return String(model).replace(/^NVIDIA\s+/i, "").replace(/^AMD\s+/i, "").slice(0, 14);
}

// ---------------------------------------------------------------------------
// toasts
// ---------------------------------------------------------------------------
let toastRoot;
function toast(msg, kind) {
  const t = h("div", { cls: "toast " + (kind || "info"), text: msg });
  toastRoot.appendChild(t);
  setTimeout(() => { t.classList.add("fade"); setTimeout(() => t.remove(), 400); }, 6000);
}

// ---------------------------------------------------------------------------
// API layer
// ---------------------------------------------------------------------------
async function api(path, opts) {
  opts = opts || {};
  let resp;
  try {
    resp = await fetch("/web/api" + path, Object.assign({
      method: opts.method || "GET",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
    }, opts.body ? { body: JSON.stringify(opts.body) } : {}));
  } catch (e) {
    throw new Error("network error: " + e.message);
  }
  if (resp.status === 401) { showLogin(); throw new Error("unauthorized"); }
  let data = null;
  const text = await resp.text();
  if (text) { try { data = JSON.parse(text); } catch (e) { data = { error: text.slice(0, 200) }; } }
  if (!resp.ok) {
    const msg = (data && data.error) ? data.error : ("HTTP " + resp.status);
    const err = new Error(msg);
    err.status = resp.status;
    err.data = data;
    throw err;
  }
  return data;
}

// every mutating call goes through here: confirm() shows the exact POST body
async function mutate(path, body, okMsg) {
  const summary = "POST /web/api" + path + "\n\n" + JSON.stringify(body, null, 2);
  if (!window.confirm("Confirm operation:\n\n" + summary)) return null;
  try {
    const data = await api(path, { method: "POST", body });
    toast(okMsg || (path + " ok"), "ok");
    refreshSoon();
    return data;
  } catch (e) {
    if (e.message !== "unauthorized") toast(e.message, "err");
    return null;
  }
}

// ---------------------------------------------------------------------------
// auth
// ---------------------------------------------------------------------------
function showLogin() {
  stopPolling();
  $("#app").classList.add("hidden");
  $("#login").classList.remove("hidden");
}
function showApp() {
  $("#login").classList.add("hidden");
  $("#app").classList.remove("hidden");
  startPolling();
  refreshAll();
}
async function doLogin(user, pass) {
  let resp;
  try {
    resp = await fetch("/login", {
      method: "POST", credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ user, pass }),
    });
  } catch (e) { toast("network error: " + e.message, "err"); return false; }
  if (resp.ok) { $("#login-error").textContent = ""; showApp(); return true; }
  let msg = "invalid credentials";
  try { const j = await resp.json(); if (j.error) msg = j.error; } catch (e) {}
  $("#login-error").textContent = msg;
  return false;
}
async function doLogout() {
  try { await fetch("/logout", { method: "POST", credentials: "same-origin" }); } catch (e) {}
  showLogin();
}

// ---------------------------------------------------------------------------
// app state
// ---------------------------------------------------------------------------
const state = {
  devices: [],
  jobs: [],
  hosts: [],
  selectedExt: null,      // null = all-jobs view
  refreshMs: 30000,
  timer: null,
  estimates: {},          // jobId -> {position}
  estInflight: new Set(),
  // Server-side fence/lease lists (GET /v1/fences, GET /v1/leases — frozen
  // contract). When the broker supports them, the panels render ALL fences and
  // leases (including externally-created ones) with full management. When an
  // old broker 404s the route, we fall back to the session-tracked lists below
  // and toast a one-time note.
  fences: [],             // server rows: [{id,device_ids,reason,actor,created_at,until,cleared_at,state}]
  fencesFromServer: false,
  fenceFallbackNoted: false,
  fenceIds: {},           // fallback: ext_id -> [{id, reason}] created this session
  leases: [],             // server rows: [{id,holder,device_ids,tags,acquired_at,released_at,expires_at,state}]
  leasesFromServer: false,
  leaseFallbackNoted: false,
  leaseIds: [],           // fallback: [{id, holder, device_ids, expires_at}] acquired this session
  panel: null,            // open overlay name: null | 'hosts' | 'leases' | 'fences'
};

// ---------------------------------------------------------------------------
// fence/lease server fetch with 404 fallback to session tracking
// ---------------------------------------------------------------------------
async function fetchServerFences() {
  try {
    const f = await api("/v1/fences");
    if (Array.isArray(f)) {
      state.fences = f;
      state.fencesFromServer = true;
      refreshPanelQuiet();
      return;
    }
    state.fencesFromServer = false;
  } catch (e) {
    state.fencesFromServer = false;
  }
  if (!state.fenceFallbackNoted && state.panel === "fences") {
    state.fenceFallbackNoted = true;
    toast("GET /v1/fences unsupported by this broker — showing only fences created in this browser session", "info");
  }
}
async function fetchServerLeases() {
  try {
    const l = await api("/v1/leases");
    if (Array.isArray(l)) {
      state.leases = l;
      state.leasesFromServer = true;
      refreshPanelQuiet();
      return;
    }
    state.leasesFromServer = false;
  } catch (e) {
    state.leasesFromServer = false;
  }
  if (!state.leaseFallbackNoted && state.panel === "leases") {
    state.leaseFallbackNoted = true;
    toast("GET /v1/leases unsupported by this broker — showing only leases acquired in this browser session", "info");
  }
}
// flat fence rows for this device: server list when available, else session list
function fencesForDevice(ext) {
  if (state.fencesFromServer) return state.fences.filter(f => (f.device_ids || []).includes(ext));
  const rows = [];
  for (const fr of (state.fenceIds[ext] || [])) {
    rows.push({ id: fr.id, device_ids: [ext], reason: fr.reason, state: "active", session_only: true });
  }
  return rows;
}
function sessionLeaseRows() {
  if (state.leasesFromServer) return state.leases;
  return state.leaseIds.map(l => ({
    id: l.id, holder: l.holder, device_ids: l.device_ids,
    expires_at: l.expires_at, state: "held", session_only: true,
  }));
}
function isFenceActive(f) {
  if (f.cleared_at) return false;
  const s = f.state || "active";
  return s === "active";
}

function deviceByExt(ext) { return state.devices.find(d => d.ext_id === ext) || null; }
function hostName(hostId) {
  const hs = state.hosts.find(x => x.id === hostId);
  return hs ? hs.name : ("host#" + hostId);
}

// ---------------------------------------------------------------------------
// polling
// ---------------------------------------------------------------------------
async function refreshAll(quiet) {
  try {
    const [devs, jobs] = await Promise.all([
      api("/v1/devices"),
      api("/v1/jobs"),
    ]);
    let hosts = state.hosts;
    try { hosts = await api("/v1/hosts"); } catch (e) { /* hosts panel refetches */ }
    state.devices = Array.isArray(devs) ? devs : [];
    state.jobs = Array.isArray(jobs) ? jobs : [];
    state.hosts = Array.isArray(hosts) ? hosts : [];
    // fence/lease server lists (404 on an old broker -> keep session lists;
    // fetchServer* swallow the error and only toast when a panel is open)
    fetchServerFences();
    fetchServerLeases();
    // an ext_id in the hash that no longer exists falls back to all-jobs
    if (state.selectedExt && !deviceByExt(state.selectedExt)) setSelected(null, true);
    renderSidebar();
    renderPanel();
    $("#conn-state").textContent = "live · " + new Date().toLocaleTimeString();
  } catch (e) {
    if (e.message !== "unauthorized" && !quiet) toast("refresh: " + e.message, "err");
  }
}
let refreshTimer = null;
function startPolling() {
  stopPolling();
  if (state.refreshMs > 0) {
    refreshTimer = setInterval(() => {
      if (!document.hidden) refreshAll(true);
    }, state.refreshMs);
  }
}
function stopPolling() {
  if (refreshTimer) { clearInterval(refreshTimer); refreshTimer = null; }
}
function refreshSoon() {
  // lightweight: re-pull jobs/devices after a mutation, keep the UI in sync
  if (!document.hidden) refreshAll(true);
}
document.addEventListener("visibilitychange", () => {
  if (!document.hidden && !$("#app").classList.contains("hidden")) refreshAll(true);
});

// ---------------------------------------------------------------------------
// sidebar: one tab per device, grouped by host
// ---------------------------------------------------------------------------
function deviceStateClass(d) {
  if (d.probe_stale || d.state === "stale") return "stale";
  if (d.foreign_occupied) return "foreign";
  if (d.fenced) return "fenced";
  return "ok";
}
function renderSidebar() {
  const root = $("#device-tabs");
  root.textContent = "";
  // group by host_id, stable order
  const byHost = new Map();
  for (const d of state.devices) {
    if (!byHost.has(d.host_id)) byHost.set(d.host_id, []);
    byHost.get(d.host_id).push(d);
  }
  if (byHost.size === 0) {
    root.appendChild(h("div", { cls: "empty", text: "no devices registered" }));
  }
  for (const [hostId, devs] of byHost) {
    root.appendChild(h("div", { cls: "host-head", text: hostName(hostId) }));
    for (const d of devs) {
      const cls = deviceStateClass(d);
      const bar = h("div", { cls: "vram-bar" });
      if (d.vram_total_mb) {
        const pct = Math.max(0, Math.min(100, Math.round(100 * (d.vram_free_mb || 0) / d.vram_total_mb)));
        bar.appendChild(h("div", { cls: "vram-fill", title: "free " + pct + "%" }));
        bar.firstChild.style.width = pct + "%";
      }
      const tab = h("button", {
        cls: "dev-tab" + (d.ext_id === state.selectedExt ? " active" : "") + " st-" + cls,
        title: d.ext_id + " · " + (d.model || "") + " · state " + d.state,
        on: { click: () => setSelected(d.ext_id) },
      }, [
        h("span", { cls: "dot" }),
        h("span", { cls: "dev-name", text: d.ext_id }),
        h("span", { cls: "dev-model", text: shortModel(d.model) }),
        bar,
        h("span", { cls: "dev-vram num", text: fmtMB(d.vram_free_mb) + "/" + fmtMB(d.vram_total_mb) }),
      ]);
      root.appendChild(tab);
    }
  }
  $("#btn-all").classList.toggle("active", state.selectedExt === null && state.panel === null);
}

function setSelected(ext, skipHash) {
  state.selectedExt = ext;
  state.panel = null;
  state.estimates = {};
  state.estInflight.clear();
  if (!skipHash) {
    location.hash = ext ? ("#device/" + encodeURIComponent(ext)) : "#all";
  }
  renderSidebar();
  renderPanel();
}
function readHash() {
  const m = location.hash.match(/^#device\/(.+)$/);
  state.selectedExt = m ? decodeURIComponent(m[1]) : null;
}
window.addEventListener("hashchange", () => { readHash(); renderSidebar(); renderPanel(); });

// ---------------------------------------------------------------------------
// panel routing: all-jobs | device queue | hosts | leases | fences
// ---------------------------------------------------------------------------
const panelEl = () => $("#panel");
function openPanel(name) {
  state.panel = name;
  state.selectedExt = null;
  location.hash = "#all";
  renderSidebar();
  renderPanel();
  // refresh the server list for the panel we just opened (so the fallback
  // toast note fires immediately if the broker lacks the route)
  if (name === "fences") fetchServerFences();
  if (name === "leases") fetchServerLeases();
}
function renderPanel() {
  const root = panelEl();
  root.textContent = "";
  if (state.panel === "hosts") return renderHostsPanel(root);
  if (state.panel === "leases") return renderLeasesPanel(root);
  if (state.panel === "fences") return renderFencesPanel(root);
  if (state.selectedExt) return renderDeviceQueue(root, state.selectedExt);
  return renderAllJobs(root);
}

// ---------------------------------------------------------------------------
// job row rendering (shared by device queue + all-jobs views)
// ---------------------------------------------------------------------------
const ICONS = {
  deadline: "⏱", stall: "🛡", cleanup: "🧹", notify: "🔔",
};
function stateBadge(stateName) {
  const cls = {
    queued: "b-queued", running: "b-running", done: "b-done", failed: "b-failed",
    canceled: "b-canceled", timed_out: "b-timedout", admitted: "b-admitted",
    preempted: "b-preempted", canceling: "b-canceled",
  }[stateName] || "b-queued";
  return h("span", { cls: "badge " + cls, text: stateName || "?" });
}
function jobRow(job, opts) {
  opts = opts || {};
  const cmdFull = (job.command || []).join(" ");
  const row = h("tr", { cls: "jobrow" });

  // id + position badge (from estimate, capped at 25 visible rows)
  const idCell = h("td", { cls: "mono" }, [
    h("span", { cls: "jid", text: "#" + job.id }),
    opts.showPos ? posBadge(job) : null,
  ]);
  row.appendChild(idCell);
  row.appendChild(h("td", { cls: "mono dim", text: job.submitter || "—" }));
  row.appendChild(h("td", { cls: "cmd", title: cmdFull, text: cmdFull.length > 60 ? cmdFull.slice(0, 60) + "…" : cmdFull }));
  row.appendChild(h("td", {}, [stateBadge(job.state)]));
  row.appendChild(h("td", { cls: "mono dim", text: job.est_duration_s ? fmtDur(job.est_duration_s) : "—" }));

  // flag icons: deadline / stall-after / cleanup-orphans / notify
  const flags = h("td", { cls: "flags" });
  if (job.deadline_s != null) flags.appendChild(h("span", { cls: "flag", title: "deadline " + fmtDur(job.deadline_s), text: ICONS.deadline }));
  if (job.stall_after_s != null) flags.appendChild(h("span", { cls: "flag", title: "stall-after " + fmtDur(job.stall_after_s), text: ICONS.stall }));
  if (job.cleanup_orphans) flags.appendChild(h("span", { cls: "flag", title: "cleanup orphans", text: ICONS.cleanup }));
  if (job.notify_url) flags.appendChild(h("span", { cls: "flag", title: "notify → " + job.notify_url, text: ICONS.notify }));
  row.appendChild(flags);

  row.appendChild(h("td", { cls: "mono dim time", title: "queued " + fmtTime(job.queued_at) + "\nstarted " + fmtTime(job.started_at) + "\nended " + fmtTime(job.ended_at), text: timeSummary(job) }));
  row.appendChild(h("td", { cls: "mono", text: job.exit_code === null || job.exit_code === undefined ? "—" : String(job.exit_code) }));

  // actions
  const acts = h("td", { cls: "acts" });
  acts.appendChild(h("button", { cls: "mini", text: "why", on: { click: () => showWhy(job.id) } }));
  acts.appendChild(h("button", { cls: "mini", text: "logs", on: { click: () => openLogsModal(job.id) } }));
  acts.appendChild(h("button", { cls: "mini", text: "detail", on: { click: () => openDetailModal(job.id) } }));
  if (job.state === "queued") {
    if (opts.onMove) {
      acts.appendChild(h("button", { cls: "mini", text: "▲", title: "move up", on: { click: () => opts.onMove(job, -1) } }));
      acts.appendChild(h("button", { cls: "mini", text: "▼", title: "move down", on: { click: () => opts.onMove(job, +1) } }));
    }
    acts.appendChild(h("button", { cls: "mini danger", text: "cancel", on: { click: () => mutate("/v1/jobs/" + job.id + "/cancel", { actor: "web-ui" }, "cancel requested for #" + job.id) } }));
  }
  if (job.state === "running" || job.state === "admitted") {
    acts.appendChild(h("button", { cls: "mini", text: "beat", title: "manual heartbeat", on: { click: () => mutate("/v1/jobs/" + job.id + "/beat", { actor: "web-ui" }, "beat for #" + job.id) } }));
    acts.appendChild(h("button", { cls: "mini danger", text: "cancel", on: { click: () => mutate("/v1/jobs/" + job.id + "/cancel", { actor: "web-ui" }, "cancel requested for #" + job.id) } }));
  }
  row.appendChild(acts);
  return row;
}
function timeSummary(job) {
  if (job.started_at) return fmtTime(job.started_at);
  if (job.queued_at) return fmtTime(job.queued_at);
  return fmtTime(job.created_at);
}
function posBadge(job) {
  const est = state.estimates[job.id];
  if (est && est.position !== undefined && est.position !== null) {
    return h("span", { cls: "pos", title: "queue position " + est.position, text: "p" + est.position });
  }
  if (!state.estInflight.has(job.id)) fetchEstimate(job.id);
  return h("span", { cls: "pos dim", text: "…" });
}
async function fetchEstimate(id) {
  state.estInflight.add(id);
  try {
    const est = await api("/v1/jobs/" + id + "/estimate");
    state.estimates[id] = est;
    state.estInflight.delete(id);
    if (!document.hidden) refreshPanelQuiet();
  } catch (e) {
    state.estimates[id] = { position: null };
    state.estInflight.delete(id);
    refreshPanelQuiet();
  }
}
// re-render rows without a full data refresh (estimate badges arriving)
let panelRenderQueued = false;
function refreshPanelQuiet() {
  if (panelRenderQueued) return;
  panelRenderQueued = true;
  requestAnimationFrame(() => { panelRenderQueued = false; renderPanel(); });
}

function jobTable(jobs, opts) {
  const table = h("table", { cls: "jobs" });
  const thead = h("tr", {}, [
    h("th", { text: "id" }), h("th", { text: "submitter" }), h("th", { text: "command" }),
    h("th", { text: "state" }), h("th", { text: "est" }), h("th", { text: "flags" }),
    h("th", { text: "time" }), h("th", { text: "exit" }), h("th", { text: "actions" }),
  ]);
  table.appendChild(h("thead", {}, [thead]));
  const tbody = h("tbody");
  for (const j of jobs) tbody.appendChild(jobRow(j, opts));
  table.appendChild(tbody);
  return table;
}

// ---------------------------------------------------------------------------
// device queue view
// ---------------------------------------------------------------------------
function renderDeviceQueue(root, ext) {
  const dev = deviceByExt(ext);
  const head = h("div", { cls: "panel-head" }, [
    h("h2", { text: ext }),
    dev ? h("span", { cls: "dim", text: (dev.model || "") + " · " + dev.kind + " · " + fmtMB(dev.vram_free_mb) + "/" + fmtMB(dev.vram_total_mb) + " free · " + dev.state }) : null,
    h("span", { cls: "spacer" }),
    h("button", { cls: "mini", text: "Configure / Fence", on: { click: () => openDeviceConfigModal(ext) } }),
  ]);
  root.appendChild(head);

  // policy-relevant probe data (what block/fit decisions key off in the broker)
  if (dev && (dev.foreign_occupied || dev.foreign_pids || dev.probe_stale)) {
    const bits = [];
    if (dev.foreign_occupied) bits.push("foreign occupancy: " + (dev.foreign_pids || "pids unknown"));
    if (dev.probe_stale) bits.push("probe STALE — fit policy will refuse until a fresh probe lands");
    if (bits.length) root.appendChild(h("div", { cls: "dev-notice", text: bits.join(" · ") }));
  }

  if (!dev) {
    root.appendChild(h("div", { cls: "empty", text: "device not found (it may have been removed)" }));
  }

  const onDevice = state.jobs.filter(j =>
    (j.state === "running" || j.state === "admitted") &&
    Array.isArray(j.device_ids) && j.device_ids.includes(ext));
  // queued jobs already pinned/allocated onto this device
  const queuedOnDevice = state.jobs.filter(j =>
    j.state === "queued" && Array.isArray(j.device_ids) && j.device_ids.includes(ext));
  // general queue backlog: queued jobs, sorted by queued_at
  const queued = state.jobs
    .filter(j => j.state === "queued")
    .sort((a, b) => (a.queued_at || 0) - (b.queued_at || 0) || a.id - b.id);

  // move up/down = 1-based position within the job's own queue
  const onMove = (job, delta) => {
    const queueJobs = queued.filter(j => j.queue === job.queue);
    const idx = queueJobs.findIndex(j => j.id === job.id);
    if (idx < 0) { toast("job not found in queued list — refresh", "err"); return; }
    const pos = idx + 1 + delta;
    if (pos < 1) { toast("already at head of queue", "info"); return; }
    mutate("/v1/jobs/" + job.id + "/move", { position: pos, actor: "web-ui" },
      "#" + job.id + " → position " + pos + " in queue " + job.queue);
  };

  if (onDevice.length || queuedOnDevice.length) {
    root.appendChild(h("h3", { cls: "sec", text: "ON DEVICE" }));
    root.appendChild(jobTable(onDevice.concat(queuedOnDevice), { onMove, showPos: false }));
  }

  root.appendChild(h("h3", { cls: "sec", text: "QUEUE (queued, by queued_at)" }));
  if (queued.length === 0) {
    root.appendChild(h("div", { cls: "empty", text: "nothing queued" }));
  } else {
    // position badges via /estimate on the first 25 visible rows only
    root.appendChild(jobTable(queued.slice(0, 25), { onMove, showPos: true }));
    if (queued.length > 25) {
      root.appendChild(h("div", { cls: "dim", text: "+ " + (queued.length - 25) + " more queued jobs (estimates capped at 25 rows)" }));
    }
  }
}

// ---------------------------------------------------------------------------
// all-jobs view (no device selected)
// ---------------------------------------------------------------------------
function renderAllJobs(root) {
  const head = h("div", { cls: "panel-head" }, [
    h("h2", { text: "All jobs" }),
    h("span", { cls: "spacer" }),
  ]);
  root.appendChild(head);

  const saved = state.allFilters || { state: "", queue: "" };
  const stateSel = h("select", {
    on: { change: (e) => { state.allFilters = { state: e.target.value, queue: stateSel2.value }; renderPanel(); } },
  });
  const statesSeen = [...new Set(state.jobs.map(j => j.state))].sort();
  stateSel.appendChild(h("option", { attrs: { value: "" }, text: "state: all" }));
  for (const s of statesSeen) stateSel.appendChild(h("option", { attrs: { value: s }, text: s }));
  stateSel.value = saved.state;
  const stateSel2 = stateSel;

  const queueSel = h("select", {
    on: { change: (e) => { state.allFilters = { state: stateSel2.value, queue: e.target.value }; renderPanel(); } },
  });
  const queuesSeen = [...new Set(state.jobs.map(j => j.queue))].sort();
  queueSel.appendChild(h("option", { attrs: { value: "" }, text: "queue: all" }));
  for (const q of queuesSeen) queueSel.appendChild(h("option", { attrs: { value: q }, text: q }));
  queueSel.value = saved.queue;

  const filters = h("div", { cls: "filters" }, [stateSel, queueSel,
    h("span", { cls: "dim", text: state.jobs.length + " jobs total" })]);
  root.appendChild(filters);

  const filtered = state.jobs.filter(j =>
    (!saved.state || j.state === saved.state) && (!saved.queue || j.queue === saved.queue))
    .sort((a, b) => (a.queued_at || 0) - (b.queued_at || 0) || a.id - b.id);

  const onMove = (job, delta) => {
    const queueJobs = filtered.filter(j => j.state === "queued" && j.queue === job.queue);
    const idx = queueJobs.findIndex(j => j.id === job.id);
    if (idx < 0) { toast("only queued jobs can be moved", "err"); return; }
    const pos = idx + 1 + delta;
    if (pos < 1) { toast("already at head of queue", "info"); return; }
    mutate("/v1/jobs/" + job.id + "/move", { position: pos, actor: "web-ui" },
      "#" + job.id + " → position " + pos + " in queue " + job.queue);
  };
  root.appendChild(jobTable(filtered, { onMove, showPos: false }));
}

// ---------------------------------------------------------------------------
// why (inline toast + alert-style detail)
// ---------------------------------------------------------------------------
async function showWhy(id) {
  try {
    const w = await api("/v1/jobs/" + id + "/why");
    openModal(h("div", {}, [
      h("h3", { text: "why #" + id }),
      h("div", { cls: "why-reason", text: w.reason || "(no reason)" }),
      h("pre", { cls: "why-detail", text: w.detail || "" }),
    ]));
  } catch (e) { if (e.message !== "unauthorized") toast("why: " + e.message, "err"); }
}

// ---------------------------------------------------------------------------
// logs modal — tail via GET logs?offset, appended every 3s while open
// ---------------------------------------------------------------------------
let logsTimer = null;
function openLogsModal(id) {
  closeLogs();
  const pre = h("pre", { cls: "logs mono" });
  const status = h("span", { cls: "dim", text: "following…" });
  openModal(h("div", { cls: "logs-wrap" }, [
    h("div", { cls: "modal-head" }, [h("h3", { text: "logs #" + id }), status]),
    pre,
  ]), () => closeLogs());
  let offset = 0;
  let closed = false;
  logsCloser = () => { closed = true; if (logsTimer) { clearInterval(logsTimer); logsTimer = null; } };
  const pull = async () => {
    if (closed || document.hidden) return;
    try {
      const r = await api("/v1/jobs/" + id + "/logs?offset=" + offset);
      if (closed) return;
      if (r.data) {
        pre.appendChild(document.createTextNode(r.data));
        pre.scrollTop = pre.scrollHeight;
      }
      if (typeof r.offset === "number") offset = r.offset;
      status.textContent = "following… offset " + offset;
    } catch (e) {
      if (!closed && e.message !== "unauthorized") status.textContent = "log error: " + e.message;
    }
  };
  pull();
  logsTimer = setInterval(pull, 3000);
}
let logsCloser = null;
function closeLogs() { if (logsCloser) { logsCloser(); logsCloser = null; } }

// ---------------------------------------------------------------------------
// status detail modal — events timeline from GET /v1/jobs/{id}
// ---------------------------------------------------------------------------
async function openDetailModal(id) {
  let job;
  try { job = await api("/v1/jobs/" + id); }
  catch (e) { if (e.message !== "unauthorized") toast("detail: " + e.message, "err"); return; }
  const fields = [
    ["queue", job.queue], ["state", job.state], ["submitter", job.submitter],
    ["priority", job.priority], ["host", job.host_id ? hostName(job.host_id) : "—"],
    ["devices", (job.device_ids || []).join(", ") || "—"],
    ["command", (job.command || []).join(" ")],
    ["pid", job.remote_pid], ["log_path", job.log_path],
    ["exit_code", job.exit_code], ["signature", job.signature],
    ["idempotency", job.idempotency_key],
    ["queued", fmtTime(job.queued_at)], ["started", fmtTime(job.started_at)],
    ["ended", fmtTime(job.ended_at)], ["last_beat", fmtTime(job.last_beat_at)],
    ["est", job.est_duration_s ? fmtDur(job.est_duration_s) : "—"],
    ["deadline", job.deadline_s ? fmtDur(job.deadline_s) : "—"],
    ["stall_after", job.stall_after_s ? fmtDur(job.stall_after_s) : "—"],
    ["not_before", fmtTime(job.not_before)], ["depends_on", job.depends_on],
    ["may_preempt_tags", (job.may_preempt_tags || []).join(", ") || "—"],
    ["requirements", job.requirements ? JSON.stringify(job.requirements) : "—"],
  ];
  const kv = h("div", { cls: "kv" });
  for (const [k, v] of fields) {
    if (v === null || v === undefined || v === "") continue;
    kv.appendChild(h("div", { cls: "kvrow" }, [
      h("span", { cls: "k", text: k }), h("span", { cls: "v mono", text: String(v) }),
    ]));
  }
  const evs = Array.isArray(job.events) ? job.events : [];
  const timeline = h("div", { cls: "timeline" }, evs.map(ev =>
    h("div", { cls: "ev" }, [
      h("span", { cls: "ev-ts mono dim", text: fmtTime(ev.ts) }),
      h("span", { cls: "ev-type", text: ev.type }),
      h("span", { cls: "ev-actor dim", text: ev.actor || "" }),
      ev.detail ? h("span", { cls: "ev-detail dim", text: JSON.stringify(ev.detail) }) : null,
    ])));
  openModal(h("div", {}, [
    h("h3", { text: "job #" + id }),
    kv,
    h("h4", { cls: "sec", text: "events" }),
    evs.length ? timeline : h("div", { cls: "dim", text: "no events" }),
  ]));
}

// ---------------------------------------------------------------------------
// modal plumbing
// ---------------------------------------------------------------------------
let modalRoot;
function openModal(contentEl, onClose) {
  modalRoot.textContent = "";
  modalRoot.classList.remove("hidden");
  const box = h("div", { cls: "modal" }, [
    h("button", { cls: "modal-x", text: "✕", on: { click: close } }),
    contentEl,
  ]);
  const backdrop = h("div", { cls: "backdrop", on: {
    click: (e) => { if (e.target === backdrop) close(); },
  } }, [box]);
  modalRoot.appendChild(backdrop);
  function close() {
    modalRoot.classList.add("hidden");
    modalRoot.textContent = "";
    if (onClose) onClose();
  }
  modalRoot._close = close;
}
function closeTopModal() {
  if (!modalRoot.classList.contains("hidden") && modalRoot._close) modalRoot._close();
}
document.addEventListener("keydown", (e) => { if (e.key === "Escape") closeTopModal(); });

// ---------------------------------------------------------------------------
// submit modal
// ---------------------------------------------------------------------------
function openSubmitModal() {
  const f = (id, label, type, ph) => {
    const input = h("input", { cls: "fld", attrs: { id: "sub-" + id, type: type || "text" }, title: ph || "" });
    return { input, wrap: h("label", { cls: "frow" }, [h("span", { cls: "flab", text: label }), input]) };
  };
  const queue = f("queue", "queue *"); queue.input.value = "gpu";
  const submitter = f("submitter", "submitter");
  const cmd = h("textarea", { cls: "fld mono", attrs: { id: "sub-cmd", rows: "3", placeholder: "/usr/bin/python train.py --epochs 3" } });
  const cmdWrap = h("label", { cls: "frow" }, [h("span", { cls: "flab", text: "command * (spaces → argv)" }), cmd,
    h("div", { cls: "fwarn", id: "sub-cmd-warn" })]);
  const gpus = f("gpus", "gpus", "number"); gpus.input.value = "1";
  const vram = f("vram", "vram each (MB)", "number");
  const mem = f("mem", "mem (MB)", "number");
  const cpus = f("cpus", "cpus", "number");
  const tags = f("tags", "tags (csv)");
  const hostpin = f("host_pin", "host_pin");
  // requirements.runtime (brief M): '' = any GPU runtime; otherwise the
  // scheduler only places the job on devices whose probe runtime matches.
  const runtime = h("select", { cls: "fld" }, [
    h("option", { attrs: { value: "" }, text: "any — no GPU runtime constraint" }),
    h("option", { attrs: { value: "cuda" }, text: "cuda — only NVIDIA/cuda cards" }),
    h("option", { attrs: { value: "rocm" }, text: "rocm — only AMD/rocm cards" }),
    h("option", { attrs: { value: "none" }, text: "none — only devices reported with runtime none" }),
  ]);
  runtime.value = "";
  const runtimeWrap = h("label", { cls: "frow" }, [h("span", { cls: "flab", text: "runtime" }), runtime]);
  // Capability targeting (brief O): prefer these over ordinal device
  // pins — device keys are probe-order and renumber after hardware changes.
  const model = f("model", "model (e.g. 3090, v100)");
  model.input.placeholder = "GPU model substring, case-insensitive";
  const arch = f("arch", "arch (e.g. sm_70, gfx1201)");
  arch.input.placeholder = "compute architecture; unknown-model cards never match";
  const est = f("est", "est (45m/2h/3600s)");
  const deadline = f("deadline", "deadline (dur)");
  const stall = f("stall", "stall-after (dur)");
  const notBefore = f("not_before", "not before", "datetime-local");
  const depends = f("depends_on", "depends_on job id", "number");
  const prio = h("select", { cls: "fld" }, ["low", "normal", "high"].map(p =>
    h("option", { attrs: { value: p }, text: p })));
  prio.value = "normal";
  const prioWrap = h("label", { cls: "frow" }, [h("span", { cls: "flab", text: "priority" }), prio]);
  const preTags = f("preempt", "may_preempt_tags (csv)");
  const notify = f("notify", "notify_url", "text", "webhook URL; empty = broker fleet default (JOBD_NOTIFY_URL), 'none' opts out");
  notify.input.placeholder = "empty = fleet default · 'none' opts out";
  // foreign-work policy (replaces the legacy allow_foreign checkbox; the
  // backend still accepts the boolean for API compat, the SPA no longer sends it).
  // Default is fit since brief R (2026-12-14); block is the explicit opt-out.
  const policy = h("select", { cls: "fld" }, [
    h("option", { attrs: { value: "fit" }, text: "fit — share a foreign-occupied card if live free VRAM minus margin fits (default)" }),
    h("option", { attrs: { value: "block" }, text: "block — refuse cards with foreign processes (opt-out)" }),
    h("option", { attrs: { value: "ignore" }, text: "ignore — skip the foreign check entirely" }),
  ]);
  policy.value = "fit";
  const policyHelp = h("div", { cls: "fhint" });
  const POLICY_HELP = {
    block: "Never placed on a card with unmanaged processes; waits until it is clean.",
    fit: "May share a foreign-occupied card when vram_free − margin ≥ vram_each (fresh probe required).",
    ignore: "Foreign occupancy is ignored — like the old allow_foreign.",
  };
  const updatePolicyHelp = () => { policyHelp.textContent = POLICY_HELP[policy.value]; };
  policy.addEventListener("change", updatePolicyHelp);
  updatePolicyHelp();
  const policyWrap = h("label", { cls: "frow" }, [
    h("span", { cls: "flab", text: "foreign_policy" }), policy, policyHelp,
  ]);
  const fitMargin = f("fit_margin", "fit_margin (MB, policy=fit)", "number");
  fitMargin.input.value = "2048";
  fitMargin.input.title = "headroom kept free beside foreign occupancy; used with policy=fit";
  // cleanup_orphans defaults ON since brief R (2026-12-14): checked means
  // the sweep runs; disable via uncheck (sends an explicit false).
  const cleanup = h("input", { attrs: { type: "checkbox", id: "sub-co", checked: "" } });
  const chkWrap = h("div", { cls: "frow checks" }, [
    h("label", { cls: "chk" }, [cleanup, h("span", { text: "cleanup_orphans (on by default — disable via uncheck)" })]),
  ]);

  // warn live when the command has quote characters (space-splitting loses them)
  cmd.addEventListener("input", () => {
    const warn = $("#sub-cmd-warn");
    if (/["'`]/.test(cmd.value)) {
      warn.textContent = "warning: quotes will be stripped by space-splitting; each token is passed literally";
      warn.classList.add("on");
    } else { warn.textContent = ""; warn.classList.remove("on"); }
  });

  const errEl = h("div", { cls: "form-error", id: "sub-err" });
  const btn = h("button", { cls: "primary wide", text: "Submit", on: { click: submit } });

  const form = h("div", {}, [
    h("h3", { text: "Submit job" }),
    h("div", { cls: "fgrid" }, [
      queue.wrap, submitter.wrap, cmdWrap,
      gpus.wrap, vram.wrap, mem.wrap, cpus.wrap, tags.wrap, hostpin.wrap, runtimeWrap,
      model.wrap, arch.wrap,
      est.wrap, deadline.wrap, stall.wrap, notBefore.wrap, depends.wrap, prioWrap,
      preTags.wrap, notify.wrap, policyWrap, fitMargin.wrap, chkWrap,
    ]),
    errEl, btn,
  ]);
  openModal(form);

  async function submit() {
    errEl.textContent = "";
    const tokens = cmd.value.trim().split(/\s+/).filter(Boolean);
    if (tokens.length === 0) { errEl.textContent = "command is required"; return; }
    const body = {
      queue: queue.input.value.trim() || "gpu",
      command: tokens,
      submitter: submitter.input.value.trim() || "web-ui",
      requirements: {
        gpus: parseInt(gpus.input.value || "0", 10) || 0,
        vram_each_mb: parseInt(vram.input.value || "0", 10) || 0,
        mem_mb: parseInt(mem.input.value || "0", 10) || 0,
        cpus: parseInt(cpus.input.value || "0", 10) || 0,
        tags: csv(tags.input.value),
        host_pin: hostpin.input.value.trim(),
        runtime: runtime.value,
        model: model.input.value.trim(),
        arch: arch.input.value.trim(),
        foreign_policy: policy.value,
        fit_margin_mb: parseInt(fitMargin.input.value || "0", 10) || 0,
      },
      // also echoed top-level: the contract documents them as job fields, and
      // the lenient decoder ignores whichever position the server doesn't read
      foreign_policy: policy.value,
      fit_margin_mb: parseInt(fitMargin.input.value || "0", 10) || 0,
      priority: prio.value,
      cleanup_orphans: cleanup.checked,
    };
    const num = (el, name) => {
      const v = parseDur(el.value);
      if (v === undefined) { errEl.textContent = name + ": bad duration (use 45m / 2h / 3600s)"; return null; }
      if (v !== null) body[name] = v;
      return v;
    };
    if (num(est, "est_duration_s") === null && est.value) return;
    if (num(deadline, "deadline_s") === null && deadline.value) return;
    if (num(stall, "stall_after_s") === null && stall.value) return;
    if (preTags.input.value.trim()) body.may_preempt_tags = csv(preTags.input.value);
    if (notify.input.value.trim()) body.notify_url = notify.input.value.trim();
    if (depends.input.value.trim()) body.depends_on = parseInt(depends.input.value, 10);
    if (notBefore.input.value) {
      const t = new Date(notBefore.input.value).getTime();
      if (!isNaN(t)) body.not_before = Math.floor(t / 1000); // datetime-local is wall-clock local → unix
    }
    if (!window.confirm("Confirm operation:\n\nPOST /web/api/v1/jobs\n\n" + JSON.stringify(body, null, 2))) return;
    btn.disabled = true;
    try {
      const r = await api("/v1/jobs", { method: "POST", body });
      toast("submitted job #" + r.id + (r.duplicate ? " (duplicate)" : ""), "ok");
      closeTopModal();
      refreshSoon();
    } catch (e) {
      if (e.message !== "unauthorized") errEl.textContent = e.message;
    } finally {
      btn.disabled = false;
    }
  }
}
function csv(s) { return (s || "").split(",").map(x => x.trim()).filter(Boolean); }

// ---------------------------------------------------------------------------
// hosts panel (table + register form, 502 shown inline)
// ---------------------------------------------------------------------------
function renderHostsPanel(root) {
  root.appendChild(h("div", { cls: "panel-head" }, [
    h("h2", { text: "Hosts" }),
    h("span", { cls: "spacer" }),
    h("button", { cls: "mini", text: "back", on: { click: () => { state.panel = null; renderSidebar(); renderPanel(); } } }),
  ]));
  // back button simply returns to the all-jobs view
  const table = h("table", { cls: "jobs" }, [
    h("thead", {}, [h("tr", {}, ["id", "name", "ssh_target", "port", "state", "last probe", "tags"].map(t => h("th", { text: t })))]),
    h("tbody", {}, state.hosts.map(hs => h("tr", {}, [
      h("td", { cls: "mono", text: "#" + hs.id }),
      h("td", { text: hs.name }),
      h("td", { cls: "mono", text: hs.ssh_target }),
      h("td", { cls: "mono", text: hs.ssh_port }),
      h("td", {}, stateBadge(hs.state)),
      h("td", { cls: "mono dim", text: fmtTime(hs.last_probe_at) }),
      h("td", { cls: "dim", text: (hs.tags || []).join(", ") }),
    ]))),
  ]);
  root.appendChild(state.hosts.length ? table : h("div", { cls: "empty", text: "no hosts registered" }));

  const name = h("input", { cls: "fld", attrs: { placeholder: "name" } });
  const ssh = h("input", { cls: "fld mono", attrs: { placeholder: "ssh_target (user@host)" } });
  const port = h("input", { cls: "fld", attrs: { type: "number", placeholder: "22" } });
  const tags = h("input", { cls: "fld", attrs: { placeholder: "tags (csv)" } });
  const err = h("div", { cls: "form-error" });
  const go = h("button", { cls: "primary", text: "Register + probe" });
  root.appendChild(h("div", { cls: "reg-form" }, [
    h("h3", { cls: "sec", text: "register host" }),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "name" }), name]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "ssh_target" }), ssh]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "port" }), port]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "tags" }), tags]),
    err, go,
  ]));

  // register+probe: a 502 (probe failure) surfaces inline in err
  go.addEventListener("click", async () => {
    err.textContent = "";
    const body = {
      name: name.value.trim(),
      ssh_target: ssh.value.trim(),
      ssh_port: port.value ? parseInt(port.value, 10) : 22,
      tags: csv(tags.value),
    };
    if (!body.name || !body.ssh_target) { err.textContent = "name and ssh_target required"; return; }
    const summary = "POST /web/api/v1/hosts\n\n" + JSON.stringify(body, null, 2);
    if (!window.confirm("Confirm operation:\n\n" + summary)) return;
    try {
      await api("/v1/hosts", { method: "POST", body });
      toast("host " + body.name + " registered", "ok");
      name.value = ssh.value = tags.value = "";
      refreshSoon();
    } catch (e) {
      if (e.message !== "unauthorized") err.textContent = e.message; // 502 probe fail lands here
    }
  });
}

// ---------------------------------------------------------------------------
// leases panel — GET /v1/leases (server list); 404 -> session-tracked fallback
// ---------------------------------------------------------------------------
function renderLeasesPanel(root) {
  root.appendChild(h("div", { cls: "panel-head" }, [
    h("h2", { text: "Leases" }),
    h("span", { cls: "spacer" }),
    h("button", { cls: "mini", text: "refresh", on: { click: () => fetchServerLeases() } }),
    h("button", { cls: "mini", text: "back", on: { click: () => { state.panel = null; renderSidebar(); renderPanel(); } } }),
  ]));
  if (!state.leasesFromServer) {
    root.appendChild(h("div", { cls: "dim", text:
      "GET /v1/leases unsupported by this broker; only leases acquired in this browser session are listed, and they can be released/renewed by id." }));
  }

  const rows = sessionLeaseRows();
  const table = h("table", { cls: "jobs" }, [
    h("thead", {}, [h("tr", {}, ["id", "holder", "devices", "tags", "acquired", "expires", "state", "actions"].map(t => h("th", { text: t })))]),
    h("tbody", {}, rows.map(l => {
      const acts = h("td", { cls: "acts" });
      if (l.state === "held") {
        acts.appendChild(h("button", { cls: "mini", text: "renew", on: { click: () => mutate("/v1/leases/" + l.id + "/renew", {}, "lease #" + l.id + " renewed") } }));
        acts.appendChild(h("button", { cls: "mini danger", text: "release", on: { click: async () => {
          const r = await mutate("/v1/leases/" + l.id + "/release", { actor: "web-ui" }, "lease #" + l.id + " released");
          if (r) {
            state.leaseIds = state.leaseIds.filter(x => x.id !== l.id);
            fetchServerLeases();
          }
        } } }));
      }
      return h("tr", {}, [
        h("td", { cls: "mono", text: "#" + l.id }),
        h("td", { text: l.holder || "—" }),
        h("td", { cls: "mono dim", text: (l.device_ids || []).join(", ") || "—" }),
        h("td", { cls: "dim", text: (l.tags || []).join(", ") || "—" }),
        h("td", { cls: "mono dim time", text: fmtTime(l.acquired_at) }),
        h("td", { cls: "mono dim time", text: l.expires_at ? fmtTime(l.expires_at) : "no expiry" }),
        h("td", {}, stateBadge(l.state || "held")),
        acts,
      ]);
    })),
  ]);
  root.appendChild(rows.length ? table : h("div", { cls: "empty", text: "no leases" + (state.leasesFromServer ? "" : " acquired this session") }));

  const holder = h("input", { cls: "fld", attrs: { placeholder: "holder" } });
  const devSel = h("select", { cls: "fld" });
  for (const d of state.devices) devSel.appendChild(h("option", { attrs: { value: d.ext_id }, text: d.ext_id }));
  const tags = h("input", { cls: "fld", attrs: { placeholder: "tags (csv, optional)" } });
  const ttl = h("input", { cls: "fld", attrs: { type: "number", placeholder: "ttl seconds (optional)" } });
  const err = h("div", { cls: "form-error" });
  const acquire = h("button", { cls: "primary", text: "Acquire lease", on: { click: async () => {
    err.textContent = "";
    if (!holder.value.trim() || !devSel.value) { err.textContent = "holder and a device are required"; return; }
    const body = { holder: holder.value.trim(), device_ids: [devSel.value] };
    if (csv(tags.value).length) body.tags = csv(tags.value);
    if (ttl.value) body.expires_in_s = parseInt(ttl.value, 10);
    const summary = "POST /web/api/v1/leases\n\n" + JSON.stringify(body, null, 2);
    if (!window.confirm("Confirm operation:\n\n" + summary)) return;
    try {
      const r = await api("/v1/leases", { method: "POST", body });
      // keep the session list warm for old brokers; the server refresh wins when available
      state.leaseIds.push({ id: r.id, holder: body.holder, device_ids: body.device_ids, expires_at: r.expires_at });
      toast("lease #" + r.id + " acquired", "ok");
      await fetchServerLeases();
      renderPanel();
    } catch (e) {
      if (e.message !== "unauthorized") err.textContent = e.message;
    }
  } } });
  root.appendChild(h("div", { cls: "reg-form" }, [
    h("h3", { cls: "sec", text: "acquire" }),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "holder" }), holder]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "device" }), devSel]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "tags" }), tags]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "ttl_s" }), ttl]),
    err, acquire,
  ]));
}

// ---------------------------------------------------------------------------
// fences panel — GET /v1/fences (server list); 404 -> session-tracked fallback
// ---------------------------------------------------------------------------
function renderFencesPanel(root) {
  root.appendChild(h("div", { cls: "panel-head" }, [
    h("h2", { text: "Fences" }),
    h("span", { cls: "spacer" }),
    h("button", { cls: "mini", text: "refresh", on: { click: () => fetchServerFences() } }),
    h("button", { cls: "mini", text: "back", on: { click: () => { state.panel = null; renderSidebar(); renderPanel(); } } }),
  ]));
  if (!state.fencesFromServer) {
    root.appendChild(h("div", { cls: "dim", text:
      "GET /v1/fences unsupported by this broker; only fences created in this browser session are listed, and they can be cleared by id." }));
  }

  // server view: every fence incl. cleared/expired; session view: flattened rows
  const rows = state.fencesFromServer
    ? state.fences
    : Object.keys(state.fenceIds).flatMap(ext => fencesForDevice(ext));

  const table = h("table", { cls: "jobs" }, [
    h("thead", {}, [h("tr", {}, ["id", "devices", "reason", "actor", "created", "until", "cleared", "state", "actions"].map(t => h("th", { text: t })))]),
    h("tbody", {}, rows.map(f => {
      const acts = h("td", { cls: "acts" });
      if (isFenceActive(f)) {
        acts.appendChild(h("button", { cls: "mini danger", text: "clear", on: { click: async () => {
          const r = await mutate("/v1/fences/" + f.id + "/clear", { actor: "web-ui" }, "fence #" + f.id + " cleared");
          if (r) {
            // drop from session tracking too (fallback mode), then re-pull the server list
            for (const ext of Object.keys(state.fenceIds)) {
              state.fenceIds[ext] = state.fenceIds[ext].filter(x => x.id !== f.id);
            }
            await fetchServerFences();
            renderPanel();
          }
        } } }));
      }
      return h("tr", {}, [
        h("td", { cls: "mono", text: "#" + f.id }),
        h("td", { cls: "mono dim", text: (f.device_ids || []).join(", ") || "—" }),
        h("td", { text: f.reason || "—" }),
        h("td", { cls: "mono dim", text: f.actor || "—" }),
        h("td", { cls: "mono dim time", text: fmtTime(f.created_at) }),
        h("td", { cls: "mono dim time", text: fmtTime(f.until) }),
        h("td", { cls: "mono dim time", text: fmtTime(f.cleared_at) }),
        h("td", {}, h("span", { cls: "badge " + (isFenceActive(f) ? "b-timedout" : "b-done"), text: (f.state || "active") })),
        acts,
      ]);
    })),
  ]);
  root.appendChild(rows.length ? table : h("div", { cls: "empty", text: "no fences" + (state.fencesFromServer ? "" : " created this session") }));

  const devSel = h("select", { cls: "fld" });
  for (const d of state.devices) devSel.appendChild(h("option", { attrs: { value: d.ext_id }, text: d.ext_id }));
  const reason = h("input", { cls: "fld", attrs: { placeholder: "reason" } });
  const until = h("input", { cls: "fld", attrs: { type: "text", placeholder: "until (45m/2h or unix s, optional)" } });
  const err = h("div", { cls: "form-error" });
  const setBtn = h("button", { cls: "primary dangerbtn", text: "Set fence", on: { click: async () => {
    err.textContent = "";
    if (!devSel.value) { err.textContent = "pick a device (none registered?)"; return; }
    const body = { device_ids: [devSel.value], reason: reason.value.trim() || "fenced from web UI", actor: "web-ui" };
    const u = until.value.trim();
    if (u) {
      if (/^\d{9,}$/.test(u)) body.until = parseInt(u, 10);
      else {
        const secs = parseDur(u);
        if (!secs) { err.textContent = "until: use 45m/2h/3600s or a unix timestamp"; return; }
        body.until = Math.floor(Date.now() / 1000) + secs;
      }
    }
    const summary = "POST /web/api/v1/fences\n\n" + JSON.stringify(body, null, 2);
    if (!window.confirm("Confirm operation:\n\n" + summary)) return;
    try {
      const r = await api("/v1/fences", { method: "POST", body });
      if (!state.fenceIds[devSel.value]) state.fenceIds[devSel.value] = [];
      state.fenceIds[devSel.value].push({ id: r.id, reason: body.reason });
      toast("fence #" + r.id + " set on " + devSel.value, "ok");
      await fetchServerFences();
      renderPanel();
      refreshSoon();
    } catch (e) { if (e.message !== "unauthorized") err.textContent = e.message; }
  } } });
  root.appendChild(h("div", { cls: "reg-form" }, [
    h("h3", { cls: "sec", text: "set fence" }),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "device" }), devSel]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "reason" }), reason]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "until" }), until]),
    err, setBtn,
  ]));
}

// ---------------------------------------------------------------------------
// device config modal: max_concurrent, tags, fence set/clear
// ---------------------------------------------------------------------------
function openDeviceConfigModal(ext) {
  const dev = deviceByExt(ext);
  const mc = h("input", { cls: "fld", attrs: { type: "number", min: "1" }, value: "" });
  if (dev && dev.max_concurrent) mc.value = String(dev.max_concurrent);
  const tags = h("input", { cls: "fld", attrs: { placeholder: "tags (csv)" } });
  if (dev && Array.isArray(dev.tags)) tags.value = dev.tags.join(", ");
  const cfgErr = h("div", { cls: "form-error" });

  // fence section — server list when GET /v1/fences is available, else
  // session-tracked fallback (see fetchServerFences)
  const reason = h("input", { cls: "fld", attrs: { placeholder: "reason" } });
  const until = h("input", { cls: "fld", attrs: { type: "text", placeholder: "until (45m/2h or unix s, optional)" } });
  const fenceErr = h("div", { cls: "form-error" });
  const fenceList = h("div", { cls: "fence-list" });
  const renderFences = () => {
    fenceList.textContent = "";
    const known = fencesForDevice(ext);
    if (known.length === 0) {
      fenceList.appendChild(h("div", { cls: "dim", text:
        (state.fencesFromServer ? "no fences on this device" : "no fences created this session") +
        (dev && dev.fenced ? " — device IS fenced (reload to re-pull the fence list)" : "") }));
      return;
    }
    for (const fr of known) {
      fenceList.appendChild(h("div", { cls: "fence-row" }, [
        h("span", { cls: "mono", text: "fence #" + fr.id }),
        h("span", { cls: "dim", text: fr.reason || "" }),
        fr.until ? h("span", { cls: "dim", text: "until " + fmtTime(fr.until) }) : null,
        h("button", { cls: "mini danger", text: "clear", on: { click: async () => {
          const r = await mutate("/v1/fences/" + fr.id + "/clear", {}, "fence #" + fr.id + " cleared");
          if (r) {
            state.fenceIds[ext] = (state.fenceIds[ext] || []).filter(x => x.id !== fr.id);
            await fetchServerFences();
            renderFences();
          }
        } } }),
      ]));
    }
  };
  renderFences();

  openModal(h("div", {}, [
    h("h3", { text: "device config · " + ext }),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "max_concurrent" }), mc]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "tags" }), tags]),
    cfgErr,
    h("button", { cls: "primary", text: "Apply config", on: { click: async () => {
      cfgErr.textContent = "";
      const body = { tags: csv(tags.value) };
      if (mc.value) body.max_concurrent = parseInt(mc.value, 10);
      const summary = "POST /web/api/v1/devices/" + encodeURIComponent(ext) + "/config\n\n" + JSON.stringify(body, null, 2);
      if (!window.confirm("Confirm operation:\n\n" + summary)) return;
      try {
        await api("/v1/devices/" + encodeURIComponent(ext) + "/config", { method: "POST", body });
        toast("config applied to " + ext, "ok");
        refreshSoon();
      } catch (e) { if (e.message !== "unauthorized") cfgErr.textContent = e.message; }
    } } }),

    h("h4", { cls: "sec", text: "fence" }),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "reason" }), reason]),
    h("div", { cls: "frow" }, [h("span", { cls: "flab", text: "until" }), until]),
    fenceErr,
    h("button", { cls: "primary dangerbtn", text: "Set fence on " + ext, on: { click: async () => {
      fenceErr.textContent = "";
      const body = { device_ids: [ext], reason: reason.value.trim() || "fenced from web UI", actor: "web-ui" };
      let u = until.value.trim();
      if (u) {
        if (/^\d{9,}$/.test(u)) body.until = parseInt(u, 10);
        else {
          const secs = parseDur(u);
          if (!secs) { fenceErr.textContent = "until: use 45m/2h/3600s or a unix timestamp"; return; }
          body.until = Math.floor(Date.now() / 1000) + secs;
        }
      }
      const summary = "POST /web/api/v1/fences\n\n" + JSON.stringify(body, null, 2);
      if (!window.confirm("Confirm operation:\n\n" + summary)) return;
      try {
        const r = await api("/v1/fences", { method: "POST", body });
        if (!state.fenceIds[ext]) state.fenceIds[ext] = [];
        state.fenceIds[ext].push({ id: r.id, reason: body.reason });
        toast("fence #" + r.id + " set on " + ext, "ok");
        await fetchServerFences();
        renderFences();
        refreshSoon();
      } catch (e) { if (e.message !== "unauthorized") fenceErr.textContent = e.message; }
    } } }),
    fenceList,
  ]));
}

// ---------------------------------------------------------------------------
// boot
// ---------------------------------------------------------------------------
function init() {
  toastRoot = $("#toast-root");
  modalRoot = $("#modal-root");

  $("#login-form").addEventListener("submit", (e) => {
    e.preventDefault();
    doLogin($("#login-user").value, $("#login-pass").value);
  });
  $("#btn-logout").addEventListener("click", doLogout);
  $("#btn-submit").addEventListener("click", openSubmitModal);
  $("#btn-hosts").addEventListener("click", () => openPanel("hosts"));
  $("#btn-fences").addEventListener("click", () => openPanel("fences"));
  $("#btn-leases").addEventListener("click", () => openPanel("leases"));
  $("#btn-all").addEventListener("click", () => setSelected(null));
  $("#refresh-interval").addEventListener("change", (e) => {
    state.refreshMs = parseInt(e.target.value, 10) * 1000;
    startPolling();
    toast("refresh: " + (state.refreshMs ? (state.refreshMs / 1000) + "s" : "off"), "info");
  });

  readHash();
  // probe auth: a 401 from any API call flips to the login screen
  api("/v1/devices").then(() => showApp()).catch(() => showLogin());
}
document.addEventListener("DOMContentLoaded", init);

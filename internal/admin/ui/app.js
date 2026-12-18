// Universal LB dashboard: polls the admin API and draws the state.
// Plain JavaScript, no framework or build step: the file is embedded in the Go binary.
// Every piece of data is inserted as TEXT (textContent), never as HTML, so a
// backend name or an AI-written reason can never inject code into this page.
"use strict";

const POLL_MS = 1000;
const HISTORY = 60;              // samples kept per backend (60s at 1/s)
const WINDOW = 10;               // samples used for "current" req/s and error rate
const SVG = "http://www.w3.org/2000/svg";

const state = {
  backends: [],
  control: null,
  samples: new Map(),            // name -> [{t, requests, failures, latency}]
  selected: null,
  policyDirty: false,
};

// ---------- tiny DOM helpers ----------
const $ = (id) => document.getElementById(id);
function el(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k === "class") e.className = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (v !== false && v != null) e.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat()) if (c != null) e.append(c instanceof Node ? c : document.createTextNode(String(c)));
  return e;
}
function svg(tag, attrs = {}, ...children) {
  const e = document.createElementNS(SVG, tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v);
  }
  for (const c of children.flat()) if (c != null) e.append(c instanceof Node ? c : document.createTextNode(String(c)));
  return e;
}

// ---------- API ----------
// The admin token (only when the server requires one) lives in sessionStorage:
// it's forgotten when the tab closes, and the CSP stops injected scripts.
const TOKEN_KEY = "ulb-admin-token";
class AuthError extends Error {}

async function api(method, path, body) {
  const opts = { method, headers: {} };
  const token = sessionStorage.getItem(TOKEN_KEY);
  if (token) opts.headers["Authorization"] = "Bearer " + token;
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  if (res.status === 401) {
    // Only react if this request used the CURRENT token. A request sent
    // before the user unlocked can come back 401 after: it means nothing now.
    if (sessionStorage.getItem(TOKEN_KEY) === token) showLogin(Boolean(token));
    throw new AuthError("admin token required");
  }
  if (!res.ok) {
    let msg = res.statusText;
    try { msg = (await res.json()).error || msg; } catch { /* not JSON */ }
    throw new Error(msg);
  }
  return res.status === 204 ? null : res.json();
}
async function act(fn) {
  try { await fn(); await poll(); } catch (err) { if (!(err instanceof AuthError)) toast(err.message); }
}
// Several requests run in parallel and each may get a 401: only ever ADD the
// "refused" message while the dialog is open, so a later 401 (sent after the
// bad token was already cleared) can't hide it again.
function showLogin(refused) {
  if (refused) {
    sessionStorage.removeItem(TOKEN_KEY);
    $("login-error").hidden = false;
  }
  if (!$("login").open) $("login").showModal();
}
$("login-form").addEventListener("submit", (e) => {
  e.preventDefault();
  $("login-error").hidden = true;
  sessionStorage.setItem(TOKEN_KEY, $("token").value.trim());
  $("token").value = "";
  $("login").close();
  poll();
});
let toastTimer;
function toast(msg) {
  const t = $("toast");
  t.textContent = msg;
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => (t.hidden = true), 4000);
}

// ---------- derived numbers ----------
// Stats from the API are running totals; we keep a short history and
// subtract to get "per second" and "recent error rate".
function record(backends) {
  const now = Date.now();
  for (const b of backends) {
    const list = state.samples.get(b.name) || [];
    list.push({ t: now, requests: b.stats.requests, failures: b.stats.failures, latency: b.stats.avg_latency_ms });
    if (list.length > HISTORY + 1) list.shift();
    state.samples.set(b.name, list);
  }
}
function recent(name) {
  const list = state.samples.get(name) || [];
  if (list.length < 2) return { rps: 0, errorRate: 0, requests: 0, ready: false };
  const last = list[list.length - 1];
  const first = list[Math.max(0, list.length - 1 - WINDOW)];
  const secs = (last.t - first.t) / 1000 || 1;
  const reqs = last.requests - first.requests;
  const fails = last.failures - first.failures;
  return { rps: reqs / secs, errorRate: reqs > 0 ? fails / reqs : 0, requests: reqs, ready: true };
}
function median(xs) {
  if (!xs.length) return 0;
  const s = [...xs].sort((a, b) => a - b);
  const m = Math.floor(s.length / 2);
  return s.length % 2 ? s[m] : (s[m - 1] + s[m]) / 2;
}
// The same definitions the control plane uses: failing >= 20% errors, slow > 3x the others.
function statusOf(b) {
  if (!b.healthy) return { level: "critical", label: "Down" };
  const r = recent(b.name);
  if (r.requests >= 10 && r.errorRate >= 0.2) return { level: "critical", label: "Failing" };
  const others = state.backends.filter((o) => o.name !== b.name && o.healthy && o.stats.avg_latency_ms > 0).map((o) => o.stats.avg_latency_ms);
  const med = median(others);
  if (med > 0 && b.stats.avg_latency_ms > 3 * med) return { level: "serious", label: "Slow" };
  if (b.scale < 100) return { level: "warning", label: "Turned down" };
  return { level: "good", label: "Healthy" };
}
const fmtMs = (ms) => (ms >= 1000 ? (ms / 1000).toFixed(1) + " s" : ms > 0 && ms < 1 ? "<1 ms" : Math.round(ms) + " ms");
const fmtRate = (n) => (n >= 100 ? Math.round(n) : n >= 10 ? n.toFixed(1) : n.toFixed(2));
function ago(iso) {
  const s = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
  if (s < 60) return s + "s ago";
  if (s < 3600) return Math.round(s / 60) + " min ago";
  return Math.round(s / 3600) + " h ago";
}
function chip(st) {
  return el("span", { class: "chip s-" + st.level }, el("span", { class: "dot", "aria-hidden": "true" }), st.label);
}

// ---------- header + KPIs ----------
function renderSummary() {
  const bs = state.backends;
  let rps = 0, reqs = 0, fails = 0, latWeighted = 0;
  for (const b of bs) {
    const r = recent(b.name);
    rps += r.rps;
    reqs += r.requests;
    fails += r.requests * r.errorRate;
    latWeighted += r.rps * b.stats.avg_latency_ms;
  }
  const healthy = bs.filter((b) => b.healthy).length;
  const ready = bs.length > 0 && recent(bs[0].name).ready; // rates need two samples
  setText($("kpi-rps"), ready ? fmtRate(rps) : "–");
  setText($("kpi-lat"), rps > 0 ? fmtMs(latWeighted / rps) : "–");
  setText($("kpi-err"), reqs > 0 ? ((fails / reqs) * 100).toFixed(1) + "%" : ready ? "0%" : "–");
  $("kpi-healthy").textContent = `${healthy} / ${bs.length}`;

  const statuses = bs.map(statusOf);
  const worst = ["critical", "serious", "warning"].find((l) => statuses.some((s) => s.level === l));
  let overall = { level: "good", label: "All backends healthy" };
  if (worst) {
    const n = statuses.filter((s) => s.level === worst).length;
    const label = { critical: "need attention", serious: "slow", warning: "turned down" }[worst];
    overall = { level: worst, label: `${n} backend${n > 1 ? "s" : ""} ${label}` };
  }
  const pill = $("overall");
  if (pill.dataset.key !== overall.label) { pill.replaceChildren(chip(overall)); pill.dataset.key = overall.label; }
}

// ---------- rendering strategy ----------
// Elements are built ONCE and then updated in place every second. Rebuilding
// them would restart animations and swallow clicks (a click that starts on
// an old button and ends on its replacement is lost). Lists (suggestions,
// activity) are rebuilt only when their content actually changes.
function setText(node, text) { if (node.textContent !== text) node.textContent = text; }
function setAttr(node, name, value) { value = String(value); if (node.getAttribute(name) !== value) node.setAttribute(name, value); }
const namesKey = () => state.backends.map((b) => b.name).join("\u0000");

// ---------- network map ----------
const statusColor = { good: "var(--good)", warning: "var(--warning)", serious: "var(--serious)", critical: "var(--critical)" };
const mapRefs = { key: null, nodes: new Map(), lbRate: null };
const ROW_H = 76, MAP_W = 640, NODE_X = 390, NODE_W = 240, NODE_H = 58;

function buildMap() {
  const map = $("map");
  const bs = state.backends;
  const H = Math.max(220, bs.length * ROW_H + 24);
  map.setAttribute("viewBox", `0 0 ${MAP_W} ${H}`);
  map.replaceChildren();
  mapRefs.nodes.clear();

  const lb = { x: 30, y: H / 2 - 30, w: 130, h: 60 };
  const links = svg("g"), nodes = svg("g");
  bs.forEach((b, i) => {
    const y = 12 + i * ROW_H + (ROW_H - NODE_H) / 2;
    const x1 = lb.x + lb.w, y1 = lb.y + lb.h / 2, x2 = NODE_X, y2 = y + NODE_H / 2;
    const d = `M${x1},${y1} C${x1 + 110},${y1} ${x2 - 110},${y2} ${x2},${y2}`;
    const r = {
      link: svg("path", { d, class: "link" }),
      flow: svg("path", { d, class: "flow" }),
      share: svg("text", { x: x2 - 10, class: "share", "text-anchor": "end" }),
      g: svg("g", { class: "node", tabindex: 0, role: "button", onclick: () => select(b.name),
        onkeydown: (e) => (e.key === "Enter" || e.key === " ") && (e.preventDefault(), select(b.name)) }),
      dot: svg("circle", { cx: NODE_X + 16, cy: y + 20, r: 5 }),
      name: svg("text", { x: NODE_X + 28, y: y + 24, "font-weight": 600 }),
      sub: svg("text", { x: NODE_X + 28, y: y + 43, class: "sub" }),
      y2, flowDur: 0,
    };
    r.g.append(svg("rect", { x: NODE_X, y, width: NODE_W, height: NODE_H, rx: 10 }), r.dot, r.name, r.sub);
    links.append(r.link, r.flow, r.share);
    nodes.append(r.g);
    mapRefs.nodes.set(b.name, r);
  });
  const lbG = svg("g", { class: "lb" });
  lbG.append(svg("rect", { x: lb.x, y: lb.y, width: lb.w, height: lb.h, rx: 12 }));
  lbG.append(svg("text", { x: lb.x + lb.w / 2, y: lb.y + 26, "text-anchor": "middle", "font-weight": 700 }, "Load balancer"));
  mapRefs.lbRate = svg("text", { x: lb.x + lb.w / 2, y: lb.y + 44, "text-anchor": "middle", "font-size": 11.5 });
  lbG.append(mapRefs.lbRate);
  map.append(links, nodes, lbG);
}

function renderMap() {
  const key = namesKey();
  if (mapRefs.key !== key) { buildMap(); mapRefs.key = key; }
  let total = 0;
  for (const b of state.backends) {
    const r = mapRefs.nodes.get(b.name);
    const st = statusOf(b);
    const rate = recent(b.name).rps;
    total += rate;
    const share = b.share_percent;
    const width = share > 0 ? 2 + (share / 100) * 12 : 1.5;
    setAttr(r.link, "stroke", !b.healthy || share === 0 ? "var(--link-idle)" : statusColor[st.level]);
    setAttr(r.link, "stroke-width", width.toFixed(1));
    setAttr(r.link, "stroke-dasharray", b.healthy ? "none" : "4 6");
    // Moving dots: faster = more requests per second. Only touch the
    // duration when it changes noticeably, so the animation doesn't jump.
    const flowing = rate > 0.05 && b.healthy;
    setAttr(r.flow, "visibility", flowing ? "visible" : "hidden");
    setAttr(r.flow, "stroke-width", Math.max(2, width * 0.5).toFixed(1));
    const dur = Math.max(0.5, 4 / Math.log2(2 + rate));
    if (flowing && Math.abs(dur - r.flowDur) / dur > 0.25) { r.flow.style.animationDuration = dur.toFixed(2) + "s"; r.flowDur = dur; }
    setAttr(r.share, "y", (r.y2 - width / 2 - 6).toFixed(1));
    setText(r.share, `${share.toFixed(0)}%`);
    setAttr(r.dot, "fill", statusColor[st.level]);
    setText(r.name, b.name + (b.locked ? "  🔒" : ""));
    const lat = b.stats.avg_latency_ms > 0 ? fmtMs(b.stats.avg_latency_ms) : "no data";
    const rateText = recent(b.name).ready ? `${fmtRate(rate)} req/s` : null;
    setText(r.sub, [st.label, b.platform, lat, rateText].filter(Boolean).join(" · "));
    setAttr(r.g, "class", "node" + (state.selected === b.name ? " selected" : ""));
    setAttr(r.g, "aria-label", `${b.name}: ${st.label}, ${share.toFixed(0)}% of traffic`);
  }
  const ready = state.backends.length > 0 && recent(state.backends[0].name).ready;
  setText(mapRefs.lbRate, ready ? `${fmtRate(total)} req/s` : "measuring…");
}

// ---------- backends table ----------
const tableRefs = { key: null, rows: new Map() };
const SPARK_W = 90, SPARK_H = 28, SPARK_PAD = 3;

function buildSparkline(name) {
  const s = svg("svg", { class: "spark", viewBox: `0 0 ${SPARK_W} ${SPARK_H}`, role: "img" });
  const area = svg("path", { class: "area" }), line = svg("path"), cursor = svg("line", { class: "cursor", y1: 0, y2: SPARK_H, visibility: "hidden" });
  s.append(area, line, cursor);
  // Hover: a cursor line and a tooltip with the value at that moment.
  s.addEventListener("mousemove", (e) => {
    const list = (state.samples.get(name) || []).slice(-HISTORY);
    if (list.length < 2) return;
    const offset = HISTORY - list.length;
    const rect = s.getBoundingClientRect();
    const idx = Math.min(list.length - 1, Math.max(0, Math.round(((e.clientX - rect.left) / rect.width) * (HISTORY - 1)) - offset));
    const cx = ((idx + offset) / (HISTORY - 1)) * SPARK_W;
    setAttr(cursor, "x1", cx); setAttr(cursor, "x2", cx); setAttr(cursor, "visibility", "visible");
    const secsAgo = Math.round((list[list.length - 1].t - list[idx].t) / 1000);
    showTip(e, `${fmtMs(list[idx].latency)} · ${secsAgo === 0 ? "now" : secsAgo + "s ago"}`);
  });
  s.addEventListener("mouseleave", () => { setAttr(cursor, "visibility", "hidden"); hideTip(); });
  return { s, area, line };
}
function updateSparkline(sp, name) {
  const list = (state.samples.get(name) || []).slice(-HISTORY);
  const vals = list.map((p) => p.latency);
  if (vals.length < 2) return;
  const max = Math.max(...vals, 1);
  const offset = HISTORY - vals.length;
  const x = (i) => ((i + offset) / (HISTORY - 1)) * SPARK_W;
  const y = (v) => SPARK_H - SPARK_PAD - (v / max) * (SPARK_H - 2 * SPARK_PAD);
  const pts = vals.map((v, i) => `${x(i).toFixed(1)},${y(v).toFixed(1)}`);
  sp.line.setAttribute("d", "M" + pts.join(" L"));
  sp.area.setAttribute("d", `M${x(0).toFixed(1)},${SPARK_H} L${pts.join(" L")} L${x(vals.length - 1).toFixed(1)},${SPARK_H} Z`);
  setAttr(sp.s, "aria-label", `latency over the last minute, now ${fmtMs(vals[vals.length - 1])}, peak ${fmtMs(max)}`);
}
function showTip(e, text) {
  const t = $("tooltip");
  t.textContent = text;
  t.hidden = false;
  t.style.left = e.clientX + 12 + "px";
  t.style.top = e.clientY - 28 + "px";
}
function hideTip() { $("tooltip").hidden = true; }

function buildTable() {
  tableRefs.rows.clear();
  const rows = state.backends.map((b) => {
    const name = b.name;
    const current = () => state.backends.find((x) => x.name === name);
    const setWeight = (delta) => act(() => api("PUT", `/backends/${encodeURIComponent(name)}/weight`, { weight: Math.max(0, current().weight + delta) }));
    const stop = (e) => e.stopPropagation(); // controls shouldn't also select the row
    const r = {
      chip: el("div", { class: "under-name" }),
      platform: el("span", { class: "platform" }),
      notes: el("span", { class: "notes" }),
      fill: el("div", { class: "share-fill" }),
      shareLabel: el("span", { class: "share-label" }),
      scale: el("span", { class: "scale", title: "The AI turned it down to this % of your weight" }),
      spark: buildSparkline(name),
      latency: el("span", { class: "spark-value" }),
      rate: el("span"),
      errors: el("span", { class: "sub-num" }),
      weight: el("span"),
      lock: el("button", { class: "switch", role: "switch", "aria-label": `Lock ${name} (AI hands off)`,
        onclick: (e) => { stop(e); act(() => api("PUT", `/backends/${encodeURIComponent(name)}/lock`, { locked: !current().locked })); } }),
    };
    r.tr = el("tr", { onclick: () => select(name) },
      el("td", {}, el("span", { class: "name" }, name), r.platform, r.chip, r.notes),
      el("td", {}, el("div", { class: "share-bar" }, el("div", { class: "share-track" }, r.fill), r.shareLabel), r.scale),
      el("td", {}, el("div", { class: "spark-wrap" }, r.spark.s, r.latency)),
      el("td", { class: "num" }, r.rate, r.errors),
      el("td", {}, el("div", { class: "stepper", onclick: stop },
        el("button", { "aria-label": `Lower ${name} weight`, onclick: () => setWeight(-1) }, "−"), r.weight,
        el("button", { "aria-label": `Raise ${name} weight`, onclick: () => setWeight(+1) }, "+"))),
      el("td", {}, r.lock));
    tableRefs.rows.set(name, r);
    return r.tr;
  });
  $("rows").replaceChildren(...rows);
}

function renderTable() {
  const key = namesKey();
  if (tableRefs.key !== key) { buildTable(); tableRefs.key = key; }
  for (const b of state.backends) {
    const r = tableRefs.rows.get(b.name);
    const st = statusOf(b);
    const rate = recent(b.name);
    setAttr(r.tr, "class", state.selected === b.name ? "selected" : "");
    const chipKey = st.level + st.label;
    if (r.chip.dataset.key !== chipKey) { r.chip.replaceChildren(chip(st)); r.chip.dataset.key = chipKey; }
    setText(r.platform, b.platform || "");
    r.platform.hidden = !b.platform;
    setText(r.notes, b.notes || "");
    setAttr(r.notes, "title", b.notes || "");
    r.notes.hidden = !b.notes;
    r.fill.style.width = b.share_percent + "%";
    setText(r.shareLabel, b.share_percent.toFixed(0) + "%");
    setText(r.scale, b.scale < 100 ? `AI scale ${b.scale}%` : "");
    r.scale.hidden = b.scale >= 100;
    updateSparkline(r.spark, b.name);
    setText(r.latency, b.stats.avg_latency_ms > 0 ? fmtMs(b.stats.avg_latency_ms) : "–");
    setText(r.rate, rate.ready ? fmtRate(rate.rps) + "/s" : "–");
    setText(r.errors, rate.requests ? (rate.errorRate * 100).toFixed(1) + "% err" : rate.ready ? "no traffic" : "");
    setText(r.weight, String(b.weight));
    setAttr(r.lock, "aria-checked", b.locked);
    setAttr(r.lock, "title", b.locked ? "Locked: the AI won't touch it" : "Lock: keep the AI's hands off");
  }
}
function select(name) {
  state.selected = state.selected === name ? null : name;
  renderMap();
  renderTable();
}

// ---------- control plane ----------
const listKeys = { pending: null, activity: null };
// "4s ago" labels: refreshed every poll without rebuilding their list.
function agoSpan(iso, prefix = "") {
  return el("span", { class: "ago", "data-time": iso, "data-prefix": prefix }, prefix + ago(iso));
}
function refreshAgo() {
  for (const s of document.querySelectorAll(".ago")) setText(s, s.dataset.prefix + ago(s.dataset.time));
}

function renderControl() {
  const c = state.control;
  if (!c) return;
  for (const btn of $("mode").querySelectorAll("button")) setAttr(btn, "aria-checked", btn.dataset.mode === c.mode);
  setText($("advisor-name"), c.mode === "off" ? "Off: traffic follows your weights only" : c.advisor);
  const meta = [`checks every ${c.interval}`];
  if (c.last_run) meta.push(`last answer ${ago(c.last_run)} in ${fmtMs(c.last_latency_ms)}`);
  setText($("advisor-meta"), c.mode === "off" ? "" : meta.join(" · "));
  const errEl = $("advisor-error");
  errEl.hidden = !c.last_error;
  setText(errEl, c.last_error ? "Last call failed: " + c.last_error : "");

  // Pending suggestions: rebuilt only when the set of suggestions changes.
  const pendingKey = c.mode + "|" + c.pending.map((p) => p.id).join(",");
  if (listKeys.pending !== pendingKey) {
    listKeys.pending = pendingKey;
    const cards = c.pending.map((p) => {
      const down = p.to_scale < p.from_scale;
      return el("div", { class: "suggestion" },
        el("span", { class: "what" }, `${down ? "Lower" : "Raise"} ${p.backend}: ${p.from_scale}% → ${p.to_scale}%`),
        el("span", { class: "why" }, p.reason),
        el("span", { class: "by" }, `${p.advisor} · `, agoSpan(p.created_at)),
        el("div", { class: "actions" },
          el("button", { class: "btn primary", onclick: () => act(() => api("POST", `/control/suggestions/${p.id}/approve`, { backend: p.backend, to_scale: p.to_scale })) }, "Approve"),
          el("button", { class: "btn", onclick: () => act(() => api("POST", `/control/suggestions/${p.id}/reject`, { backend: p.backend, to_scale: p.to_scale })) }, "Reject")));
    });
    const emptyText = {
      off: "AI control is off. Switch to Suggest to get recommendations.",
      suggest: "No suggestions right now: everything looks fine.",
      auto: "Auto mode: changes are applied directly and appear under Activity.",
    }[c.mode];
    $("pending").replaceChildren(...(cards.length ? cards : [el("p", { class: "empty" }, emptyText)]));
  }

  // Policy (don't overwrite what the user is typing)
  if (!state.policyDirty && document.activeElement !== $("policy")) {
    if ($("policy").value !== (c.policy || "")) $("policy").value = c.policy || "";
    setText($("policy-state"), c.policy ? "active" : "none set");
  }

  // Activity: applied decisions and vetoed suggestions, newest first.
  const last = c.history.length ? c.history[c.history.length - 1].time : "";
  const activityKey = `${c.history.length}|${last}|${c.veto_count}`;
  if (listKeys.activity !== activityKey) {
    listKeys.activity = activityKey;
    const items = [
      ...c.history.map((d) => ({ t: d.time, kind: "decision", d })),
      ...c.vetoes.map((v) => ({ t: v.time, kind: "veto", v })),
    ].sort((a, b) => new Date(b.t) - new Date(a.t)).slice(0, 30);
    const lis = items.map((it) => {
      if (it.kind === "decision") {
        const d = it.d;
        return el("li", {},
          el("span", { class: "icon", "aria-hidden": "true" }, d.to_scale < d.from_scale ? "↓" : "↑"),
          el("span", { class: "line" }, `${d.backend} ${d.from_scale}% → ${d.to_scale}%`),
          el("span", { class: "detail" }, d.reason),
          el("span", { class: "meta" }, `${d.by} · ${d.advisor} · `, agoSpan(d.time)));
      }
      const v = it.v;
      return el("li", { class: "vetoed" },
        el("span", { class: "icon", "aria-hidden": "true" }, "⛔"),
        el("span", { class: "line" }, `Blocked: ${v.action} ${v.backend}`),
        el("span", { class: "detail" }, `${v.veto}. The AI said: “${v.reason}”`),
        el("span", { class: "meta" }, `${v.advisor} · `, agoSpan(v.time)));
    });
    $("activity").replaceChildren(...(lis.length ? lis : [el("p", { class: "empty" }, "Nothing has changed yet.")]));
  }
  refreshAgo();
}

// ---------- wiring ----------
$("mode").addEventListener("click", (e) => {
  const m = e.target.closest("button")?.dataset.mode;
  if (m) act(() => api("PUT", "/control/mode", { mode: m }));
});
$("policy").addEventListener("input", () => {
  state.policyDirty = $("policy").value !== (state.control?.policy || "");
  $("policy-save").disabled = !state.policyDirty;
  $("policy-state").textContent = state.policyDirty ? "unsaved changes" : "";
});
$("policy-form").addEventListener("submit", (e) => {
  e.preventDefault();
  act(async () => {
    await api("PUT", "/control/policy", { policy: $("policy").value.trim() });
    state.policyDirty = false;
    $("policy-save").disabled = true;
    $("policy").blur();
  });
});

let failures = 0;
async function poll() {
  try {
    const [backends, control] = await Promise.all([api("GET", "/backends"), api("GET", "/control")]);
    state.backends = backends;
    state.control = control;
    record(backends);
    renderSummary();
    renderMap();
    renderTable();
    renderControl();
    if (failures > 0) toast("Reconnected");
    failures = 0;
  } catch (err) {
    if (err instanceof AuthError) return; // the login dialog is showing
    if (++failures === 2) toast("Can't reach the load balancer: is it running?");
  }
}
poll();
setInterval(poll, POLL_MS);

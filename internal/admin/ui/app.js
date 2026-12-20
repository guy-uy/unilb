// UniLB dashboard: polls the admin API once a second and draws the state.
// Plain JavaScript, no framework or build step: the file is embedded in the Go binary.
// Every piece of data is inserted as TEXT (textContent), never as HTML, so a
// backend name or an AI-written reason can never inject code into this page.
"use strict";

const POLL_MS = 1000;
const HISTORY = 60;              // samples kept per backend (60s at 1/s)
const WINDOW = 10;               // samples used for "current" req/s and error rate
const SVGNS = "http://www.w3.org/2000/svg";

const state = {
  backends: [],
  control: null,
  samples: new Map(),            // name -> [{t, requests, failures, latency}]
  selected: null,                // backend name highlighted on the flow and in the table
  preview: null,                 // suggestion being hovered: drawn as a dashed "after" outline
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
  const e = document.createElementNS(SVGNS, tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v);
  }
  for (const c of children.flat()) if (c != null) e.append(c instanceof Node ? c : document.createTextNode(String(c)));
  return e;
}
// Elements are built ONCE and updated in place: rebuilding them every second
// would restart animations and swallow clicks. These only touch the DOM when
// the value actually changed.
function setText(node, text) { if (node.textContent !== text) node.textContent = text; }
function setAttr(node, name, value) { value = String(value); if (node.getAttribute(name) !== value) node.setAttribute(name, value); }
const namesKey = () => state.backends.map((b) => b.name).join("\u0000");

// ---------- API ----------
// The admin token (only when the server requires one) lives in sessionStorage:
// it's forgotten when the tab closes, and the CSP stops injected scripts.
const TOKEN_KEY = "unilb-admin-token";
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
function showTip(e, text) {
  const t = $("tooltip");
  t.textContent = text;
  t.hidden = false;
  t.style.left = e.clientX + 12 + "px";
  t.style.top = e.clientY - 30 + "px";
}
function hideTip() { $("tooltip").hidden = true; }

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
// The same definitions the control plane uses: failing >= 20% errors, slow > 3x
// the others of its route (a photo server isn't compared with a NAS).
function statusOf(b) {
  if (!b.healthy) return { level: "critical", label: "Down" };
  const r = recent(b.name);
  if (r.requests >= 10 && r.errorRate >= 0.2) return { level: "critical", label: "Failing" };
  const others = state.backends.filter((o) => o.name !== b.name && (o.route || "") === (b.route || "") && o.healthy && o.stats.avg_latency_ms > 0).map((o) => o.stats.avg_latency_ms);
  const med = median(others);
  if (med > 0 && b.stats.avg_latency_ms > 3 * med) return { level: "serious", label: "Slow" };
  if (b.scale < 100) return { level: "warning", label: "Turned down" };
  return { level: "good", label: "Healthy" };
}
// Traffic shares exactly as the server computes them: weight x scale, over
// the healthy backends of the same route. `override` previews a suggestion.
function sharesWith(override) {
  const eff = state.backends.map((b) => {
    const scale = override && override.backend === b.name ? override.to_scale : b.scale;
    return b.healthy ? b.weight * scale : 0;
  });
  const totals = new Map();
  state.backends.forEach((b, i) => totals.set(b.route || "", (totals.get(b.route || "") || 0) + eff[i]));
  return new Map(state.backends.map((b, i) => {
    const total = totals.get(b.route || "");
    return [b.name, total > 0 ? (100 * eff[i]) / total : 0];
  }));
}
// With routes, each route's shares add up to 100%. On the flow, a ribbon is
// as wide as its share of ALL traffic: its share of its route, times the
// route's part of the requests right now (split evenly while it's quiet).
const routeOf = (b) => b.route || "";
const multiRoute = () => new Set(state.backends.map(routeOf)).size > 1;
function routeFractions() {
  const rps = new Map();
  for (const b of state.backends) rps.set(routeOf(b), (rps.get(routeOf(b)) || 0) + (b.healthy ? recent(b.name).rps : 0));
  const total = [...rps.values()].reduce((a, v) => a + v, 0);
  return new Map([...rps].map(([k, v]) => [k, total > 0 ? v / total : 1 / rps.size]));
}
const routeLabel = (b) => b.route || "other addresses";
const fmtMs = (ms) => (ms >= 1000 ? (ms / 1000).toFixed(1) + " s" : ms > 0 && ms < 1 ? "<1 ms" : Math.round(ms) + " ms");
const fmtRate = (n) => (n >= 100 ? String(Math.round(n)) : n >= 10 ? n.toFixed(1) : n.toFixed(2));
const fmtPct = (n) => (n > 0 && n < 1 ? "<1%" : Math.round(n) + "%");
function ago(iso) {
  const s = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
  if (s < 60) return s + "s ago";
  if (s < 3600) return Math.round(s / 60) + " min ago";
  return Math.round(s / 3600) + " h ago";
}
function chip(st) {
  return el("span", { class: "chip s-" + st.level }, el("span", { class: "dot", "aria-hidden": "true" }), st.label);
}
const ready = () => state.backends.length > 0 && recent(state.backends[0].name).ready; // rates need two samples

// ---------- headline numbers ----------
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
  setText($("kpi-rps"), ready() ? fmtRate(rps) : "–");
  setText($("kpi-lat"), rps > 0 ? fmtMs(latWeighted / rps) : "–");
  setText($("kpi-err"), reqs > 0 ? ((fails / reqs) * 100).toFixed(1) + "%" : ready() ? "0%" : "–");
  setText($("kpi-healthy"), `${healthy} of ${bs.length}`);

  const statuses = bs.map(statusOf);
  const worst = ["critical", "serious", "warning"].find((l) => statuses.some((s) => s.level === l));
  let overall = { level: "good", label: "All backends healthy" };
  if (worst) {
    const n = statuses.filter((s) => s.level === worst).length;
    const label = { critical: n > 1 ? "need attention" : "needs attention", serious: "slow", warning: "turned down" }[worst];
    overall = { level: worst, label: `${n} backend${n > 1 ? "s" : ""} ${label}` };
  }
  const pill = $("overall");
  if (pill.dataset.key !== overall.label) { pill.replaceChildren(chip(overall)); pill.dataset.key = overall.label; }
}

// =====================================================================
// THE FLOW: clients -> UniLB -> backends, drawn as ribbons whose
// thickness is each backend's share of traffic. Geometry is recomputed
// every animation frame from smoothly moving ("tweened") values, so a
// rebalance glides instead of jumping. Dots on a canvas layer are real
// requests, sampled: up to 25 a second per ribbon.
// =====================================================================
const flow = {
  key: null, W: 0, H: 0, targetH: 0,
  nodes: new Map(),             // name -> refs and tweened width
  hub: null, clients: null, ingress: null,
  particles: [], colors: {}, motion: true,
  last: 0, running: false, dirty: true, raf: 0, lastWall: 0,
};
const NODE_H = 60, HUB_W = 112, CLIENT_R = 24, GAP = 3;
const ribbonClass = { good: "accent", warning: "accent", serious: "serious", critical: "critical" };

function buildFlow() {
  const map = $("map");
  map.replaceChildren();
  flow.nodes.clear();
  flow.particles = [];

  // Gradients: strong at UniLB, softer towards the backend.
  const defs = svg("defs");
  for (const c of ["accent", "serious", "critical"]) {
    const g = svg("linearGradient", { id: "g-" + c });
    g.append(svg("stop", { offset: "0", class: "st-" + c, "stop-opacity": ".42" }), svg("stop", { offset: "1", class: "st-" + c, "stop-opacity": ".2" }));
    defs.append(g);
  }
  // Requests arriving: fade in from the clients towards UniLB.
  const gi = svg("linearGradient", { id: "g-ingress" });
  gi.append(svg("stop", { offset: "0", class: "st-ingress", "stop-opacity": "0" }), svg("stop", { offset: "1", class: "st-ingress", "stop-opacity": ".2" }));
  defs.append(gi);
  const ribbons = svg("g"), ghosts = svg("g"), nodes = svg("g");
  flow.ingress = svg("path", { class: "ingress", fill: "url(#g-ingress)" });

  for (const b of state.backends) {
    const name = b.name;
    const r = {
      w: 0, color: "accent",
      ribbon: svg("path", { class: "ribbon", onclick: () => select(name),
        onmousemove: (e) => showTip(e, ribbonTip(name)), onmouseleave: hideTip }),
      ghost: svg("path", { class: "ghost", visibility: "hidden" }),
      g: svg("g", { class: "node", tabindex: 0, role: "button", onclick: () => select(name),
        onkeydown: (e) => (e.key === "Enter" || e.key === " ") && (e.preventDefault(), select(name)) }),
      box: svg("rect", { height: NODE_H, rx: 12 }),
      title: svg("title", {}, name), // full name on hover, even when the label is shortened
      dot: svg("circle", { cx: 16, cy: 22, r: 4.5 }),
      name: svg("text", { x: 28, y: 26, class: "name" }),
      sub: svg("text", { x: 16, y: 45, class: "sub" }),
      share: svg("text", { y: 28, class: "share", "text-anchor": "end" }),
      tag: svg("g", { class: "ai-tag", visibility: "hidden" }),
      tagBox: svg("rect", { height: 18, rx: 9, y: -9 }),
      tagText: svg("text", { y: 3.5, "text-anchor": "middle" }),
    };
    r.tag.append(r.tagBox, r.tagText);
    r.g.append(r.title, r.box, r.dot, r.name, r.sub, r.share, r.tag);
    ribbons.append(r.ribbon);
    ghosts.append(r.ghost);
    nodes.append(r.g);
    flow.nodes.set(name, r);
  }

  const hub = { g: svg("g", { class: "hub" }), box: svg("rect", { rx: 16 }),
    title: svg("text", { "text-anchor": "middle", "font-weight": 650, "font-size": 15 }, "UniLB"),
    rate: svg("text", { "text-anchor": "middle", class: "hub-sub" }) };
  hub.g.append(hub.box, hub.title, hub.rate);
  flow.hub = hub;

  // A small globe: everyone sending requests.
  const clients = { g: svg("g", { class: "clients" }) };
  clients.g.append(svg("circle", { r: CLIENT_R }),
    svg("circle", { class: "globe", r: 9 }), svg("ellipse", { class: "globe", rx: 4, ry: 9 }), svg("path", { class: "globe", d: "M-9 0h18" }),
    svg("text", { y: CLIENT_R + 18, "text-anchor": "middle", class: "muted" }, "Clients"));
  flow.clients = clients;

  map.append(defs, flow.ingress, ribbons, ghosts, clients.g, hub.g, nodes);
  flow.dirty = true;
}

// Called after every poll: set where things should go and the words they show.
function renderFlow() {
  const key = namesKey();
  if (flow.key !== key) { buildFlow(); flow.key = key; }
  const pending = new Map((state.control?.mode === "suggest" ? state.control.pending : []).map((p) => [p.backend, p]));
  const preview = state.preview ? sharesWith(state.preview) : null;
  const fractions = routeFractions();
  const several = multiRoute();
  let total = 0;
  for (const b of state.backends) {
    const r = flow.nodes.get(b.name);
    const st = statusOf(b);
    const rate = recent(b.name);
    total += rate.rps;
    const frac = fractions.get(routeOf(b));
    r.share_ = b.share_percent * frac; // the ribbon's width: share of all traffic
    r.rps = b.healthy ? rate.rps : 0;
    r.err = rate.errorRate;
    r.color = ribbonClass[st.level];
    r.down = !b.healthy;
    r.previewShare = preview ? preview.get(b.name) * frac : null;
    const previewInRoute = preview ? preview.get(b.name) : null;

    setAttr(r.ribbon, "fill", `url(#g-${r.color})`);
    r.dot.style.fill = `var(--${st.level})`;
    const bits = [several ? clip(routeLabel(b), 18) : null, flow.W < 640 || several ? null : b.platform, st.level === "good" ? null : st.label.toLowerCase(),
      r.down ? null : b.stats.avg_latency_ms > 0 ? fmtMs(b.stats.avg_latency_ms) : null,
      r.down || !rate.ready ? null : fmtRate(rate.rps) + "/s"];
    setText(r.sub, bits.filter(Boolean).join(" · "));
    // Only call it a change when the number you'd read changes ("17% → 17%" is noise).
    const changes = preview && fmtPct(previewInRoute) !== fmtPct(b.share_percent);
    // "8% → 9%" is wider than "8%": shorten long names to make room.
    setText(r.name, clip(b.name, changes ? 14 : 22) + (b.locked ? "  · locked" : ""));
    setText(r.share, changes ? `${fmtPct(b.share_percent)} → ${fmtPct(previewInRoute)}` : fmtPct(b.share_percent));
    setAttr(r.share, "class", "share" + (changes ? " preview" : ""));
    setAttr(r.g, "class", "node" + (state.selected === b.name ? " selected" : "") + (r.down ? " down" : ""));
    setAttr(r.g, "aria-label", `${b.name}: ${st.label}, ${fmtPct(b.share_percent)} of ${several ? routeLabel(b) + " " : ""}traffic`);

    // The AI's mark on the node: a waiting suggestion, or a scale it applied.
    const p = pending.get(b.name);
    const tag = p ? `AI suggests ${p.to_scale}%` : b.scale < 100 ? `AI scale ${b.scale}%` : "";
    setAttr(r.tag, "visibility", tag ? "visible" : "hidden");
    if (tag) {
      setText(r.tagText, tag);
      const w = tag.length * 6.1 + 16;
      setAttr(r.tagBox, "width", w.toFixed(0));
      setAttr(r.tagBox, "x", (-w / 2).toFixed(0));
      setAttr(r.tagText, "x", 0);
      r.tagW = w;
    }
  }
  setText(flow.hub.rate, ready() ? `${fmtRate(total)}${flow.W < 640 ? "/s" : " req/s"}` : "starting…");
  flow.dirty = true;
  kick();
}
const clip = (s, n) => (s.length > n ? s.slice(0, n - 1) + "…" : s);
function ribbonTip(name) {
  const b = state.backends.find((x) => x.name === name);
  if (!b) return "";
  const r = recent(name);
  const of = multiRoute() ? `of ${routeLabel(b)} traffic` : "of traffic";
  return `${name}: ${fmtPct(b.share_percent)} ${of} · ${fmtRate(r.rps)} req/s · ${(r.errorRate * 100).toFixed(1)}% errors`;
}

// Where everything sits for the current (tweened) values.
function layout() {
  const W = flow.W, H = flow.H, n = Math.max(1, flow.nodes.size);
  const narrow = W < 640;
  // Phones: a slimmer hub, nodes take what's left, no clients globe.
  const hubW = narrow ? 76 : HUB_W;
  const hubX = narrow ? 12 : Math.max(150, Math.min(W * 0.24, 330));
  const nodeW = narrow ? Math.min(250, W - hubW - hubX - 64) : Math.min(250, Math.max(190, W * 0.22));
  const nodeX = W - nodeW - (narrow ? 12 : 18);
  const inbox = $("inbox");
  const reserve = !narrow && inbox.childElementCount ? inbox.offsetHeight + 28 : 0;
  const T = Math.min(170, Math.max(72, n * 34));          // total ribbon thickness at 100%
  const hubH = Math.max(96, T + 46);
  const hubCY = Math.max(hubH / 2 + 18, (H - reserve) / 2);
  const step = (H - 40) / n;
  return { W, H, n, narrow, nodeW, nodeX, hubX, hubW, hubH, hubCY, T, x1: hubX + hubW, step, reserve };
}
function cubic(p0, p1, p2, p3, t) {
  const u = 1 - t;
  return u * u * u * p0 + 3 * u * u * t * p1 + 3 * u * t * t * p2 + t * t * t * p3;
}

// Draws the SVG for the current tweened state. Returns the geometry for the particles.
function drawFlow() {
  const L = layout();
  const map = $("map");
  setAttr(map, "viewBox", `0 0 ${L.W} ${L.H.toFixed(1)}`);
  setAttr(map, "height", L.H.toFixed(1));

  // Hub and clients
  const hy = L.hubCY - L.hubH / 2;
  setAttr(flow.hub.box, "x", L.hubX); setAttr(flow.hub.box, "y", hy.toFixed(1)); setAttr(flow.hub.box, "height", L.hubH.toFixed(1));
  setAttr(flow.hub.box, "width", L.hubW);
  setAttr(flow.hub.title, "x", L.hubX + L.hubW / 2); setAttr(flow.hub.title, "y", (L.hubCY - 2).toFixed(1));
  setAttr(flow.hub.rate, "x", L.hubX + L.hubW / 2); setAttr(flow.hub.rate, "y", (L.hubCY + 16).toFixed(1));
  const cx = 18 + CLIENT_R + 10;
  setAttr(flow.clients.g, "transform", `translate(${cx},${L.hubCY.toFixed(1)})`);
  setAttr(flow.clients.g, "visibility", L.narrow ? "hidden" : "visible");

  // Ribbons stack at UniLB's right edge, centred on it, and fan out.
  const live = [...flow.nodes.values()].filter((r) => r.w > 0.4);
  const stackH = live.reduce((a, r) => a + r.w, 0) + GAP * Math.max(0, live.length - 1);
  let y1 = L.hubCY - stackH / 2;
  const geo = { L, cx, routes: new Map(), stackH };
  const xm = (L.x1 + L.nodeX) / 2;
  let i = 0;
  for (const [name, r] of flow.nodes) {
    const cy = 20 + L.step * (i + 0.5);
    i++;
    setAttr(r.g, "transform", `translate(${L.nodeX.toFixed(1)},${(cy - NODE_H / 2).toFixed(1)})`);
    setAttr(r.box, "width", L.nodeW.toFixed(1));
    setAttr(r.share, "x", (L.nodeW - 14).toFixed(1));
    if (r.tagW) setAttr(r.tag, "transform", `translate(${(L.nodeW - r.tagW / 2 - 12).toFixed(1)},0)`);

    const w = r.w;
    let d, a, b2;
    if (w > 0.4) {
      a = y1; b2 = y1 + w; y1 += w + GAP;
      const c = cy - w / 2, e = cy + w / 2;
      d = `M${L.x1},${a.toFixed(1)} C${xm},${a.toFixed(1)} ${xm},${c.toFixed(1)} ${L.nodeX},${c.toFixed(1)}` +
          ` L${L.nodeX},${e.toFixed(1)} C${xm},${e.toFixed(1)} ${xm},${b2.toFixed(1)} ${L.x1},${b2.toFixed(1)} Z`;
      setAttr(r.ribbon, "class", "ribbon" + (state.selected && state.selected !== name ? " dim" : ""));
      geo.routes.set(name, { y1: (a + b2) / 2, y2: cy, w, xm });
    } else {
      // No traffic: a dashed hairline so you still see the connection.
      const y0 = Math.min(Math.max(y1 - GAP / 2, L.hubCY - L.hubH / 2 + 8), L.hubCY + L.hubH / 2 - 8);
      d = `M${L.x1},${y0.toFixed(1)} C${xm},${y0.toFixed(1)} ${xm},${cy.toFixed(1)} ${L.nodeX},${cy.toFixed(1)}`;
      setAttr(r.ribbon, "class", "ribbon idle");
    }
    setAttr(r.ribbon, "d", d);
  }

  // The "after" outline while a suggestion is hovered.
  const previewing = [...flow.nodes.values()].some((r) => r.previewShare != null);
  if (previewing) {
    const pw = [...flow.nodes.values()].map((r) => (r.previewShare / 100) * L.T);
    const pl = pw.filter((w) => w > 0.4);
    let py = L.hubCY - (pl.reduce((a, w) => a + w, 0) + GAP * Math.max(0, pl.length - 1)) / 2;
    let j = 0;
    for (const r of flow.nodes.values()) {
      const w = pw[j], cy = 20 + L.step * (j + 0.5);
      j++;
      const changed = fmtPct(r.previewShare) !== fmtPct(r.share_);
      if (w <= 0.4) { setAttr(r.ghost, "visibility", "hidden"); continue; }
      const a = py, b2 = py + w; py += w + GAP;
      const c = cy - w / 2, e = cy + w / 2;
      setAttr(r.ghost, "d", `M${L.x1},${a.toFixed(1)} C${xm},${a.toFixed(1)} ${xm},${c.toFixed(1)} ${L.nodeX},${c.toFixed(1)}` +
        ` L${L.nodeX},${e.toFixed(1)} C${xm},${e.toFixed(1)} ${xm},${b2.toFixed(1)} ${L.x1},${b2.toFixed(1)} Z`);
      setAttr(r.ghost, "visibility", changed ? "visible" : "hidden");
    }
  } else {
    for (const r of flow.nodes.values()) setAttr(r.ghost, "visibility", "hidden");
  }

  // Requests arriving from the clients.
  const ingW = Math.max(stackH, 2);
  if (!L.narrow) {
    const x0 = cx + CLIENT_R + 4;
    setAttr(flow.ingress, "d", `M${x0},${(L.hubCY - ingW / 2).toFixed(1)} L${L.hubX},${(L.hubCY - ingW / 2).toFixed(1)} L${L.hubX},${(L.hubCY + ingW / 2).toFixed(1)} L${x0},${(L.hubCY + ingW / 2).toFixed(1)} Z`);
    geo.ingress = { x0, x1: L.hubX, y: L.hubCY, w: ingW };
  } else {
    setAttr(flow.ingress, "d", "");
  }
  return geo;
}

// ---------- particles ----------
const IN_SECS = 0.8, HUB_SECS = 0.12, OUT_SECS = 1.25, MAX_DOTS = 450, MAX_PER_RIBBON = 25;
function spawn(dt, geo) {
  for (const [name, r] of flow.nodes) {
    if (!geo.routes.has(name) || r.rps <= 0.02) continue;
    r.acc = (r.acc || 0) + Math.min(r.rps, MAX_PER_RIBBON) * dt;
    while (r.acc >= 1 && flow.particles.length < MAX_DOTS) {
      r.acc -= 1;
      flow.particles.push({ name, age: -Math.random() * 0.05, oIn: Math.random() - 0.5, oOut: Math.random() - 0.5, err: Math.random() < r.err });
    }
    if (r.acc > 3) r.acc = 0; // tab was hidden: don't burst
  }
}
function drawParticles(dt, geo) {
  const cv = $("particles");
  const dpr = window.devicePixelRatio || 1;
  const W = geo.L.W, H = geo.L.H;
  if (cv.width !== Math.round(W * dpr) || cv.height !== Math.round(H * dpr)) {
    cv.width = Math.round(W * dpr); cv.height = Math.round(H * dpr);
    cv.style.height = H + "px";
  }
  const ctx = cv.getContext("2d");
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, W, H);
  if (!flow.motion) { flow.particles = []; return; }
  spawn(dt, geo);
  const inSecs = geo.ingress ? IN_SECS : 0;
  const keep = [];
  for (const p of flow.particles) {
    p.age += dt;
    const route = geo.routes.get(p.name);
    if (!route) continue;
    let x, y, color, alpha = 1;
    if (p.age < 0) { keep.push(p); continue; }
    if (p.age < inSecs) {
      const t = p.age / inSecs, g = geo.ingress;
      x = g.x0 + (g.x1 - g.x0) * t;
      y = g.y + p.oIn * g.w * 0.75;
      color = flow.colors.ingress;
      alpha = Math.min(1, t * 6) * 0.7;
    } else if (p.age < inSecs + HUB_SECS) {
      keep.push(p); continue; // inside UniLB: hidden behind it
    } else {
      const t = (p.age - inSecs - HUB_SECS) / OUT_SECS;
      if (t >= 1) continue;
      const e = t < 0.5 ? 2 * t * t : 1 - Math.pow(-2 * t + 2, 2) / 2; // ease in-out
      const off = p.oOut * route.w * 0.7;
      x = cubic(geo.L.x1, route.xm, route.xm, geo.L.nodeX, e);
      y = cubic(route.y1 + off, route.y1 + off, route.y2 + off, route.y2 + off, e);
      const r = flow.nodes.get(p.name);
      color = p.err ? flow.colors.critical : flow.colors[r.color] || flow.colors.accent;
      alpha = Math.min(1, (1 - t) * 8);
      if (state.selected && state.selected !== p.name) alpha *= 0.2;
    }
    ctx.globalAlpha = alpha;
    ctx.fillStyle = color;
    ctx.beginPath();
    ctx.arc(x, y, p.err ? 3.4 : 2.7, 0, Math.PI * 2);
    ctx.fill();
    keep.push(p);
  }
  ctx.globalAlpha = 1;
  flow.particles = keep;
}

// ---------- the animation loop ----------
function frame(now) {
  flow.lastWall = performance.now();
  const dt = Math.min(0.05, (now - (flow.last || now)) / 1000);
  flow.last = now;
  const L0 = layout();
  const k = 1 - Math.exp(-dt * 7); // smooth approach: ~90% of the way in a third of a second
  let moving = Math.abs(flow.targetH - flow.H) > 0.3;
  flow.H += (flow.targetH - flow.H) * (flow.H === 0 ? 1 : k);
  for (const r of flow.nodes.values()) {
    const target = r.down ? 0 : ((r.share_ || 0) / 100) * L0.T;
    if (Math.abs(target - r.w) > 0.05) moving = true;
    r.w += (target - r.w) * k;
  }
  let geo = null;
  if (moving || flow.dirty) { geo = drawFlow(); flow.geo = geo; flow.dirty = false; }
  geo = geo || flow.geo;
  if (geo) drawParticles(dt, geo);
  const animating = moving || (flow.motion && (flow.particles.length > 0 || [...flow.nodes.values()].some((r) => r.rps > 0.02)));
  if (animating && !document.hidden) flow.raf = requestAnimationFrame(frame);
  else { flow.running = false; flow.last = 0; }
}
// Put everything where it belongs at once, without animation: for a tab in
// the background, where the browser holds animation frames back.
function settle() {
  if (!flow.W) return;
  flow.H = flow.targetH;
  const T = layout().T;
  for (const r of flow.nodes.values()) r.w = r.down ? 0 : ((r.share_ || 0) / 100) * T;
  flow.geo = drawFlow();
  flow.dirty = false;
}
function kick() {
  // How tall the stage should be: room for every backend, and for the
  // suggestion card so it never covers the flow.
  const n = Math.max(1, flow.nodes.size);
  const narrow = flow.W < 640;
  const inbox = $("inbox");
  const reserve = !narrow && inbox.childElementCount ? inbox.offsetHeight + 28 : 0;
  const T = Math.min(170, Math.max(72, n * 34));
  flow.targetH = Math.max(narrow ? 280 : 360, n * 76 + 40, reserve ? Math.max(96, T + 46) + 36 + reserve : 0);
  // Never trust that a requested frame will come: browsers may hold them
  // back (background tabs). If none came for a while, draw a still picture
  // now and ask again, so the flow can't get stuck half-drawn or empty.
  const now = performance.now();
  const stalled = flow.running && now - flow.lastWall > 1500;
  if (document.hidden || stalled) settle();
  if (!flow.running || now - flow.lastWall > 400) {
    cancelAnimationFrame(flow.raf);
    flow.running = true;
    flow.last = 0;
    flow.raf = requestAnimationFrame(frame);
  }
}
new ResizeObserver(() => { flow.W = $("canvas").clientWidth; flow.dirty = true; kick(); }).observe($("canvas"));
document.addEventListener("visibilitychange", () => !document.hidden && kick());

// Canvas can't read CSS variables, so resolve the theme's colours to rgb()
// through a hidden probe. Re-run whenever the theme changes.
function resolveColors() {
  const probe = el("span", { hidden: true });
  document.body.append(probe);
  const read = (v) => { probe.style.color = `var(${v})`; return getComputedStyle(probe).color; };
  flow.colors = { accent: read("--accent"), serious: read("--serious"), critical: read("--critical"), ingress: read("--text-3") };
  probe.remove();
  flow.dirty = true;
  kick();
}

// ---------- backends table: the exact, accessible view of the same data ----------
const tableRefs = { key: null, rows: new Map() };
const SPARK_W = 80, SPARK_H = 28, SPARK_PAD = 3;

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

function buildTable() {
  tableRefs.rows.clear();
  const rows = state.backends.map((b) => {
    const name = b.name;
    const current = () => state.backends.find((x) => x.name === name);
    const setWeight = (delta) => act(() => api("PUT", `/backends/${encodeURIComponent(name)}/weight`, { weight: Math.max(0, current().weight + delta) }));
    const stop = (e) => e.stopPropagation(); // controls shouldn't also select the row
    const r = {
      chip: el("span"),
      platform: el("span", { class: "tag" }),
      route: el("span", { class: "tag route", title: "The address this backend serves" }),
      notes: el("span", { class: "notes" }),
      fill: el("div", { class: "share-fill" }),
      shareLabel: el("span", { class: "share-label" }),
      scale: el("span", { class: "scale", title: "The AI turned it down to this % of your weight" }),
      spark: buildSparkline(name),
      latency: el("span", { class: "spark-value" }),
      rate: el("span"),
      errors: el("span", { class: "sub-num" }),
      weight: el("span"),
      lock: el("button", { class: "switch", role: "switch", "aria-label": `Lock ${name}: keep the AI's hands off`,
        onclick: (e) => { stop(e); act(() => api("PUT", `/backends/${encodeURIComponent(name)}/lock`, { locked: !current().locked })); } }),
    };
    r.tr = el("tr", { onclick: () => select(name) },
      el("td", {}, el("span", { class: "name" }, name), el("div", { class: "under-name" }, r.chip, r.route, r.platform), r.notes),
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
    setText(r.route, routeLabel(b));
    r.route.hidden = !multiRoute();
    setText(r.notes, b.notes || "");
    setAttr(r.notes, "title", b.notes || "");
    r.notes.hidden = !b.notes;
    r.fill.style.width = b.share_percent + "%";
    setText(r.shareLabel, fmtPct(b.share_percent));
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
  renderFlow();
  renderTable();
}
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && state.selected && !document.querySelector(":popover-open, dialog[open]")) select(state.selected);
});

// ---------- control plane ----------
const listKeys = { pending: null, activity: null };
// "4s ago" labels: refreshed every poll without rebuilding their list.
function agoSpan(iso, prefix = "") {
  return el("span", { class: "ago", "data-time": iso, "data-prefix": prefix }, prefix + ago(iso));
}
function refreshAgo() {
  for (const s of document.querySelectorAll(".ago")) setText(s, s.dataset.prefix + ago(s.dataset.time));
}
function setPreview(p) {
  state.preview = p;
  renderFlow();
}

function renderControl() {
  const c = state.control;
  if (!c) return;
  for (const btn of $("mode").querySelectorAll("button")) setAttr(btn, "aria-checked", btn.dataset.mode === c.mode);
  const advisorName = c.advisor === "rules" ? "Built-in rules (no AI model needed)" : c.advisor.replace(/^ollama:/, "Local model ");
  setText($("advisor-name"), c.mode === "off" ? "Off: traffic follows your weights only" : advisorName);
  const meta = [`checks every ${c.interval}`];
  if (c.last_run) meta.push(`last answer ${ago(c.last_run)}` + (c.last_latency_ms >= 1 ? ` in ${fmtMs(c.last_latency_ms)}` : ", instant"));
  setText($("advisor-meta"), c.mode === "off" ? "" : meta.join(" · "));
  const errEl = $("advisor-error");
  errEl.hidden = !c.last_error;
  setText(errEl, c.last_error ? "Last call failed: " + c.last_error : "");

  // Suggestions float on the stage, next to the flow they would change.
  const shown = c.mode === "suggest" ? c.pending : [];
  const pendingKey = shown.map((p) => p.id).join(",");
  if (listKeys.pending !== pendingKey) {
    listKeys.pending = pendingKey;
    if (state.preview && !shown.some((p) => p.id === state.preview.id)) state.preview = null;
    const cards = shown.map((p) => {
      const down = p.to_scale < p.from_scale;
      const decide = (verb) => act(async () => {
        setPreview(null);
        await api("POST", `/control/suggestions/${p.id}/${verb}`, { backend: p.backend, to_scale: p.to_scale });
      });
      return el("article", { class: "suggestion", onmouseenter: () => setPreview(p), onmouseleave: () => setPreview(null),
        onfocusin: () => setPreview(p), onfocusout: () => setPreview(null) },
        el("span", { class: "eyebrow" }, "AI suggestion"),
        el("span", { class: "what" }, `${down ? "Turn down" : "Turn up"} ${p.backend}: ${p.from_scale}% → ${p.to_scale}%`),
        el("span", { class: "why" }, p.reason),
        el("span", { class: "by" }, `${p.advisor} · `, agoSpan(p.created_at), " · hover to preview"),
        el("div", { class: "actions" },
          el("button", { class: "btn primary", onclick: () => decide("approve") }, "Approve"),
          el("button", { class: "btn", onclick: () => decide("reject") }, "Reject")));
    });
    $("inbox").replaceChildren(...cards);
    kick(); // the stage makes room for the cards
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
          el("span", { class: "line" }, `${d.backend} ${d.from_scale}% → ${d.to_scale}%`),
          el("span", { class: "detail" }, d.reason),
          el("span", { class: "meta" }, `${d.by} · ${d.advisor} · `, agoSpan(d.time)));
      }
      const v = it.v;
      return el("li", { class: "vetoed" },
        el("span", { class: "line" }, `Blocked: ${v.action} ${v.backend}`),
        el("span", { class: "detail" }, `${v.veto}. The AI said: “${v.reason}”`),
        el("span", { class: "meta" }, `${v.advisor} · `, agoSpan(v.time)));
    });
    const emptyText = { off: "Nothing yet. Switch AI to Suggest to get recommendations.",
      suggest: "Nothing yet. Suggestions appear on the flow above when something needs you.",
      auto: "Nothing yet. In Auto, changes are applied within the guardrails and listed here." }[c.mode];
    $("activity").replaceChildren(...(lis.length ? lis : [el("p", { class: "empty" }, emptyText)]));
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

// ---------- settings ----------
// Saved in localStorage: a display preference, nothing secret.
const THEME_KEY = "unilb-theme", MOTION_KEY = "unilb-motion";
const store = {
  get: (k) => { try { return localStorage.getItem(k); } catch { return null; } },
  set: (k, v) => { try { localStorage.setItem(k, v); } catch { /* private mode */ } },
};
function applyTheme(choice) {
  if (choice === "light" || choice === "dark") document.documentElement.dataset.theme = choice;
  else delete document.documentElement.dataset.theme;
  for (const b of $("theme").querySelectorAll("button")) setAttr(b, "aria-checked", b.dataset.theme === choice);
  resolveColors();
}
$("theme").addEventListener("click", (e) => {
  const t = e.target.closest("button")?.dataset.theme;
  if (!t) return;
  store.set(THEME_KEY, t);
  applyTheme(t);
});
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", resolveColors);

function applyMotion(on) {
  flow.motion = on;
  setAttr($("motion"), "aria-checked", on);
  kick();
}
$("motion").addEventListener("click", () => {
  const on = !flow.motion;
  store.set(MOTION_KEY, on ? "on" : "off");
  applyMotion(on);
});
$("settings").addEventListener("toggle", (e) => {
  if (e.newState === "open") $("session-row").hidden = !sessionStorage.getItem(TOKEN_KEY);
});
$("forget-token").addEventListener("click", () => {
  sessionStorage.removeItem(TOKEN_KEY);
  $("settings").hidePopover();
  poll();
});

applyTheme(store.get(THEME_KEY) || "system");
const savedMotion = store.get(MOTION_KEY);
applyMotion(savedMotion ? savedMotion === "on" : !matchMedia("(prefers-reduced-motion: reduce)").matches);
fetch("healthz").then((r) => r.json()).then((h) => setText($("version"), `UniLB ${h.version}`)).catch(() => {});

// ---------- polling ----------
let failures = 0;
async function poll() {
  try {
    const [backends, control] = await Promise.all([api("GET", "/backends"), api("GET", "/control")]);
    state.backends = backends;
    state.control = control;
    record(backends);
    renderSummary();
    renderControl();
    renderFlow();
    renderTable();
    if (failures > 0) toast("Reconnected");
    failures = 0;
  } catch (err) {
    if (err instanceof AuthError) return; // the login dialog is showing
    if (++failures === 2) toast("Can't reach UniLB: is it running?");
  }
}
poll();
setInterval(poll, POLL_MS);

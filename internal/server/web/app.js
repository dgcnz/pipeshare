"use strict";
// pipeshare web UI: renders a dashboard spec (or an automatic stream view) and
// applies live rows from SSE.

const KEY = new URLSearchParams(location.search).get("k");
const DARK = matchMedia("(prefers-color-scheme: dark)").matches;
const $ = (sel) => document.querySelector(sel);

function url(path, params = {}) {
  const u = new URL(path, location.origin);
  if (KEY) u.searchParams.set("k", KEY);
  for (const [k, v] of Object.entries(params)) u.searchParams.set(k, v);
  return u;
}

async function api(path, params) {
  const r = await fetch(url(path, params));
  const j = await r.json();
  if (!r.ok) throw new Error(j.error + (j.hint ? `\n${j.hint}` : ""));
  return j;
}

function el(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) e[k] = v;
  e.append(...children);
  return e;
}

function setStatus(text, cls) {
  const s = $("#status");
  s.textContent = text;
  s.className = `status ${cls || ""}`;
}

// ---------- row filters ----------

// compileFilter turns a Vega expression (as used in Vega-Lite "filter"
// transforms) into a row predicate. Vega's code generator only allows
// expression syntax over `datum` and whitelisted functions, so specs can't
// run arbitrary script; Vega compiles chart expressions the same way.
const FILTER_FNS = ["isValid", "isNumber", "isString", "isBoolean", "isDate", "isArray", "isObject",
  "isRegExp", "indexof", "lastindexof", "slice", "replace", "reverse", "join", "toNumber",
  "toString", "toBoolean", "toDate", "inrange", "clamp", "pad", "truncate", "format"];

function compileFilter(expr) {
  const cg = vega.codegenExpression({ allowed: ["datum"], forbidden: [], fieldvar: "datum", globalvar: "_g" });
  const fns = {};
  for (const name of FILTER_FNS) {
    const f = vega.expressionFunction(name);
    if (typeof f === "function" && !(name in cg.functions)) {
      fns[name] = f;
      cg.functions[name] = `_f.${name}`;
    }
  }
  const { code } = cg(vega.parseExpression(expr));
  const fn = new Function("datum", "_f", "_g", `return (${code});`);
  return (row) => {
    try { return !!fn(row, fns, {}); } catch { return false; }
  };
}

// ---------- panels ----------

class Panel {
  constructor(spec, container) {
    this.spec = spec;
    this.window = spec.window || { chart: 10000, logs: 200, table: 50, images: 12, stat: 1000 }[spec.type];
    this.streams = spec.streams || [];
    this.rows = new Map(); // stream -> rows (oldest first)
    this.pendingAdd = [];
    this.pendingRemove = [];
    this.card = el("section", { className: "card" });
    const title = spec.title || "";
    if (title) this.card.append(el("h2", {}, title));
    this.body = el("div");
    this.card.append(this.body);
    container.append(this.card);
    this.keep = () => true;
    if (spec.filter) {
      try {
        this.keep = compileFilter(spec.filter);
      } catch (e) {
        this.keep = () => false;
        this.card.append(el("div", { className: "error" }, `filter error: ${e.message}`));
      }
    }
  }

  matches(stream) { return this.streams.includes(stream); }

  lastSeq(stream) {
    const rs = this.rows.get(stream);
    return rs && rs.length ? rs[rs.length - 1]._seq : 0;
  }

  async init() {}

  reset(rows) {
    this.pendingRemove.push(...[...this.rows.values()].flat());
    this.rows.clear();
    this.add(rows);
  }

  add(rows) {
    for (const row of rows) {
      if (row._seq <= this.lastSeq(row._stream) || !this.keep(row)) continue;
      const r = { ...row }; // own copy: Vega transforms mutate tuples in place
      let rs = this.rows.get(r._stream);
      if (!rs) this.rows.set(r._stream, (rs = []));
      rs.push(r);
      this.pendingAdd.push(r);
      if (rs.length > this.window) this.pendingRemove.push(...rs.splice(0, rs.length - this.window));
    }
  }

  // dropStream forgets a deleted stream so a recreated one (seq from 1) shows up.
  dropStream(stream) {
    const rs = this.rows.get(stream);
    if (!rs) return;
    this.pendingRemove.push(...rs);
    this.rows.delete(stream);
  }

  allRows() { return [...this.rows.values()].flat(); }

  flush() {}
}

class ChartPanel extends Panel {
  async init() {
    const inline = this.spec.vega.data !== undefined; // static chart with its own data
    const vl = inline ? { ...this.spec.vega } : { ...this.spec.vega, data: { name: "data" } };
    const single = vl.mark || vl.layer;
    if (single && vl.width === undefined) {
      vl.width = "container";
      // fit the whole chart (incl. legend and axes) inside the card
      if (vl.autosize === undefined) vl.autosize = { type: "fit-x", contains: "padding" };
    }
    if (vl.$schema === undefined) vl.$schema = "https://vega.github.io/schema/vega-lite/v6.json";
    this.body.className = "chart";
    try {
      const res = await vegaEmbed(this.body, vl, { actions: false, theme: DARK ? "dark" : undefined, renderer: "canvas" });
      this.view = res.view;
    } catch (e) {
      this.body.replaceChildren(el("div", { className: "error" }, `Vega-Lite error: ${e.message}`));
    }
  }

  flush() {
    if (!this.view || (!this.pendingAdd.length && !this.pendingRemove.length)) return;
    const removed = new Set(this.pendingRemove);
    const add = this.pendingAdd.filter((r) => !removed.has(r));
    const added = new Set(this.pendingAdd);
    const remove = this.pendingRemove.filter((r) => !added.has(r));
    this.pendingAdd = [];
    this.pendingRemove = [];
    // resize() forces a relayout so legends/axes grow with new data (e.g. new streams)
    this.view.change("data", vega.changeset().insert(add).remove(remove)).resize().runAsync();
  }
}

function logText(r) {
  const t = r.line ?? r.msg ?? r.message;
  if (typeof t === "string") return t;
  const { _stream, _seq, _ts, ...rest } = r;
  return JSON.stringify(rest);
}

class LogsPanel extends Panel {
  async init() {
    this.pre = el("pre", { className: "logs" });
    this.body.append(this.pre);
  }

  flush() {
    if (!this.pendingAdd.length && !this.pendingRemove.length) return;
    this.pendingAdd = [];
    this.pendingRemove = [];
    const rows = this.allRows().sort((a, b) => (a._ts < b._ts ? -1 : a._ts > b._ts ? 1 : a._seq - b._seq)).slice(-this.window);
    const atBottom = this.pre.scrollHeight - this.pre.scrollTop - this.pre.clientHeight < 30;
    this.pre.textContent = rows.map(logText).join("\n");
    if (atBottom) this.pre.scrollTop = this.pre.scrollHeight;
  }
}

class TablePanel extends Panel {
  async init() {
    this.wrap = el("div", { className: "tablewrap" });
    this.body.append(this.wrap);
  }

  flush() {
    if (!this.pendingAdd.length && !this.pendingRemove.length) return;
    this.pendingAdd = [];
    this.pendingRemove = [];
    const rows = this.allRows().sort((a, b) => (a._ts > b._ts ? -1 : a._ts < b._ts ? 1 : b._seq - a._seq)).slice(0, this.window);
    const cols = new Set();
    for (const r of rows) for (const k of Object.keys(r)) if (!k.startsWith("_")) cols.add(k);
    cols.add("_seq");
    cols.add("_ts");
    const fmt = (v) => (v === undefined ? "" : typeof v === "object" ? JSON.stringify(v) : String(v));
    const table = el("table", {},
      el("thead", {}, el("tr", {}, ...[...cols].map((c) => el("th", {}, c)))),
      el("tbody", {}, ...rows.map((r) => el("tr", {}, ...[...cols].map((c) => el("td", {}, fmt(r[c])))))));
    this.wrap.replaceChildren(table);
  }
}

class MarkdownPanel extends Panel {
  async init() {
    this.body.className = "markdown";
    // Sanitize: dashboards may be viewed by people other than their author.
    this.body.innerHTML = DOMPurify.sanitize(marked.parse(this.spec.text));
  }
}

const VIDEO = /\.(mp4|webm)(\?|$)/i;
const SAFE_URL = /^(https?:\/\/|\/(?!\/))/i; // http(s) or same-origin path; never javascript: etc.

class ImagesPanel extends Panel {
  async init() {
    this.field = this.spec.field || "image";
    this.grid = el("div", { className: "media-grid" });
    this.body.append(this.grid);
  }

  flush() {
    if (!this.pendingAdd.length && !this.pendingRemove.length) return;
    this.pendingAdd = [];
    this.pendingRemove = [];
    const rows = this.allRows()
      .filter((r) => typeof r[this.field] === "string")
      .sort((a, b) => (a._ts > b._ts ? -1 : a._ts < b._ts ? 1 : b._seq - a._seq))
      .slice(0, this.window);
    const items = rows.map((r) => {
      const src = r[this.field];
      if (!SAFE_URL.test(src)) return el("figure", {}, el("figcaption", { className: "error" }, `unsupported URL: ${src.slice(0, 80)}`));
      const media = VIDEO.test(src)
        ? el("video", { src, controls: true, muted: true, loop: true, preload: "metadata" })
        : el("a", { href: src, target: "_blank", rel: "noopener" }, el("img", { src, loading: "lazy", alt: "" }));
      const caption = Object.entries(r)
        .filter(([k, v]) => k !== this.field && !k.startsWith("_") && typeof v !== "object")
        .map(([k, v]) => `${k}=${v}`).join(" ");
      return el("figure", {}, media, el("figcaption", {}, caption));
    });
    this.grid.replaceChildren(...items);
  }
}

// StatPanel shows the latest value of each field per stream (like W&B run
// summaries). Rows may have different shapes, so each field takes the newest
// row that has it. Conditions (e.g. "converged") are computed by the producer.
function fmtStat(v) {
  if (v === undefined || v === null) return el("span", { className: "stat-none" }, "–");
  if (typeof v === "boolean") return el("span", { className: v ? "stat-true" : "stat-false" }, v ? "✓ true" : "✗ false");
  if (typeof v === "number") {
    const a = Math.abs(v);
    const s = Number.isInteger(v) ? v.toLocaleString("en-US")
      : a !== 0 && (a < 1e-3 || a >= 1e6) ? v.toExponential(3) : String(Number(v.toPrecision(4)));
    return el("span", {}, s);
  }
  return el("span", {}, typeof v === "object" ? JSON.stringify(v) : String(v));
}

class StatPanel extends Panel {
  async init() {
    this.box = el("div", { className: "stat" });
    this.body.append(this.box);
  }

  latest(rows, field) {
    for (let i = rows.length - 1; i >= 0; i--) if (rows[i][field] !== undefined) return rows[i][field];
    return undefined;
  }

  flush() {
    if (!this.pendingAdd.length && !this.pendingRemove.length) return;
    this.pendingAdd = [];
    this.pendingRemove = [];
    const { fields, by } = this.spec;
    const rows = this.allRows().sort((a, b) => (a._ts < b._ts ? -1 : a._ts > b._ts ? 1 : a._seq - b._seq));
    if (!by) { // big tiles: the latest value of each field
      this.box.replaceChildren(el("div", { className: "stat-tiles" }, ...fields.map((f) =>
        el("div", { className: "stat-tile" }, el("div", { className: "stat-value" }, fmtStat(this.latest(rows, f))),
          el("div", { className: "stat-label" }, f)))));
      return;
    }
    // one line per value of `by`, sorted (numbers inside strings compare numerically)
    const groups = new Map();
    for (const r of rows) {
      if (r[by] === undefined) continue;
      const k = String(r[by]);
      if (!groups.has(k)) groups.set(k, []);
      groups.get(k).push(r);
    }
    this.box.replaceChildren(el("table", {},
      el("thead", {}, el("tr", {}, el("th", {}, by), ...fields.map((f) => el("th", {}, f)))),
      el("tbody", {}, ...[...groups].sort(([a], [b]) => a.localeCompare(b, undefined, { numeric: true })).map(([k, rs]) => el("tr", {}, el("td", {}, k),
        ...fields.map((f) => el("td", {}, fmtStat(this.latest(rs, f)))))))));
  }
}

const PANELS = { chart: ChartPanel, logs: LogsPanel, table: TablePanel, images: ImagesPanel, stat: StatPanel, markdown: MarkdownPanel };

// ---------- dashboard ----------

// fetchSnapshot loads every panel's rows; applySnapshot installs them. They are
// separate so a superseded (stale) fetch can be discarded without touching state.
function fetchSnapshot(panels) {
  return Promise.all(panels.map((p) => (p.streams.length
    ? api("/api/rows", { streams: p.streams.join(","), limit: p.window })
    : null)));
}

function applySnapshot(panels, results) {
  panels.forEach((p, i) => {
    const j = results[i];
    if (!j) return;
    p.reset(j.rows);
    if (!j.rows.length && !p.empty) {
      p.empty = el("div", { className: "empty" }, "No data yet; waiting for rows…");
      p.card.append(p.empty);
    } else if (j.rows.length && p.empty) {
      p.empty.remove();
      p.empty = null;
    }
  });
}

async function render(spec) {
  document.title = `${spec.title || "dashboard"} · pipeshare`;
  $("#title").textContent = spec.title || "";
  const main = $("#main");
  if (spec.layout && spec.layout.length) {
    // The layout is CSS grid-template-areas verbatim (validated on apply).
    const rows = spec.layout.map((r) => r.trim().split(/\s+/));
    main.classList.add("grid-layout");
    main.style.gridTemplateAreas = rows.map((r) => `"${r.join(" ")}"`).join(" ");
    main.style.gridTemplateColumns = `repeat(${rows[0].length}, minmax(0, 1fr))`;
  }
  const panels = spec.panels.map((ps) => new (PANELS[ps.type])(ps, main));
  // Grid areas only with a layout: without one, named areas that don't exist
  // would stack every panel with an id into the same cell.
  if (spec.layout && spec.layout.length) panels.forEach((p) => { p.card.style.gridArea = p.spec.id; });
  await Promise.all(panels.map((p) => p.init()));

  let dirty = false;
  setInterval(() => {
    if (!dirty) return;
    dirty = false;
    panels.forEach((p) => p.flush());
  }, 250);

  const all = [...new Set(spec.panels.flatMap((p) => p.streams || []))].join(",");
  if (!all) { // nothing streams into this dashboard
    setStatus("static", "");
    return;
  }

  // Subscribe first, then snapshot on every (re)connect while buffering live
  // events, so no row can fall between the snapshot and the subscription.
  const apply = ({ event, data }) => {
    for (const p of panels) {
      if (!p.matches(data.stream)) continue;
      if (event === "reset") { p.dropStream(data.stream); continue; }
      if (p.empty) { p.empty.remove(); p.empty = null; }
      p.add(data.rows);
    }
    dirty = true;
  };
  let buffer = null; // non-null while a snapshot is in flight
  let generation = 0; // bumps on every (re)connect; older snapshots are discarded
  const onEvent = (event) => (ev) => {
    const msg = { event, data: JSON.parse(ev.data) };
    if (buffer) buffer.push(msg); else apply(msg);
  };
  const es = new EventSource(url("/api/live", { streams: all }));
  es.addEventListener("rows", onEvent("rows"));
  es.addEventListener("reset", onEvent("reset"));
  es.onopen = async () => {
    const mine = ++generation;
    const pending = (buffer = []);
    let results;
    try {
      results = await fetchSnapshot(panels);
    } catch (e) {
      if (mine === generation) {
        buffer = null; // keep applying live rows even without history
        setStatus(`error: ${e.message}`, "down");
      }
      return;
    }
    if (mine !== generation) return; // a newer connection owns the state now
    applySnapshot(panels, results);
    buffer = null;
    pending.forEach(apply); // add() skips rows the snapshot already has
    setStatus("live", "live");
    dirty = true;
  };
  es.onerror = () => setStatus("reconnecting…", "down");

  const feeds = async () => {
    try { showFeeds(panels, await api("/api/streams")); } catch { /* next poll retries */ }
  };
  feeds();
  setInterval(feeds, 60000);
}

// showFeeds notes on each panel whose feeds are no longer running whether
// they ended (input finished) or stopped unexpectedly (push went silent), so a
// finished or dead dashboard doesn't look like a live one.
function showFeeds(panels, streams) {
  const byId = new Map(streams.map((s) => [s.id, s]));
  for (const p of panels) {
    const ss = p.streams.map((id) => byId.get(id)).filter(Boolean);
    const n = (state) => ss.filter((s) => s.push === state).length;
    const last = ss.map((s) => s.last_ts).filter(Boolean).sort().pop();
    let text = "", cls = "feed-note";
    if (n("lost") && n("running")) {
      text = `${n("lost")} of ${ss.length} feeds stopped unexpectedly`;
      cls += " bad";
    } else if (ss.length && !n("running") && n("never") < ss.length) {
      text = n("lost") ? `feed stopped unexpectedly · last row ${ago(last)}` : `feed finished · last row ${ago(last)}`;
      if (n("lost")) cls += " bad";
    }
    if (!text) { p.feed?.remove(); p.feed = null; continue; }
    if (!p.feed) p.card.append((p.feed = el("div")));
    p.feed.className = cls;
    p.feed.textContent = text;
    p.feed.title = "From the push heartbeat: \"finished\" means the pushed command's output ended; \"stopped unexpectedly\" means the push went silent (killed, crashed or failing).";
  }
}

// Automatic view for /s/<stream>: numeric fields as charts, plus logs and table.
function streamSpec(name, info, rows) {
  const numeric = info.fields.filter((f) => rows.some((r) => typeof r[f] === "number"));
  const x = ["step", "iter", "iteration", "epoch", "time", "t"].find((f) => numeric.includes(f)) || "_seq";
  const ys = numeric.filter((f) => f !== x).slice(0, 8);
  const panels = [];
  if (ys.length) {
    panels.push({
      type: "chart", streams: [name],
      vega: {
        repeat: ys, columns: Math.min(ys.length, 3),
        spec: {
          mark: { type: "line", tooltip: true }, width: 300, height: 180,
          encoding: { x: { field: x, type: "quantitative" }, y: { field: { repeat: "repeat" }, type: "quantitative" } },
        },
      },
    });
  }
  const MEDIA = /\.(png|jpe?g|gif|webp|svg|mp4|webm)(\?|$)/i;
  const media = info.fields.find((f) => rows.some((r) => typeof r[f] === "string" && MEDIA.test(r[f])));
  if (media) panels.push({ type: "images", streams: [name], field: media });
  panels.push({ type: "logs", streams: [name] });
  panels.push({ type: "table", streams: [name] });
  return { title: name, panels };
}

function ago(ts) {
  if (!ts) return "no data yet";
  const sec = (Date.now() - Date.parse(ts)) / 1000;
  if (sec < 60) return "just now";
  if (sec < 3600) return `${Math.floor(sec / 60)}m ago`;
  if (sec < 172800) return `${Math.floor(sec / 3600)}h ago`;
  return `${Math.floor(sec / 86400)}d ago`;
}

// Index: dashboards, then streams in use, then orphaned streams (no dashboard
// shows them and no push feeds them), each newest activity first.
async function index() {
  $("#title").textContent = "";
  const [streams, dashboards] = await Promise.all([api("/api/streams"), api("/api/dashboards")]);
  const link = (p, n) => el("a", { href: url(p).pathname + url(p).search }, n);
  const main = $("#main");
  const section = (title, items, empty) => main.append(el("section", { className: "card" }, el("h2", {}, title),
    items.length ? el("ul", { className: "index" }, ...items) : el("div", { className: "empty" }, empty)));
  const streamItem = (s) => el("li", {}, link(`/s/${s.id}`, s.id),
    el("span", { className: "meta" }, [`${s.rows} rows`, `last row ${ago(s.last_ts)}`, { running: "push running", lost: "push lost", ended: "push ended" }[s.push],
      s.used_by.length && `in ${s.used_by.join(", ")}`, s.fields.join(", ")].filter(Boolean).join(" · ")));
  section("Dashboards", dashboards.map((d) => el("li", {}, link(`/d/${d.name}`, d.name),
    el("span", { className: "meta" }, `${d.streams} streams · ${d.running} pushing · last row ${ago(d.last_ts)}`))),
    "none yet: pipeshare dash apply <name> -f spec.json");
  const orphan = (s) => !s.used_by.length && !s.live;
  section("Streams", streams.filter((s) => !orphan(s)).map(streamItem), "none in use");
  const orphans = streams.filter(orphan);
  section(`Orphaned streams (${orphans.length})`, orphans.map(streamItem),
    "none: every stream is shown by a dashboard or fed by a running push");
  if (orphans.length) {
    main.lastChild.append(el("div", { className: "meta-note" }, "No dashboard, no running push. Clean up with: pipeshare stream rm --orphans"));
  }
  setStatus("", "");
}

async function main() {
  if (KEY) $("#home").href = `/?k=${encodeURIComponent(KEY)}`;
  const [, kind, name] = location.pathname.split("/");
  try {
    if (kind === "d") {
      const d = await api(`/api/dashboards/${encodeURIComponent(name)}`);
      await render(d.spec);
    } else if (kind === "s") {
      const s = await api(`/api/streams/${encodeURIComponent(name)}`, { limit: 200 });
      await render(streamSpec(name, s.stream, s.rows));
    } else {
      await index();
    }
  } catch (e) {
    $("#main").append(el("div", { className: "card error" }, e.message));
    setStatus("error", "down");
  }
}

main();

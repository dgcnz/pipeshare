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

function globRe(p) {
  const esc = p.replace(/[.+^${}()|[\]\\]/g, "\\$&").replace(/\*/g, ".*").replace(/\?/g, ".");
  return new RegExp(`^${esc}$`);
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

// ---------- panels ----------

class Panel {
  constructor(spec, container) {
    this.spec = spec;
    this.window = spec.window || { chart: 10000, logs: 200, table: 50 }[spec.type];
    this.res = spec.streams.map(globRe);
    this.rows = new Map(); // stream -> rows (oldest first)
    this.pendingAdd = [];
    this.pendingRemove = [];
    this.card = el("section", { className: "card" });
    const title = spec.title || "";
    this.card.append(el("h2", {}, title, " ", el("span", { className: "sub" }, spec.streams.join(", "))));
    this.body = el("div");
    this.card.append(this.body);
    container.append(this.card);
  }

  matches(stream) { return this.res.some((r) => r.test(stream)); }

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
    for (const r of rows) {
      if (r._seq <= this.lastSeq(r._stream)) continue;
      let rs = this.rows.get(r._stream);
      if (!rs) this.rows.set(r._stream, (rs = []));
      rs.push(r);
      this.pendingAdd.push(r);
      if (rs.length > this.window) this.pendingRemove.push(...rs.splice(0, rs.length - this.window));
    }
  }

  allRows() { return [...this.rows.values()].flat(); }

  flush() {}
}

class ChartPanel extends Panel {
  async init() {
    const vl = { ...this.spec.vega, data: { name: "data" } };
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
    const multi = this.rows.size > 1;
    const rows = this.allRows().sort((a, b) => (a._ts < b._ts ? -1 : a._ts > b._ts ? 1 : a._seq - b._seq)).slice(-this.window);
    const atBottom = this.pre.scrollHeight - this.pre.scrollTop - this.pre.clientHeight < 30;
    this.pre.textContent = rows.map((r) => (multi ? `[${r._stream}] ` : "") + logText(r)).join("\n");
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
    const cols = new Set(this.rows.size > 1 ? ["_stream"] : []);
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

const PANELS = { chart: ChartPanel, logs: LogsPanel, table: TablePanel };

// ---------- dashboard ----------

async function snapshot(panels) {
  await Promise.all(panels.map(async (p) => {
    const j = await api("/api/rows", { streams: p.spec.streams.join(","), limit: p.window });
    p.reset(j.rows);
    if (!j.streams.length && !p.empty) {
      p.empty = el("div", { className: "empty" }, "No matching streams yet; waiting for data…");
      p.card.append(p.empty);
    } else if (j.streams.length && p.empty) {
      p.empty.remove();
      p.empty = null;
    }
  }));
}

async function render(spec) {
  document.title = `${spec.title || "dashboard"} · pipeshare`;
  $("#title").textContent = spec.title || "";
  const main = $("#main");
  const panels = spec.panels.map((ps) => new (PANELS[ps.type])(ps, main));
  await Promise.all(panels.map((p) => p.init()));
  await snapshot(panels);
  panels.forEach((p) => p.flush());

  let dirty = false;
  setInterval(() => {
    if (!dirty) return;
    dirty = false;
    panels.forEach((p) => p.flush());
  }, 250);

  const all = [...new Set(spec.panels.flatMap((p) => p.streams))].join(",");
  const es = new EventSource(url("/api/live", { streams: all }));
  let lost = false;
  es.onopen = async () => {
    setStatus("live", "live");
    if (lost) { // re-snapshot after a reconnect instead of replaying missed rows
      lost = false;
      await snapshot(panels);
      dirty = true;
    }
  };
  es.onerror = () => { lost = true; setStatus("reconnecting…", "down"); };
  es.addEventListener("rows", (ev) => {
    const { stream, rows } = JSON.parse(ev.data);
    for (const p of panels) {
      if (!p.matches(stream)) continue;
      if (p.empty) { p.empty.remove(); p.empty = null; }
      p.add(rows);
    }
    dirty = true;
  });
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
  panels.push({ type: "logs", streams: [name] });
  panels.push({ type: "table", streams: [name] });
  return { title: name, panels };
}

async function index() {
  $("#title").textContent = "";
  const [streams, dashboards] = await Promise.all([api("/api/streams"), api("/api/dashboards")]);
  const link = (p, n) => el("a", { href: url(p).pathname + url(p).search }, n);
  const main = $("#main");
  main.append(el("section", { className: "card" }, el("h2", {}, "Dashboards"),
    dashboards.length ? el("ul", { className: "index" }, ...dashboards.map((d) => el("li", {}, link(`/d/${d.name}`, d.name), el("span", { className: "meta" }, d.updated_at))))
      : el("div", { className: "empty" }, "none yet: pipeshare apply <name> -f spec.json")));
  main.append(el("section", { className: "card" }, el("h2", {}, "Streams"),
    streams.length ? el("ul", { className: "index" }, ...streams.map((s) => el("li", {}, link(`/s/${s.name}`, s.name), el("span", { className: "meta" }, `${s.rows} rows · ${s.fields.join(", ")}`))))
      : el("div", { className: "empty" }, "none yet: cmd | pipeshare push <stream>")));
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

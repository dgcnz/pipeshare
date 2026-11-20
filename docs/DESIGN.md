# pipeshare — design

Living document. Records decisions, the reasoning behind them, and what is deliberately deferred.
Update it when a decision changes; keep it short.

See the [design Q&A](DESIGN_QA.md) for the reasoning behind the core workflow and
what evidence would make us revisit it.

## 1. Product in one paragraph

`cmd | pipeshare push <stream>` sends JSONL to a self-hosted server. Dashboards are declarative
specs (Vega-Lite charts in a small JSON wrapper) that reference streams by name or glob and render
live at a stable URL. Coding agents are the primary users: they write the glue (`parse.py`), push,
`apply` a dashboard, and hand the user a URL.

The core loop to prove: **pipe structured data → live URL → compose a dashboard**, measurably easier
than existing tools (see §9).

## 2. Design principles

1. **Tiny, standard interface.** JSONL in, Vega-Lite out, plain HTTP that `curl` can drive. If an
   agent can solve it with a 5-line script, pipeshare does not get a feature for it.
2. **Token-efficient by construction.** Short `--help` with examples, docs on demand, one-line
   default output, capped reads. Nothing loaded into agent context up front (CLI before MCP).
3. **No imposed workflow.** No project/run hierarchy; pushing to a new name creates the stream.
4. **Idempotent and safe to retry.** `apply` is keyed by name; every write supports `--dry-run`.
5. **Never break the producer.** pipeshare must not block or kill the process feeding it.
6. **A live view, not a record.** Dashboards and streams are temporary views of work in progress;
   the source of truth stays in log files, checkpoints and experiment trackers (W&B, …). pipeshare
   is not an experiment tracker: no history guarantees, no upserts, no cross-run archives.
   Retention trimming is fine; cleanup (delete the dashboard, then orphaned streams) is normal use.
7. **Invent only for data binding; borrow standards for presentation.** pipeshare's own concepts
   are about which rows reach which panel (`streams`, `window`, panel types). Anything
   presentational uses an existing standard verbatim: Vega-Lite (charts), Markdown (text), CSS
   `grid-template-areas` (layout). No home-made styling vocabulary (e.g. `width: "third"`), and
   no free-form CSS/Tailwind classes (unvalidatable, need a runtime, leak toward arbitrary HTML).

## 3. Data model

**Stream**: named, append-only sequence of JSON objects. Created on first push.
Name: `[A-Za-z0-9._-]{1,128}`.

Each stored record is the user's object plus server fields, namespaced with `_` so they never
collide with user fields:

| field     | meaning                                          |
|-----------|--------------------------------------------------|
| `_seq`    | per-stream monotonically increasing integer      |
| `_ts`     | server ingestion time (RFC 3339, UTC)            |
| `_stream` | stream name (added when rows are served)         |

Event time is whatever the user puts in their object (`step`, `time`, …); `_ts` is ingestion time.

**Input contract**: one JSON *object* per line, at most 1 MiB, with no field names starting with
`_` (reserved for server fields). Blank lines are skipped. Anything else is rejected with the line
number — silently wrapping bad lines would make a broken parser look like a working dashboard.
The CLI skips (and warns about) bad lines rather than stopping the producer.

**Routing**: `push` without a stream name sends each row to the stream named by its `_stream`
field (the one `_` field with a meaning on input; removed before storing, other fields keep their
order). For one process feeding many streams, e.g. a collector polling many runs. Rows from `get`
output therefore round-trip into `push`.

**Retention**: per-stream cap on rows (default 1,000,000, oldest trimmed). Configurable on `serve`.

**Dashboard**: named spec, stored as JSON, decoupled from streams. A dashboard may reference
streams that do not exist yet; it fills in when they appear.

## 4. Dashboard spec

```json
{
  "title": "Loss comparison",
  "panels": [
    {
      "type": "chart",
      "streams": ["exp-*"],
      "window": 10000,
      "vega": {
        "mark": "line",
        "encoding": {
          "x": {"field": "step", "type": "quantitative"},
          "y": {"field": "loss", "type": "quantitative"},
          "color": {"field": "_stream"}
        }
      }
    },
    {"type": "logs", "streams": ["exp-42"], "window": 200},
    {"type": "table", "streams": ["exp-42"], "window": 50}
  ]
}
```

- `vega` is a plain Vega-Lite spec **without** top-level `data`; pipeshare injects the rows as a
  named dataset `data`. Everything else in Vega-Lite works as documented — agents already know it.
  Layers may carry their own inline data (e.g. a reference line).
- A chart **without** `streams` is static: it must bring inline data, `{"values": [...]}` or
  `{"url": "/a/<hash>.csv"}` (an uploaded file).
- `streams` is a list of names or globs (`*`, `?`). Rows from all matches are merged; `_stream`
  tells them apart (color by `_stream` to compare runs).
- `window` bounds how many recent rows per stream are loaded (default 10,000). This is the MVP's
  only large-data mechanism; no promise of arbitrary large-data semantics.
- Panel types: `chart` (Vega-Lite), `logs` (renders `line` / `msg` / whole object as text),
  `table`, `images` (grid of image/video URLs from a row `field`, default `image`), `stat` (latest
value of each of `fields` per stream, newest row that has the field; booleans as ✓/✗; like W&B
run summaries), `markdown`
  (`text`, no streams; rendered with marked and sanitized with DOMPurify). Each type accepts only
  its own keys; unknown keys get did-you-mean errors.

**Files (assets)**: `pipeshare upload <file>` stores a file under a random 128-bit id in
`<data>/assets/` and prints `/a/<id>.<ext>`. Rows reference that path; `images` panels, markdown and
Vega-Lite (`image` mark, `data.url`) can use it. Allowed: png jpg gif webp svg mp4 webm csv json
txt, ≤ 100 MiB. Asset URLs contain a random id (not a content hash: hashes of small, predictable files
can be guessed — GPT-6 Astra review), so they are served **without** the read key
(like share links), with `Content-Security-Policy: sandbox` and `nosniff` so an uploaded SVG can
never run script in the pipeshare origin.

**Filter**: optional per-panel `filter`, a Vega expression over `datum` (the language of Vega-Lite
filter transforms), selecting which rows reach the panel; applied after `window`. Meant for streams
that mix row shapes (step rows, eval rows, log lines). Compiled in the browser with Vega's own
expression code generator (expression syntax only, whitelisted functions), the same sandbox Vega
uses for chart expressions. Compile errors show in the panel; the server does not parse them.

**Layout**: optional dashboard-level `layout` in CSS `grid-template-areas` syntax: one string per
row, one panel `id` per equal-width cell, `.` for empty. Repeating an id makes that one panel span
the cells (must be a rectangle). With a layout every panel needs an `id` and must be placed;
without one, panels stack in a single column. Narrow screens stack in panel order. Column widths
are always equal (no `grid-template-columns`); proportions come from repetition (`"a b b"`).
Single-view charts without `width` fill their panel; height is Vega-Lite's (`height`, default 300).

**Validation** (`apply`, also with `--dry-run`):
- *Errors* (reject): bad JSON, unknown panel type, missing/invalid fields of the wrapper,
  `vega.data` present, invalid stream pattern.
- *Warnings* (accept): an encoded field missing from matched streams, with did-you-mean against
  observed fields ("`los` not found in exp-41, exp-42; did you mean `loss`?"); a pattern that
  currently matches no streams.

## 5. HTTP API

| method | path                          | purpose                                              |
|--------|-------------------------------|------------------------------------------------------|
| POST   | `/api/streams/{name}`         | append NDJSON body → `{"accepted":n,"last_seq":s}`  |
| GET    | `/api/streams`                | list streams (name, rows, last_ts, fields)           |
| GET    | `/api/streams/{name}`         | stream info + recent rows (`?limit=`, `?after=seq`)  |
| DELETE | `/api/streams/{name}`         | delete stream                                        |
| PUT    | `/api/dashboards/{name}`      | create/replace spec (`?dry_run=1`) → url + warnings  |
| GET    | `/api/dashboards[/{name}]`    | list / fetch specs                                   |
| DELETE | `/api/dashboards/{name}`      | delete dashboard                                     |
| GET    | `/api/rows?streams=a,exp-*`   | recent rows of all matching streams (`?limit=`)      |
| GET    | `/api/live?streams=a,exp-*`   | SSE: new rows for matching streams                   |
| GET    | `/d/{name}`, `/s/{name}`      | dashboard page / default page for a single stream    |
| POST   | `/api/assets?name=f.png`      | upload a file (raw body) → `{"url":"/a/<hash>.png"}` |
| GET    | `/a/{hash.ext}`               | uploaded file (no read key needed)                   |
| GET    | `/llms.txt`                   | same text as `pipeshare docs`                        |

Errors are JSON `{"error": "...", "hint": "..."}` with an actionable hint.

**Live updates**: SSE. The browser subscribes first and, on every (re)connect, buffers live events
while it fetches a bounded snapshot, then applies the buffered rows with `_seq` greater than what it
has (per stream). No cross-stream replay cursor. One SSE connection per page. The server publishes
inside the store's write lock, so subscribers see each stream's batches in commit order. Deleting
a stream sends a `reset` event so open pages accept the recreated stream (whose `_seq` restarts).
`_ts` has a fixed width so it sorts correctly as a string.

**Limits**: reads reject results over 200k rows (streams × window) or 256 MiB; SSE writes have
deadlines; the CLI batches at most 1000 lines / 4 MiB per request (server limit 32 MiB) and buffers
at most 10k lines / 64 MiB while the server is unreachable. Snapshots after a reconnect carry a
generation number; a superseded snapshot is discarded. A fatal push error (e.g. bad token) is
printed immediately, and the CLI keeps draining stdin.

**Idempotent ingest**: the CLI sends `Pipeshare-Batch: <producer-id>:<n>`, numbering its batches
0, 1, 2, … and sending them in order. The server stores the highest applied batch per
(stream, producer) and acknowledges any batch at or below it as a duplicate, so a retry stays safe
no matter how many batches other producers send meanwhile. Requests without the header just append.

## 6. CLI

```
pipeshare serve [--addr 127.0.0.1:8080] [--data ./pipeshare-data]
pipeshare push <stream> [--tee]          # stdin JSONL → stream
pipeshare apply <name> -f spec.json [--dry-run]
pipeshare get <stream|dashboard> [--limit N]
pipeshare ls
pipeshare rm <stream|dashboard>
pipeshare upload <file>...                # prints one /a/<hash>.<ext> path per file
pipeshare docs                            # whole manual, < 2k tokens
pipeshare schema                          # JSON Schema of the dashboard spec
```

- Config: `PIPESHARE_URL`/`PIPESHARE_TOKEN`, else `~/.config/pipeshare/server.json` (see §7).
- Data dir default: `~/.local/share/pipeshare` (absolute path printed by `serve`).
- Default output is one line, e.g. `ok exp-42 1532 rows http://host/s/exp-42`; `--json` for machines.
- No interactive prompts. Exit codes: 0 ok, 1 usage/validation error, 2 server unreachable.
- `push` behaviour when the server is down: keep a bounded in-memory buffer (default 10k lines),
  retry with backoff, drop oldest with a stderr warning on overflow. **Never blocks stdin for
  long** (a blocked pipe can stall a training job). On stdin EOF, flush with a timeout and exit.
- `--tee` copies stdin to stdout so the user still sees their logs.

## 7. Auth

- **Always on**, including localhost: cluster login nodes are shared, and without a token any
  website could POST to a local server (no CORS preflight for simple requests) or read it via
  DNS rebinding.
- `serve` creates a **write token** and a **read key** (persisted in `<data>/auth.json`) and writes
  `~/.config/pipeshare/server.json` (mode 0600) with the URL and token. The CLI uses
  `PIPESHARE_URL`/`PIPESHARE_TOKEN` if set, else that file; on clusters with a shared home
  directory compute nodes therefore need no setup. Missing/mismatched config fails with a hint.
- Writes require `Authorization: Bearer <token>`. Pages and reads require `?k=<read key>` (or the
  token); URLs printed by the CLI include it, so a URL is shareable read-only.
- One server per person is the supported setup; no per-server token mapping, no opt-out flag.
- Later (if needed): key rotation, per-stream / prefix-scoped tokens.

## 8. Stack

- **Go**, single binary (`CGO_ENABLED=0`): static, runs on old-glibc HPC nodes, frontend embedded.
- **SQLite** (WAL) via `modernc.org/sqlite` (pure Go). One batching writer.
- **SSE** for live updates.
- **Frontend (MVP)**: one embedded HTML/JS page plus vendored `vega`, `vega-lite`, `vega-embed`.
  No Node build step, so `go build` alone produces the binary. Move to React + Vite + shadcn only
  when the UI outgrows a single page.

Deployment reality: "no web app deployment" means *given a running pipeshare server*. Typical setup
is `pipeshare serve` on a lab machine / cluster login node reachable from compute nodes (outbound
HTTP only), viewed from a laptop via the read-key URL or an SSH tunnel.

## 9. Agent evaluation

The top priority (LLM-friendliness) is measured, not asserted. `evals/` holds tasks such as
"here are 3 training logs; make a dashboard comparing their losses", run with Claude Code and Codex
given only that `pipeshare` is installed. Record: first-attempt success, repair turns, tokens,
wall time. Compare against Trackio and a "write your own HTML" baseline.

## 10. Deferred (until there is a demonstrated need)

- Pixel-aware downsampling (M4 / LTTB) for the simple line-chart subset; uPlot fast path.
- Markdown / MDX-like dashboards with whitelisted components.
- MCP server (generate from the same schema as the CLI).
- Scoped tokens, revocable share links, multi-user.
- Proper enums (declared values with meaning, e.g. for run status), replacing ad-hoc string
  heuristics; design TBD.
- Arbitrary HTML artifacts (not a focus).
- Asset garbage collection (assets are kept even when no row references them).

## 11. Milestones

- [x] M0 design (this doc)
- [x] M1 core loop: `serve`, `push`, stream page updating live
- [x] M2 dashboards: `apply` + validation, Vega-Lite rendering, globs, `docs`/`schema`
- [x] M3 robustness: retention, auth, push buffering/retries/idempotency (first pass)
- [x] M3.5 richer dashboards: markdown panels, inline/static chart data, file uploads, images panel
- [ ] M4 agent eval harness and first results

- [x] Review fixes (GPT-6 Astra code review): per-producer idempotency high-water mark, random
  asset ids, byte budgets (CLI buffer, reads), generation-guarded snapshots, immediate fatal push
  errors, drain deadline.
- [x] Review fixes (fresh-eyes code review): byte-capped batches, reserved `_` fields, ordered
  publish, subscribe-then-snapshot, per-panel row copies, stream reset events, fixed-width `_ts`,
  always-on auth, request/row limits, glob syntax limited to `*`/`?`, push integration tests.

Known gaps:
- Auto stream view (`/s/<name>`) picks chart fields once at page load and charts every numeric
  field (including ids).
- No total disk quota for uploads; no asset garbage collection.
- Spec problems that only show when rendering (bad `filter` expression, invalid Vega-Lite, a panel
  that ends up with 0 rows) are not reported back to the CLI; `--dry-run` checks structure only.
  Raised by three agents/reviews so far. **Next**: the page reports render errors and per-panel row
  counts to the server, and `pipeshare get <dashboard>` shows them.
- With `--retain` smaller than a panel's `window`, the live view can hold more rows than a reload
  shows (only with non-default retention; accepted).
- No release/build tooling (cross-compiled binaries) yet.

## 12. Decision log

- Input is strict JSONL; no auto-parsing of `key=value` logs (agents write `parse.py`).
- Malformed lines are rejected, not wrapped (GPT-6 Astra review).
- Streams and dashboards are decoupled; globs kept because cross-run comparison is the core use case.
- Vega-Lite rather than a custom chart DSL or presets; ship example specs instead.
- Server-side downsampling deferred: it conflicts with arbitrary Vega-Lite transforms. Use bounded
  windows for now.
- Snapshot-on-reconnect instead of durable cross-stream replay.
- Missing data produces warnings, not errors (dashboards may precede their streams).
- `stat` shows strings as plain text. A hardcoded "status word → color" heuristic was tried and
  removed: it styled arbitrary strings (timestamps) and is magic. Proper enums are deferred (§10).
- Status/convergence: conditions are computed by the producer's script and pushed as plain fields
  (e.g. `converged: true`); the `stat` panel only shows latest values. No thresholds or color rules
  in the spec (that would be invented presentation logic).
- Row selection borrows Vega expressions (`filter`) instead of a custom query syntax; derived values
  such as "latest value per run" use plain Vega-Lite transforms (`argmax`), documented as a recipe
  rather than a feature. Both came from watching a fresh agent build a dashboard from raw logs.
- Layout borrows CSS `grid-template-areas` instead of an invented width vocabulary; Tailwind/CSS
  classes rejected for the spec (see principle 7). An explicit HTML panel remains the escape hatch
  if dashboards ever need full styling control.
- Orphaned streams (matched by no dashboard's panels) are shown in their own section of the index
  page and `pipeshare ls`; `pipeshare rm --orphans` deletes them (combined with deleting a
  dashboard, it also removes streams only that dashboard used). No automatic expiry: few
  dashboards, cleaned up by hand.
- Static content needs no special mode: a stream pushed once is static; charts may carry inline data.
- Files are uploaded separately and referenced by path from rows (not embedded in JSONL), keeping
  streams small and the input contract plain JSON.
- Fail-fast and minimal: build for our own workflow (one server per person), fail with clear errors
  instead of adding flags/fallbacks for hypothetical setups.
- Agent feedback (dinof collector, 2026-11-17): **adopted** `_stream` routing in `push` (one
  collector, many streams) and a `stat` + `filter` doc example. **Declined** `groupby` on `stat`:
  one stream per run/entity is the model (globs, retention, pages, deletion all work per stream);
  routing removes the cost that pushed toward it. **Declined** upsert keys: streams stay
  append-only; a polling producer remembers what it sent (or follows files with `tail -F`).
  Revisit if it keeps coming up. **Planned**: render feedback (below).
- Rejected: agent-written parser plugins against a protobuf schema (new API to learn, heavy client
  deps, Python-only). `parse.py | pipeshare push` covers it; type-change warnings may come later.

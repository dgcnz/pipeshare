# pipeshare — design

Living document. Records decisions, the reasoning behind them, and what is deliberately deferred.
Update it when a decision changes; keep it short.

See the [design Q&A](DESIGN_QA.md) for the reasoning behind the core workflow and
what evidence would make us revisit it.

## 1. Product in one paragraph

`id=$(pipeshare stream create)` then `cmd | pipeshare stream push $id` sends JSONL to a
self-hosted server. Dashboards are declarative specs (Vega-Lite charts in a small JSON wrapper)
that list the stream ids they show and render live at a stable URL. Coding agents are the primary
users: they write the glue (`parse.py`), push, `dash apply` a dashboard, and hand the user a URL.

The core loop to prove: **pipe structured data → live URL → compose a dashboard**, measurably easier
than existing tools (see §9).

## 2. Design principles

1. **Prefer a missing value over a wrong one.** People make quick decisions from the dashboard
   (kill a run that looks like it diverged); the full record is in logs and W&B. A gap makes you
   look closer; a fake trend (duplicated rows drawing a kink) makes you act. Every rule below
   is checked against this one.
2. **One opinionated way to use it.** One way to push, to reference streams, to edit a dashboard.
   No modes, flags or defaults that create a second usage pattern (each is a second source of bugs).
   No project/run hierarchy.
3. **Same command, same state.** A stream is the output of exactly one push; a restart replays the
   source into a new stream. Dashboards are applied as whole documents. Re-running anything gives
   the same result.
4. **Nothing changes underneath you silently.** Every effect is an explicit command: `push` only
   creates, `replace` switches dashboards to another stream, `rm` deletes. A second push to a used
   stream fails; editing a dashboard requires the version you read (like git refusing a
   non-fast-forward push); a typo'd stream id is a warning, not a silently empty panel.
5. **Identity is for machines; meaning lives in the data and the spec.** Stream ids are generated
   and carry no meaning. Facts (run config: lr, depth, dataset) are fields in the rows; intent
   (what the plot argues: which variable the legend shows, titles, notes) is in the spec, written
   for the reader. No automatic legends by stream (the W&B "run-42-dinof in the legend" problem).
6. **Tiny, standard interfaces; agents write the glue.** JSONL in, plain HTTP. If an agent can solve
   it with a 5-line script, pipeshare does not get a feature for it. Explicit lists beat clever
   matching (no globs): agents maintain lists easily.
7. **Invent only for data binding; borrow standards for presentation.** pipeshare's own concepts
   are about which rows reach which panel (`streams`, `window`, `filter`, `by`, panel types).
   Anything presentational uses an existing standard verbatim: Vega-Lite (charts), Markdown (text),
   CSS `grid-template-areas` (layout). No home-made styling vocabulary, no free-form CSS/Tailwind.
8. **Token-efficient.** Short `--help` with examples, docs on demand, one-line default output,
   capped reads. Nothing loaded into agent context up front (CLI before MCP).
9. **Never break the producer.** pipeshare must not block or kill the process feeding it; under
   pressure it drops rows (a gap, see 1).
10. **A live view, not a record; fail fast and stay minimal.** Dashboards and streams are temporary;
    cleanup is normal use. Built for our workflow (a few trusted writers per project, one server):
    clear errors instead of edge-case support.

## 3. Data model

**Stream**: a sequence of JSON objects with a generated 8-character id (`stream create`), filled by
exactly one producer: the first `push` to send to it owns it for life; any other push gets an
error. A restarted feed goes to a new stream (see "Restarts" below). Streams from before this rule
keep their names as ids and accept no more pushes.

Each stored record is the user's object plus server fields, namespaced with `_` so they never
collide with user fields:

| field     | meaning                                          |
|-----------|--------------------------------------------------|
| `_seq`    | per-stream monotonically increasing integer      |
| `_ts`     | server ingestion time (RFC 3339, UTC)            |
| `_stream` | stream id (added when rows are served)           |

Event time is whatever the user puts in their object (`step`, `time`, …); `_ts` is ingestion time.

**Input contract**: one JSON *object* per line, at most 1 MiB, with no field names starting with
`_` (reserved for server fields). Blank lines are skipped. Anything else is rejected with the line
number — silently wrapping bad lines would make a broken parser look like a working dashboard.
The CLI skips (and warns about) bad lines rather than stopping the producer.

**Restarts**: `stream create` a new stream, push the source replayed from the start into it
(`tail -n+1 -F`), then `stream replace <old> <new>`, which rewrites every dashboard that lists the
old id, and `stream rm <old>`. Replaying costs little at our scale (largest stream ~3k rows, < 1 MB)
and guarantees each view is one clean run of the parser over its source. If replays ever get big
(> ~10 MB, frequent), resume by hash: the server keeps a hash of stored rows, a new push that starts
with the same rows skips them (deferred, §10).

**Liveness**: a push sends an empty batch when it starts (claiming the stream, so a wrong id fails
at once), every minute while running (however quiet the producer), and one marked
`Pipeshare-End` when it finishes. A stream is "push running" if heard from in the last 3 minutes.

**Retention**: per-stream cap on rows (default 1,000,000, oldest trimmed). Configurable on `serve`.

**Dashboard**: named spec, stored as JSON with a version, decoupled from streams (several
dashboards may show one stream). Dashboard names are chosen by people (they are URLs).

**Orphan**: a stream that no dashboard lists and no running push feeds; safe to delete.

## 4. Dashboard spec

```json
{
  "title": "Loss comparison",
  "panels": [
    {
      "type": "chart",
      "streams": ["k3f9a2bq", "p81cd0xa"],
      "window": 10000,
      "vega": {
        "mark": "line",
        "encoding": {
          "x": {"field": "step", "type": "quantitative"},
          "y": {"field": "loss", "type": "quantitative"},
          "color": {"field": "depth", "type": "ordinal", "title": "predictor depth"}
        }
      }
    },
    {"type": "logs", "streams": ["k3f9a2bq"], "window": 200},
    {"type": "table", "streams": ["k3f9a2bq"], "window": 50}
  ]
}
```

- `vega` is a plain Vega-Lite spec **without** top-level `data`; pipeshare injects the rows as a
  named dataset `data`. Everything else in Vega-Lite works as documented — agents already know it.
  Layers may carry their own inline data (e.g. a reference line).
- A chart **without** `streams` is static: it must bring inline data, `{"values": [...]}` or
  `{"url": "/a/<hash>.csv"}` (an uploaded file).
- `streams` is a list of exact stream ids. Rows from all of them are merged into one dataset; rows
  carry their own descriptive fields (run, config) to tell them apart.
- `window` bounds how many recent rows per stream are loaded (default 10,000). This is the MVP's
  only large-data mechanism; no promise of arbitrary large-data semantics.
- Panel types: `chart` (Vega-Lite), `logs` (renders `line` / `msg` / whole object as text),
  `table`, `images` (grid of image/video URLs from a row `field`, default `image`), `stat` (latest
value of each of `fields`, newest row that has the field; booleans as ✓/✗; with `by`, one line per
value of that row field, e.g. `"by": "run"`; like W&B run summaries), `markdown`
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
  `vega.data` present together with streams, invalid stream id (including globs).
- *Warnings* (accept): a listed stream that does not exist (yet); an encoded field missing from
  the streams, with did-you-mean against observed fields ("`los` not found in k3f9a2bq; did you
  mean `loss`?"); a chart design that misleads whatever the data, from a few of
  [Draco](https://github.com/cmudig/draco2)'s hard rules decidable from the spec alone
  (`bar_area_without_zero`, `area_bar_with_log`, `line_area_with_discrete`,
  `stack_without_summative_agg`), each naming the rule and the fix.

**Editing** (optimistic concurrency, like git): `dash get` prints the spec with `"_version"`;
`dash apply` sends it back as `If-Match`. Replacing an existing dashboard without a version is
refused (428), with a stale version too (412: "changed since you read it; get it again and redo your
edit"). So every writer has seen the current spec, other people's panels included, before
replacing it. Creating needs no version. `stream replace` also bumps the version.

## 5. HTTP API

| method | path                              | purpose                                              |
|--------|-----------------------------------|------------------------------------------------------|
| POST   | `/api/streams`                    | create a stream → `{"id":..,"url":..}`               |
| POST   | `/api/streams/{id}`               | append NDJSON (`Pipeshare-Batch` required) → `{"accepted":n,"last_seq":s}`; 404 unknown, 409 other producer |
| POST   | `/api/streams/{id}/replace?with=` | show stream `with` instead of `{id}` in all dashboards |
| GET    | `/api/streams`                    | list streams (rows, last_ts, live, fields, used_by)  |
| GET    | `/api/streams/{id}`               | stream info + recent rows (`?limit=`, `?after=seq`)  |
| DELETE | `/api/streams/{id}`               | delete stream                                        |
| PUT    | `/api/dashboards/{name}`          | create/replace spec (`If-Match`, `?dry_run=1`) → url, version, warnings |
| GET    | `/api/dashboards[/{name}]`        | list / fetch specs (ETag = version)                  |
| DELETE | `/api/dashboards/{name}`          | delete dashboard                                     |
| GET    | `/api/rows?streams=a,b`           | recent rows of the listed streams (`?limit=`)        |
| GET    | `/api/live?streams=a,b`           | SSE: new rows of the listed streams                  |
| GET    | `/d/{name}`, `/s/{id}`            | dashboard page / default page for a single stream    |
| POST   | `/api/assets?name=f.png`          | upload a file (raw body) → `{"url":"/a/<id>.png"}`   |
| GET    | `/a/{id.ext}`                     | uploaded file (no read key needed)                   |
| GET    | `/llms.txt`                       | same text as `pipeshare docs`                        |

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
printed immediately, and the CLI keeps draining stdin, except when the server refuses the push
before accepting any batch (stream taken or missing, bad token): nothing was sent, so it exits
non-zero at once and a backgrounded feed fails visibly (#10).

**Idempotent ingest**: the CLI sends `Pipeshare-Batch: <producer-id>:<n>`, numbering its batches
0, 1, 2, … and sending them in order. The first producer to send owns the stream; the server stores
its highest applied batch and acknowledges any batch at or below it as a duplicate, so a retry is
safe. The header is required.

## 6. CLI

Commands are grouped by noun (`gh`/`kubectl` style, familiar to agents):

```
pipeshare stream create                    # prints a new stream id
pipeshare stream push <id> [--tee]         # stdin JSONL → stream (one push per stream)
pipeshare stream get <id> [-n N]
pipeshare stream replace <old> <new>       # in every dashboard
pipeshare stream rm <id>... | --orphans [--dry-run]
pipeshare dash get <name> > d.json         # spec + "_version"
pipeshare dash apply <name> -f d.json [--dry-run]
pipeshare dash rm <name>...
pipeshare ls                               # dashboards, streams, orphans
pipeshare upload <file>...                 # prints one /a/<id>.<ext> path per file
pipeshare serve [--addr A] [--data DIR] [--retain N] [--public-url URL]
pipeshare docs | schema
```

- Config: `PIPESHARE_URL`/`PIPESHARE_TOKEN`, else `~/.config/pipeshare/server.json` (see §7).
- Data dir default: `~/.local/share/pipeshare` (absolute path printed by `serve`).
- Default output is one line, e.g. `ok k3f9a2bq 1532 rows sent http://host/s/k3f9a2bq`; `--json` for machines.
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
- Resume-by-hash for restarts (skip re-sending rows the server already has), if replays get big.
- Per-run windows: `window` counts rows per stream, so a stream holding many runs (one collector)
  needs a larger window; revisit if agents trip on it.

## 11. Milestones

- [x] M0 design (this doc)
- [x] M1 core loop: `serve`, `push`, stream page updating live
- [x] M2 dashboards: `apply` + validation, Vega-Lite rendering, globs, `docs`/`schema`
- [x] M3 robustness: retention, auth, push buffering/retries/idempotency (first pass)
- [x] M3.5 richer dashboards: markdown panels, inline/static chart data, file uploads, images panel
- [x] M3.6 stream identity rework (2026-11-21): generated ids, one producer per stream,
  `stream replace`, no globs or `_stream` routing, versioned dashboard edits, `stat` `by`,
  noun-verb CLI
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
  counts to the server, and `pipeshare dash get` shows them.
- With `--retain` smaller than a panel's `window`, the live view can hold more rows than a reload
  shows (only with non-default retention; accepted).
- No release/build tooling (cross-compiled binaries) yet.

## 12. Decision log

- Input is strict JSONL; no auto-parsing of `key=value` logs (agents write `parse.py`).
- Malformed lines are rejected, not wrapped (GPT-6 Astra review).
- Streams and dashboards are decoupled. Globs were dropped (2026-11-21): a glob that matches nothing
  is silently empty, a dead run keeps showing up, and agents maintain explicit lists easily.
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
- Orphaned streams (listed by no dashboard, fed by no running push) are shown in their own section
  of the index page and `pipeshare ls`; `pipeshare stream rm --orphans` deletes them. "No running
  push" protects a collaborator's new stream before its dashboard exists. No automatic expiry: few
  dashboards, cleaned up by hand.
- Static content needs no special mode: a stream pushed once is static; charts may carry inline data.
- Files are uploaded separately and referenced by path from rows (not embedded in JSONL), keeping
  streams small and the input contract plain JSON.
- Fail-fast and minimal: build for our own workflow (one server per person), fail with clear errors
  instead of adding flags/fallbacks for hypothetical setups.
- Agent feedback (dinof collector, 2026-11-17): adopted `_stream` routing and a `stat` + `filter`
  doc example; declined `groupby` on `stat` and upsert keys. Superseded on 2026-11-21 (below).
- Stream identity rework (2026-11-21, design discussion with the user; reasoning in DESIGN_QA.md):
  - *Append-only by name → one producer per stream, restart = new stream + `replace`.* Appending to
    a reused name duplicated rows on restart (a restarted `tail -F` re-sends its last 10 lines; the
    curve doubles back and looks like a spike), violating principle 1. "Takeover" (a new push to a
    name clears it) was considered and rejected: a normal-looking push would silently destroy
    someone else's stream. Ephemeral ids + an explicit `replace` make every effect visible.
  - *Generated ids, no labels.* Unique human names force `run-42-r2`-style compromises; ids are
    identity, meaning comes from row fields and the spec (principle 5). Hence `stat` got `by` (the
    old per-stream grouping showed stream names) and `_stream` routing was removed (a row cannot
    name a generated stream; a collector writes one stream with a run field instead).
  - *Dashboard versions.* Two Claude instances and a collaborator already wrote to one server;
    whole-document `apply` with `If-Match` prevents lost updates without inventing a patch language.
  - Evidence from real use (ivi, W&B collector): it polled every 10 min with one `push` per poll
    and `_stream` routing; it split pushes into groups of 10 streams because "one push with >20
    streams loses rows". Cause (confirmed in its log: "gave up sending 10 s after input ended"):
    the push paused 500 ms after every short batch even with rows queued, so a backlog of short
    batches (one per stream switch) drained at 2/s and hit the drain deadline. Fixed (pause only
    when nothing is queued). The collector now runs as one long-lived `poll.py | stream push`
    feeding one stream, rows tagged with `dataset` and `scene`/`cls`.
  - The first replay also exposed wrong values the append-only streams had hidden: the collector's
    "last epoch sent" bookkeeping was shared by two runs of the same class (Diego's and Ruthu's), so
    every poll re-sent one run's epochs (hundreds of duplicates per epoch) and charts drew both runs
    as one zigzag line. With incremental appends this was invisible; a full replay into a new
    stream, compared against the old one, made it obvious. Principle 1 in practice.
- Chart lint (#8). An agent's bar chart with `y.scale.domain: [40, 100]` drew its bars below the
  axis (Vega-Lite doesn't clip marks to a fixed domain) and exaggerated differences; neither the
  Vega-Lite compiler nor the schema says anything about it. Draco (UW 2018, CMU 2023) has the rule
  (`bar_area_without_zero`) but is Python + Clingo, has no Vega-Lite input and can't express
  `xOffset`, filters or domains, so we port rules, not the tool. Only hard rules that are
  decidable from the spec and objectively misleading: most of its 59 are solver bookkeeping,
  already enforced by Vega-Lite, or opinions (`no_stack_with_bar_area_discrete_color` would flag
  grouped bars); its 151 soft rules rank candidate charts and aren't errors. Warnings, not errors,
  named after the Draco rule. Data-dependent rules (log over non-positive values) wait for
  evidence; seeing the rendered chart stays #3. Rejected: silently adding `clip: true`, which
  hides the problem and diverges from plain Vega-Lite.
- Feed state is visible (#9). An agent asked "are these plots stale?" had to `pgrep` the
  producer host, and a refused restart sat at 0 rows with only a stderr line (ivi feedback). The
  server already hears every push (heartbeats, the end-of-input batch), so it reports a state per
  stream: never, running, ended (its input ended) or lost (silent for 3 min without ending:
  killed, crashed or failing). `stream get`/`ls` print it; each dashboard panel whose feeds
  stopped says "feed finished" or "feed stopped unexpectedly". Rejected from the same feedback:
  `stream restart -- <cmd>` and `push --reset` (a bundled workflow agents can chain from four
  documented commands; reset would mix feeds), `dash set <panel>` (`dash get | jq | dash apply
  -f -` is one pipe), stat `stale_after` (a `_ts` filter does it).
- Apply warns only about panels that changed since the previous version (#11): the same
  "field missing" lines on every edit of an unrelated panel taught agents to skip warnings,
  lint included. Creating a dashboard still warns about every panel.
- Rejected: agent-written parser plugins against a protobuf schema (new API to learn, heavy client
  deps, Python-only). `parse.py | pipeshare push` covers it; type-change warnings may come later.

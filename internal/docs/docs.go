// Package docs holds the user-facing help text. Keep it short: it is read by agents.
package docs

// Help is printed by `pipeshare --help`. Keep under ~40 lines.
const Help = `pipeshare: pipe JSONL to a live, shareable dashboard.

Usage:
  cmd | pipeshare push [<stream>] [--tee]   append stdin (one JSON object per line)
  pipeshare apply <name> -f spec.json       create/replace a dashboard [--dry-run]
  pipeshare get <stream|dashboard> [-n N]   fields + last N rows, or a dashboard spec
  pipeshare ls                              dashboards, streams, orphaned streams
  pipeshare rm <name|glob>... [--orphans]   delete (--dry-run to preview)
  pipeshare upload <file>...                upload images/videos/CSV, prints paths
  pipeshare serve [--addr A] [--data DIR]   run the server
  pipeshare docs                            full manual with spec examples
  pipeshare schema                          JSON Schema of dashboard specs

Examples:
  python train.py | pipeshare push exp-42 --tee
  tail -F train.log | python parse.py | pipeshare push exp-42
  pipeshare get exp-42
  pipeshare apply losses -f losses.json

Global flags: --json (machine-readable output)
Setup: none on the machine running ` + "`pipeshare serve`" + ` (it writes ~/.config/pipeshare/server.json);
elsewhere set PIPESHARE_URL and PIPESHARE_TOKEN.
`

// Manual is printed by `pipeshare docs` and served at /llms.txt. Keep under ~2k tokens.
const Manual = `# pipeshare

Pipe JSONL into named streams; describe dashboards declaratively; get a stable live URL.

## Pushing data
Input is one JSON object per line. Non-JSON lines, lines over 1 MiB and fields starting
with _ are rejected (the CLI skips them with a warning). If your logs aren't JSON, write a small script that converts them:

  tail -F train.log | python parse.py | pipeshare push exp-42

Pushing to a new name creates the stream. One process feeding many streams (e.g. a
collector for many runs): omit the stream name and give each row a "_stream" field:

  collector.py | pipeshare push          # {"_stream": "run-S01", "epoch": 3, ...}

Use one stream per run/entity: globs (run-*), stat panels and pages work per stream. pipeshare never blocks the producer: if the
server is unreachable it buffers, retries, and drops the oldest lines when full.
--tee copies stdin to stdout. Streams keep their newest 1,000,000 rows by default.

Every row gets server fields: _stream (name), _seq (per-stream counter), _ts (ingest time).
Use ` + "`pipeshare get <stream>`" + ` to see a stream's fields and recent rows.

## Dashboards
A dashboard is JSON with a list of panels. Each panel selects streams by name or glob
(* and ? only).
Chart panels contain a plain Vega-Lite spec WITHOUT "data": rows from all matched streams
are injected as one dataset. Color by _stream to compare streams.

Compare the loss of all runs, plus a log tail of one run:

  {
    "title": "Loss comparison",
    "panels": [
      {"type": "chart", "streams": ["exp-*"],
       "vega": {"mark": "line",
                "encoding": {"x": {"field": "step", "type": "quantitative"},
                             "y": {"field": "loss", "type": "quantitative"},
                             "color": {"field": "_stream"}}}},
      {"type": "logs", "streams": ["exp-42"]}
    ]
  }

Several metrics side by side (standard Vega-Lite repeat):

  {"type": "chart", "streams": ["exp-*"],
   "vega": {"repeat": ["loss", "accuracy"], "columns": 2,
            "spec": {"mark": "line", "width": 300,
                     "encoding": {"x": {"field": "step", "type": "quantitative"},
                                  "y": {"field": {"repeat": "repeat"}, "type": "quantitative"},
                                  "color": {"field": "_stream"}}}}}

Panel types and keys (title, id and window are optional everywhere; filter on all but markdown):
  chart     streams, vega        Vega-Lite; window = recent rows per stream (10000, max 100000)
  logs      streams              shows "line"/"msg"/"message", else the row (200)
  table     streams              newest rows first (50)
  images    streams, field       image/video grid from a URL field, default "image" (12)
  stat      streams, fields      latest value of each field per stream; booleans as ✓/✗ (1000)
  markdown  text                 notes, conclusions, links (no streams)

Static chart with inline data (no streams), e.g. final results or a baseline:

  {"type": "chart", "vega": {"data": {"values": [{"model": "a", "acc": 0.91},
                                                   {"model": "b", "acc": 0.87}]},
                             "mark": "bar",
                             "encoding": {"x": {"field": "model"},
                                          "y": {"field": "acc", "type": "quantitative"}}}}

With streams, layers may still carry their own inline data (e.g. a reference line).

## Mixed rows and filters
One stream often mixes row shapes (step rows with loss, eval rows with val_loss, log
lines with msg). Missing fields are fine; select rows with "filter", a Vega expression
over datum (same language as Vega-Lite filter transforms). It applies after window,
so raise window when the matching rows are sparse.

  {"type": "chart", "streams": ["exp-*"], "filter": "isValid(datum.val_loss)", "vega": {...}}
  {"type": "logs", "streams": ["exp-*"], "filter": "isValid(datum.level)", "window": 5000}

Status at a glance: compute conditions in your script and push them as fields; a stat
panel shows the latest value of each field per stream (rows lacking a field are skipped):

  tail -F train.log | python parse.py | python add_converged.py | pipeshare push exp-42
  {"type": "stat", "streams": ["exp-*"], "fields": ["converged", "loss", "step"]}
  {"type": "stat", "streams": ["exp-*"], "filter": "datum.kind == 'eval'", "fields": ["epoch", "auroc"]}

Latest value per run as a chart (standard Vega-Lite argmax):

  {"type": "chart", "streams": ["exp-*"], "filter": "isValid(datum.val_loss)",
   "vega": {"transform": [{"aggregate": [{"op": "argmax", "field": "step", "as": "last"}],
                           "groupby": ["_stream"]},
                          {"calculate": "datum.last.val_loss", "as": "final_val_loss"}],
            "mark": "bar",
            "encoding": {"y": {"field": "_stream", "type": "nominal", "title": "run"},
                         "x": {"field": "final_val_loss", "type": "quantitative"}}}}

## Layout
Panels stack in one column unless the dashboard has a "layout": CSS grid-template-areas,
one string per row, one panel id per equal-width cell, "." for an empty cell. Repeating an
id makes that ONE panel span those cells (it must form a rectangle); every panel needs an
"id" and must be placed. Narrow screens stack panels in order.

  {"layout": ["notes loss loss",
              "logs  loss loss"],
   "panels": [{"id": "notes", "type": "markdown", "text": "..."},
              {"id": "loss", "type": "chart", "streams": ["exp-*"], "vega": {...}},
              {"id": "logs", "type": "logs", "streams": ["exp-42"]}]}

Here notes and logs are 1/3 wide; loss is 2/3 wide and spans both rows.

Charts without "width" fill their panel; height is Vega-Lite's ("height", default 300).

## Files: images, videos, CSV
  pipeshare upload sample.png        # prints a path like /a/3f2c....png

Put the path in a row field and show it with an images panel:

  img=$(pipeshare upload samples/step_500.png)
  jq -nc --arg img "$img" '{step: 500, image: $img}' | pipeshare push samples
  {"type": "images", "streams": ["samples"]}

Uploaded CSV/JSON can feed a chart: "data": {"url": "/a/....csv"}. Paths also work in
markdown (![](/a/....png)) and Vega-Lite image marks. Allowed: png jpg gif webp svg
mp4 webm csv json txt, up to 95 MiB.

  pipeshare apply losses -f losses.json --dry-run   # validate only
  pipeshare apply losses -f losses.json             # prints the URL

apply is idempotent (same name = same URL). Structural problems are errors; fields not
(yet) present in the data are warnings, since dashboards may be created before data.
Full schema: ` + "`pipeshare schema`" + `.

## Cleanup
Dashboards are temporary views, not a record (keep results in your logs/trackers). When done:
delete the dashboard, then the streams no dashboard uses any more:

  pipeshare rm my-dash
  pipeshare rm --orphans --dry-run       # then without --dry-run

## Output
Commands print one line by default, e.g. "ok losses http://host/d/losses". Add --json for
machine-readable output. Exit codes: 0 ok, 1 usage/validation error, 2 server unreachable.

## Server
  pipeshare serve                        # localhost:8080, data in ~/.local/share/pipeshare
  pipeshare serve --addr 0.0.0.0:8080    # reachable from other machines (e.g. compute nodes)

Auth is always on. serve writes the URL and write token to ~/.config/pipeshare/server.json
(readable only by you), which the CLI reads automatically, also on machines that share your
home directory. Elsewhere set PIPESHARE_URL and PIPESHARE_TOKEN. Page URLs printed by the
CLI include a read key (?k=...), so they can be shared read-only.
`

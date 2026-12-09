// Package docs holds the user-facing help text. Keep it short: it is read by agents.
package docs

// Help is printed by `pipeshare --help`. Keep under ~40 lines.
const Help = `pipeshare: pipe JSONL to a live, shareable dashboard.

Usage:
  pipeshare stream create                  create a stream, print its id
  cmd | pipeshare stream push <id>         send stdin (one JSON object per line) [--tee]
  pipeshare stream get <id> [-n N]         fields + last N rows
  pipeshare stream replace <old> <new>     show <new> instead of <old> in all dashboards
  pipeshare stream rm <id>... | --orphans  delete streams (--dry-run to preview)
  pipeshare dash get <name> > d.json       print a dashboard spec (with _version)
  pipeshare dash apply <name> -f d.json    create/update a dashboard [--dry-run]
  pipeshare dash rm <name>...              delete dashboards
  pipeshare ls                             dashboards, streams, orphaned streams
  pipeshare upload <file>...               upload images/videos/CSV, prints paths
  pipeshare serve [--addr A] [--data DIR]  run the server
  pipeshare docs                           full manual with spec examples
  pipeshare schema                         JSON Schema of dashboard specs

Example:
  id=$(pipeshare stream create)
  tail -n+1 -F train.log | python parse.py | pipeshare stream push $id &
  pipeshare dash apply losses -f losses.json     # panels list "streams": ["<id>"]

Global flags: --json (machine-readable output)
Setup: none on the machine running ` + "`pipeshare serve`" + ` (it writes ~/.config/pipeshare/server.json);
elsewhere set PIPESHARE_URL and PIPESHARE_TOKEN.
`

// Manual is printed by `pipeshare docs` and served at /llms.txt. Keep under ~2k tokens.
const Manual = `# pipeshare

Pipe JSONL into streams; describe dashboards declaratively; get a stable live URL.
Dashboards are live views of work in progress, not a record: keep results in your logs.

## Streams
A stream has a generated id and is filled by exactly one push:

  id=$(pipeshare stream create)
  tail -n+1 -F train.log | python parse.py | pipeshare stream push $id

Input is one JSON object per line. Non-JSON lines, lines over 1 MiB and fields starting
with _ are rejected (the CLI skips them with a warning). If your logs aren't JSON, write a
small script that converts them. pipeshare never blocks the producer: if the server is
unreachable it buffers, retries, and drops the oldest lines when full. --tee copies stdin
to stdout. Every row gets server fields: _stream (id), _seq (counter), _ts (ingest time).
` + "`pipeshare stream get <id>`" + ` shows a stream's fields and recent rows.

Put the facts in the rows: emit the run's config (lr, depth, dataset, ...) in every row,
so charts can use whatever the plot is about. Stream ids carry no meaning.

Restarting a feed (crash, reboot, a fix to your parser): push to a new stream, replaying
the source from the start (tail -n+1). A second push to a used stream is refused and exits
non-zero, so two feeds never mix their rows into one view. ` + "`stream replace`" + ` swaps the id
in every dashboard; no spec editing needed:

  new=$(pipeshare stream create)
  tail -n+1 -F train.log | python parse.py | pipeshare stream push $new &
  pipeshare stream replace $old $new && pipeshare stream rm $old

Is a feed still running? ` + "`stream get`" + ` and ` + "`ls`" + ` say "push running", "push ended" (its input
ended) or "push lost" (silent without ending: killed, crashed or failing); dashboards show the
same under each panel whose feeds stopped.

A poller (e.g. of W&B) is one long-running process writing to one push; keep its state in
memory, so a restart replays everything into a new stream:

  python poll.py | pipeshare stream push $id     # loop: fetch, print new rows, sleep

## Dashboards
A dashboard is JSON with a list of panels; each panel lists the stream ids it shows.
Chart panels contain a plain Vega-Lite spec WITHOUT "data": rows from the listed streams
are injected as one dataset. The legend is part of the story: encode only the variable
the plot is about, titled for the reader (never the stream id).

  {
    "title": "Does depth matter?",
    "panels": [
      {"type": "chart", "streams": ["k3f9a2bq", "p81cd0xa", "m2x7c4ra"],
       "vega": {"mark": "line",
                "encoding": {"x": {"field": "step", "type": "quantitative"},
                             "y": {"field": "loss", "type": "quantitative"},
                             "color": {"field": "depth", "type": "ordinal",
                                       "title": "predictor depth"}}}},
      {"type": "markdown", "text": "Deeper predictors converge faster; lr and wd barely matter."},
      {"type": "logs", "streams": ["k3f9a2bq"]}
    ]
  }

Panel types and keys (title, id and window are optional everywhere; filter on all but markdown):
  chart     streams, vega        Vega-Lite; window = recent rows per stream (10000, max 100000)
  logs      streams              shows "line"/"msg"/"message", else the row (200)
  table     streams              newest rows first (50)
  images    streams, field       image/video grid from a URL field, default "image" (12)
  stat      streams, fields, by  latest value of each field; booleans as ✓/✗; with "by",
                                 one line per value of that field (1000)
  markdown  text                 notes, conclusions, links (no streams)

Static chart with inline data (no streams), e.g. final results or a baseline:

  {"type": "chart", "vega": {"data": {"values": [{"model": "a", "acc": 0.91},
                                                   {"model": "b", "acc": 0.87}]},
                             "mark": "bar",
                             "encoding": {"x": {"field": "model"},
                                          "y": {"field": "acc", "type": "quantitative"}}}}

With streams, layers may still carry their own inline data (e.g. a reference line).

## Mixed rows and filters
One stream often mixes row shapes (train rows with loss, eval rows with val_loss, status
rows). Missing fields are fine; select rows with "filter", a Vega expression over datum.
It applies after window, so raise window when the matching rows are sparse.

  {"type": "chart", "streams": [...], "filter": "isValid(datum.val_loss)", "vega": {...}}

Status at a glance: compute conditions in your script and push them as fields:

  {"type": "stat", "streams": [...], "by": "run", "fields": ["converged", "loss", "step"]}

Hide keys that stopped reporting (e.g. finished jobs) by filtering on ingest time:
"filter": "time(datum._ts) > now() - 25*60*1000".

Latest value per run as a chart (standard Vega-Lite argmax):

  {"type": "chart", "streams": [...], "filter": "isValid(datum.val_loss)",
   "vega": {"transform": [{"aggregate": [{"op": "argmax", "field": "step", "as": "last"}],
                           "groupby": ["run"]},
                          {"calculate": "datum.last.val_loss", "as": "final_val_loss"}],
            "mark": "bar",
            "encoding": {"y": {"field": "run", "type": "nominal"},
                         "x": {"field": "final_val_loss", "type": "quantitative"}}}}

## Layout
Panels stack in one column unless the dashboard has a "layout": CSS grid-template-areas,
one string per row, one panel id per equal-width cell, "." for an empty cell. Repeating an
id makes that ONE panel span those cells (it must form a rectangle); every panel needs an
"id" and must be placed. Narrow screens stack panels in order.

  {"layout": ["notes loss loss",
              "logs  loss loss"], "panels": [{"id": "notes", ...}, {"id": "loss", ...}, ...]}

Charts without "width" fill their panel; height is Vega-Lite's ("height", default 300).
Bars and areas measure from 0: to zoom into a value range (scale.domain, zero: false), use
mark "point" or "line". Vega-Lite does not crop marks to a fixed domain, so bars would spill
past the axis; apply warns about this and a few other misleading designs (Draco's hard rules).

## Creating and editing
  pipeshare dash apply losses -f d.json --dry-run    # validate only
  pipeshare dash apply losses -f d.json              # prints the URL

To change an existing dashboard, edit what is there, never a stale copy:

  pipeshare dash get losses > d.json                 # includes "_version"
  pipeshare dash apply losses -f d.json

If someone changed it after your get, apply fails: get it again and redo your edit.
Small edits are one pipe (apply reads - as stdin), e.g. one markdown panel's text:

  pipeshare dash get losses | jq --rawfile t notes.md '(.panels[] | select(.id=="notes")).text = $t' \
    | pipeshare dash apply losses -f -

Structural problems are errors; streams or fields without data yet, and misleading chart
designs, are warnings: the spec is applied, read them and fix what they name. Warnings cover
the panels you changed (all of them when creating).
Full schema: ` + "`pipeshare schema`" + `.

## Files: images, videos, CSV
  img=$(pipeshare upload samples/step_500.png)        # prints a path like /a/3f2c....png
  jq -nc --arg img "$img" '{step: 500, image: $img}'  # a row for an images panel

Uploaded CSV/JSON can feed a chart: "data": {"url": "/a/....csv"}. Paths also work in
markdown (![](/a/....png)). Allowed: png jpg gif webp svg mp4 webm csv json txt, ≤ 95 MiB.

## Cleanup
When done, delete the dashboard, then the orphaned streams (no dashboard shows them and
no running push feeds them):

  pipeshare dash rm my-dash
  pipeshare stream rm --orphans --dry-run       # then without --dry-run

## Output
Commands print one line by default; add --json for machine-readable output.
Exit codes: 0 ok, 1 usage/validation error, 2 server unreachable.

## Server
  pipeshare serve                        # localhost:8080, data in ~/.local/share/pipeshare

Auth is always on. serve writes the URL and write token to ~/.config/pipeshare/server.json
(readable only by you), which the CLI reads automatically. Elsewhere set PIPESHARE_URL and
PIPESHARE_TOKEN. Page URLs printed by the CLI include a read key (?k=...), so they can be
shared read-only.

## Feedback
If pipeshare gets in your way (a bug, a workaround you had to write, a missing feature), don't
just work around it; report it with what you ran and what happened:

  gh issue create -R dgcnz/pipeshare --label agent-feedback --title "..." --body "..."
`

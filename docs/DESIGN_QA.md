# pipeshare design Q&A

The reasoning behind the core workflow, and what evidence would make us revisit it.
Decisions themselves are recorded in [DESIGN.md](DESIGN.md) (§2 principles, §12 decision log).

## What is the core workflow?

```sh
id=$(pipeshare stream create)
tail -n+1 -F train.log | ./parse | pipeshare stream push $id
pipeshare dash apply run-42 -f dash.json      # panels list "streams": ["<id>"]
```

An agent sets up the pipe and the dashboard once. As the pipe emits rows, people follow along
at the dashboard's URL.

## What matters most in a view?

That it is correct, not that it is complete. People make quick decisions from a dashboard (a
loss spike → kill the job); the full record is in the logs and W&B. A gap makes you look closer;
a wrong value (duplicated rows drawing a fake kink) makes you act. So: **prefer a missing value
over a wrong one**, and check every other rule against it.

## Why is a stream filled by exactly one push?

So that every view is one clean run of the parser over its source. With append-by-name, a
restarted `tail -F` re-sends its last lines and the curve doubles back; two forgotten feeds
interleave silently. With one producer per stream, a restart goes into a new stream, replaying
the source from the start (`tail -n+1`), and the dashboards are switched explicitly:

```sh
new=$(pipeshare stream create)
tail -n+1 -F train.log | ./parse | pipeshare stream push $new &
pipeshare stream replace $old $new && pipeshare stream rm $old
```

Replaying costs little at our scale (largest real stream ~3k rows, < 1 MB) and only happens on
restarts. Revisit when replays get big and frequent: then resume by hash (skip the rows the
server already has, if they match), without changing the commands.

## Why not reuse the name and let a new push take it over?

It hides a destructive action behind a normal-looking command: a collaborator who happens to push
to your name wipes your data and kills your feed. With ephemeral streams, `push` only creates,
`replace` switches, `rm` deletes; every effect is a command you can see.

## Why generated ids instead of names?

A name that must be unique, findable and readable in a legend does all three badly
(`run-42-dinof-r2`, the W&B legend nobody but its author understands). So identity and meaning are
separate: **ids are for machines; facts live in the rows; intent lives in the spec.** The parser
emits the run's config in every row; the chart encodes only the variable the plot is about, titled
for the reader; a markdown panel states the conclusion.

## Why no globs?

A glob that matches nothing is silently empty; one that matches too much keeps showing a dead run.
Exact ids can be checked (missing → warning) and make "which dashboards use this stream" a lookup.
Agents maintain explicit lists easily, and they know when they start a new feed.

## Where does collaboration happen?

On shared dashboards over shared streams: a few writers per project (two people, a couple of
agents each). A dashboard is edited as a whole document, but only from the latest version:
`dash get` → edit → `dash apply`, which fails if someone changed it in between (like git refusing a
push until you pull). So nobody replaces a spec they have not seen. Revisit (e.g. per-panel edits)
if agents struggle with the read-edit-apply loop.

## What does a quiet feed tell us?

Nothing by itself: a healthy producer can be quiet. A running push sends a heartbeat every minute,
so "push running" and "last row 3h ago" are separate facts. The shell, job or collector that
launched the pipe owns its lifecycle; pipeshare only reports.

## When is a stream safe to delete?

When no dashboard lists it and no running push feeds it (an orphan). The second condition protects
a collaborator's new stream in the minutes before its dashboard exists. Cleanup is manual:
`pipeshare dash rm <name>`, then `pipeshare stream rm --orphans`.

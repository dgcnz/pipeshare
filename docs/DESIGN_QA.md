# pipeshare design Q&A

## What is the core workflow?

```sh
tail -F train.log | ./parse | pipeshare push run-42
```

An agent sets up the pipe and dashboard once. As the pipe emits rows, people
can follow along at the same URL.

## Why append?

Publishers should be able to forward new rows without checking what pipeshare
already has. On restart, they can follow new data. Filling a gap requires a
position in the original source or rebuilding from it. Revisit replacement
when publishing a complete view is simpler than computing what changed.

## What makes a stream disposable?

The dashboard is the bookmark. Reuse the stream name when restarting the same
feed. Use a fresh name for a new attempt or replacement, verify it, then switch
the panel. Naming by process invocation would make routine restarts require a
dashboard edit.

## Where does collaboration happen?

Give each logical source its own stream. Agents and people work on the shared
dashboard. A small edit should preserve other people's panels and detect
conflicts on the part being edited.

## What does a quiet feed tell us?

Show when the last row arrived. A healthy producer can be quiet. The shell,
job, or collector that launched the pipe owns its lifecycle.

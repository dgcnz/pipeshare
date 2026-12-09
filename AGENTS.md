# pipeshare

**pipeshare** is a lightweight, self-hosted platform for creating, streaming, and sharing interactive dashboards and artifacts directly from the command line.

The core idea is to combine the Unix philosophy of composable pipes with the interactivity and shareability of Claude Artifacts.

For example:

```bash
id=$(pipeshare stream create)
tail -n+1 -F train.log | pipeshare stream push $id
pipeshare dash apply experiment-42 -f dash.json   # panels list "streams": ["<id>"]
```

This publishes a live data stream and a dashboard of it at a persistent, shareable browser URL. Coding agents such as Codex and Claude Code should be able to create and modify dashboards with minimal effort.

## Core principles

- **CLI-first and agent-native:** Everything should be accessible programmatically, allowing agents to create, update, and publish artifacts without interacting with a GUI.
- **Unix composability:** Accept data from stdin, shell pipelines, scripts, and remote processes.
- **Declarative visualizations:** Dashboards are defined using simple specifications with predefined components such as charts, tables, logs, images, and videos. Agents can compose these without writing entire frontend applications.
- **Real-time streaming:** Dashboards update continuously as data arrives, including from multiple machines and HPC clusters.
- **Shareable artifacts:** Every dashboard or artifact has a stable browser URL for as long as it exists. Support both live dashboards and static, interactive content. Dashboards are temporary views of work in progress, not a record: persistent results stay in logs and experiment trackers (pipeshare is not an experiment tracker).
- **Lightweight and self-hosted:** A central server handles publishing, storage, and access. Clients should require minimal dependencies and only narrowly scoped publishing credentials.
- **General-purpose:** Although ML experiment monitoring is an important use case, pipeshare should work for arbitrary data streams, visualizations, and interactive artifacts.

## Goal

Make creating and sharing interactive visualizations as effortless as piping text between Unix commands.

A user should be able to tell Codex:

> Pipeshare the training logs from our experiments and create a dashboard comparing their losses.

Codex should be able to configure the visualization, connect the relevant data streams, and return a shareable URL, without manually deploying a web application.

Keep the initial implementation minimal, extensible, and focused on the CLI-to-browser workflow.

## Guidelines

This codebase is yours, you decide what gets refactored etc. I only will provide input, not code.

## Working notes for agents

- Design decisions, API, spec format and milestones live in `docs/DESIGN.md`; the reasoning behind
  the core workflow, and what would make us revisit it, in `docs/DESIGN_QA.md`; deployment (VPS +
  Cloudflare Tunnel, cluster usage) in `docs/DEPLOY.md`. Read them before making changes and update
  them when a decision changes.
- Build: `go build ./cmd/pipeshare`. Test: `go test ./...`.
- Work is tracked in GitHub issues (`gh issue list`); agents using pipeshare elsewhere report
  problems there with the `agent-feedback` label. Reference the issue in commits that fix it.

## References

- [Unhobbling agent harnesses](https://claude.dev/blog/unhobbling-agent-harnesses/) (Anthropic, Dec 2026).
  Two ideas to keep:
  - Every piece of structure we add for agents (a panel option, a manual rule, a warning) must
    enforce a real boundary (URL, auth, live updates, a push that never blocks) or prove useful
    in testing. Otherwise, give agents a general standard interface (pipes, JSONL, Vega-Lite,
    maybe SQL) and let them figure it out.
  - Change the manual or interface on evidence, not instinct: measure before and after with evals,
    and read the `agent-feedback` issues agents file.

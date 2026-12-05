---
title: CLI Reference
group: Reference
order: 6
description: Commands and flags generated from current agent-runner help output.
---

# CLI Reference

<!-- Generated from 'agent-runner --help'. Update when flags change. -->

Agent Runner exposes a flag-first CLI plus lightweight `run` and `debug` command forms. This reference is based on current `agent-runner --help`, `agent-runner run --help`, and `agent-runner debug --help` output.

## Usage

```text
agent-runner [flags] [workflow [params...]]
```

With no arguments, Agent Runner opens the TUI. With a workflow argument, it
resolves and runs the latest definition for that version-free logical name.
Fresh runs reject workflow filenames, explicit version suffixes, and filesystem
paths.

## Global Flags

| Flag | Value | Description |
| --- | --- | --- |
| `-C` | `<dir>` | Change to `directory` before doing anything. |
| `-inspect` | `<run-id>` | Launch the run view TUI for a specific run. |
| `-list` | none | Launch the run list TUI. |
| `-resume` | optional `session-id` | Resume an interrupted workflow; accepts an invocation-only `--until` cap. Launches TUI if no session ID is given. |
| `--external-user` | `<dir>` | Supply interactive Claude and Codex turns through a file exchange; implies no TUI. |
| `--external-user-timeout` | `<duration>` | Bound each external-user reply wait; requires `--external-user`. |
| `--until` | `<step-id>` | Stop after the named top-level step on this run or resume invocation. |
| `-reset-onboarding` | none | Clear onboarding settings, project `.validator/`, and saved onboarding runs before launching. |
| `-onboarding-from` | `<step-id>` | Start the built-in onboarding workflow from a top-level step. |
| `--profile` | `<name>` | Select the profile set for this invocation, overriding `active_profile`. |
| `-validate` | none | Validate a logical workflow or exact versioned workflow file without executing. |
| `-v` | none | Print version and exit. |
| `-version` | none | Print version and exit. |

### Selecting a profile set

`--profile <name>` chooses which profile set resolves the run's agents, for that
invocation only. It never writes configuration. See
[Agent Profiles](agent-profiles.md) for how it interacts with `active_profile`
and with resumed runs.

Unlike the other global flags, `--profile` may appear after the workflow name and
works with the `run` command form:

```bash
agent-runner --profile copilot implement-feature
agent-runner implement-feature --profile copilot
agent-runner run implement-feature --profile copilot
```

It may be given only once. Repeating it fails rather than silently choosing one
of the named sets:

```text
$ agent-runner --profile copilot --profile work implement-feature
agent-runner: --profile may only be specified once
```

Naming a profile set that does not exist fails before the run starts, and lists
what is available:

```text
$ agent-runner --profile missing implement-feature
agent-runner: profile set "missing" requested by --profile flag does not exist in the merged config; available profile sets: copilot, default
```

`--profile` is mutually exclusive with `-list` and `-inspect`, which display
existing runs and resolve no agents.

## Run Command

```text
agent-runner run <workflow> [--until <step-id>] [--param key=value] [key=value ...]
```

`agent-runner run` is a command-form alias for starting a workflow. `--param key=value` and `--param=key=value` are normalized into workflow parameters before execution.

The `<workflow>` argument is a version-free logical name such as `deploy`,
`team/deploy`, or `openspec:plan-change`. It is not a filename or path.

`agent-runner --resume <run-id> --until <step-id>` also caps a resumed invocation. Invalid or already-passed targets fail before dispatch. External-user runs reuse their saved exchange settings on resume; see [External User Mode](external-user-mode.md).

`--until <step-id>` stops successfully after the named top-level step is reached. The target step is inclusive: it runs before the workflow stops. If runtime conditions skip the target step, the workflow still stops at that position. The step ID is validated before execution begins, and nested loop or sub-workflow step IDs cannot be targeted.

Examples:

```bash
agent-runner run openspec:plan-change --param change_name=my-change
agent-runner run spec-driven:change --param change_name=my-change --param change_dir=../change-artifacts/my-change
agent-runner run spec-driven:change --param change_name=my-change --param change_dir=../change-artifacts/my-change --until accept
```

## Debug Command

`agent-runner debug` prints read-only debugging information. Exactly one debug flag must be supplied.

| Flag | Value | Description |
| --- | --- | --- |
| `--state` | `<run-id>` | Print run state JSON. |
| `--state-dir` | `<session-dir>` | Print run state JSON from a session directory. |
| `--audit-summary` | `<run-id>` | Print a redacted audit summary. |
| `--audit-summary-dir` | `<session-dir>` | Print a redacted audit summary from a session directory. |
| `--show-workflow` | `<workflow-ref>` | Print workflow YAML. |

Examples:

```bash
run_id="replace-with-run-id"
session_dir="/path/to/session-dir"

agent-runner debug --state "$run_id"
agent-runner debug --audit-summary "$run_id"
agent-runner debug --state-dir "$session_dir"
agent-runner debug --audit-summary-dir "$session_dir"
agent-runner debug --show-workflow openspec:plan-change
agent-runner debug --show-workflow builtin:openspec/plan-change-v1.0.yaml
```

`--show-workflow` is read-only. A logical namespaced reference shows the latest
embedded version; an exact `builtin:<namespace>/<file>-v<major>.<minor>.yaml`
reference or exact on-disk versioned path shows that specific definition.

## Validate

`-validate` validates workflow loading and parameters without executing the workflow.

```bash
agent-runner -validate openspec:plan-change change_name=my-change
```

`-validate` accepts workflow parameters only as `key=value`.

The workflow argument may be a version-free logical name, which resolves to the
latest version, or an existing exact versioned `.yaml`/`.yml` path. Exact paths
are for validation and inspection; they do not create a historical-version
launch channel.

## Resume

`-resume` without an ID opens the run list. `-resume <run-id>` resumes an
unfinished run from the exact workflow file recorded in its state. If the run
is already complete, the same command opens its read-only inspection view
instead of executing it again.

A closed run is never resumed: `-resume <run-id>` exits non-zero with
`run is closed and cannot be resumed: <run-id>` and executes no step. A closed
run that had already completed still opens its read-only inspection view. The check
runs before the run lock is taken and again once it is held, so a resume that
was waiting for the lock while the run was closed also stops.

## Close

```text
agent-runner close <run-id>
```

Marks an interrupted run as closed so that `--resume` refuses it, for example
when a tool driving Agent Runner abandons the run and releases its worktree.
Run it from the run's project directory, as with `--resume`. The command takes
the run lock and writes the closed marker (see
[Run State and Audit](run-state-and-audit.md#closed-runs)). It is refused, and
the run is left unchanged, while a live runner holds the lock. Closing an
already closed run succeeds. A closed run stays readable for inspection, audit,
and retention.

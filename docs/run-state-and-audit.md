---
title: Run State And Audit
group: Reference
order: 8
description: Run storage, state files, audit logs, output files, and run views.
---

# Run State And Audit

Agent Runner persists run state outside the agent session. Stored state lets runs be inspected, resumed, debugged, and audited after the agent CLI exits.

## Storage Layout

Runs are stored under:

```text
~/.agent-runner/projects/<encoded-cwd>/runs/<run-id>/
```

Important files:

| File | Purpose |
| --- | --- |
| `state.json` | Resume state, exact workflow file, workflow hash, current step, session IDs, params, captures, nested progress, and completion flag. |
| `audit.log` | JSONL event log for the run. |
| `run-metrics.json` | Versioned per-execution metrics, execution sessions, and run totals. |
| `output/` | Per-step and per-agent-call output files used by the live run view and workflows. |
| `bundled/` | Materialized bundled scripts and assets for built-in workflow runs. |
| `lock` | Run lock, held with an OS advisory lock and holding the live runner's PID. |
| `closed` | Closed-run marker; present only after the run was closed. See [Closed Runs](#closed-runs). |

## Closed Runs

A run directory that contains a file named `closed` is closed: `--resume` of an
unfinished closed run exits non-zero and executes no step. A closed run that
already finished, including one whose last step completed before the run was
finalized, still opens its read-only inspection view, as described in the
[CLI reference](cli-reference.md). Only the file's presence matters; `agent-runner close` writes `closed_at: <RFC 3339 UTC time>` into it
for reference. Status, inspection, audit, and retention treat a closed run like
any other run.

`agent-runner close <run-id>` is the supported way to close a run. A tool that
cannot run the command may create the marker directly:

1. Take an exclusive `flock` on `<run dir>/lock` (create the file if needed).
   After locking, confirm the path still refers to the file you locked;
   otherwise release it and retry. If the lock file names a live PID, the run
   is active: do not close it.
2. Write the marker atomically and durably: write a temporary file in the run
   directory, sync it, rename it to `closed`, and then sync the run directory.
   Without the directory sync, a crash can lose the marker and a later resume
   would execute the run. If either sync fails, do not report the run as
   closed.
3. Release the lock.

A resume re-checks the marker after it acquires the lock, so a resume waiting
on the lock while the marker is written stops once the lock is released.

## Audit Events

Audit events include:

| Event | Meaning |
| --- | --- |
| `run_start` | A workflow run started. |
| `run_end` | A workflow run ended. |
| `step_start` | A step started. |
| `step_end` | A step ended. |
| `iteration_start` | A loop iteration started. |
| `iteration_end` | A loop iteration ended. |
| `sub_workflow_start` | A sub-workflow started. |
| `sub_workflow_end` | A sub-workflow ended. |
| `agent_call_start` | An authenticated, validated agent call was accepted. |
| `agent_call_end` | An accepted agent call succeeded, failed, or was canceled. |
| `error` | An error was recorded. |

`run_start` records the exact versioned workflow path selected for the run, its
version-free YAML name, the content hash, and all params. A sub-workflow
`step_start` records the exact resolved child path and interpolated params;
`sub_workflow_start` and `sub_workflow_end` preserve the nested lifecycle.

The `step_end`, `iteration_end`, `sub_workflow_end`, and `run_end` events report `crash_observed` when an agent session crashed anywhere in that execution, even if the failure was absorbed and the container succeeded. Failed and exhausted end events also report `failure_kind` as `infrastructure` for a crashed agent or `step` for an ordinary failure. When the terminating failure is infrastructure, `failure_origin` identifies the crashed agent step, its audit prefix and attempt, with a bounded error or stderr excerpt. Its `executionSessionId` is the Agent Runner execution (each start or resume gets a new one), not the agent CLI session; `agentSessionId` carries the agent CLI session ID when it is known. Skipped step end events omit these fields.

`state.json` records the final `failureKind`, `crashObserved`, and `crashes` ledger. The ledger contains the crashed step ID, nested path, prefix, attempt, and available exit or error details. The infrastructure failure reason shown in the console, `state.json`, and the run list keeps only the first line of evidence, cut to 300 characters. These fields let a caller classify a completed run without reading `audit.log`.

When a repair ends before the check runs again, its failure reason labels the saved
check output: `check failed: before repair: <stderr line>`, or
`check failed with exit code N before repair` when stderr is empty. The blocked
response and repair-attempt suffixes keep their usual form, and a repair agent or
rerun target that blocks counts as a used repair attempt. A guarded action that
blocks before any repair, or a check rerun after the final repair, has no label.
A crashed repair agent keeps its infrastructure failure reason. State persists the
repair frame's `checkBeforeLastRepair` flag, and a resumed rerun replay sets it
even when an older state file lacks it; terminal check `step_end` events carry
`repair_output_before_repair: true`. Historical records without that field render
without the label. The console, run view, run list, and debug state use the same
classified run failure reason.


## Recorded Workflow Versions

`state.json` keeps the selected physical path in `workflowFile`. That filename
is the run's version authority; there is no separate version field. Resume
reloads that exact file and never substitutes a newer logical sibling. If the
file's contents changed in place, the saved `workflowHash` produces a warning
and resume continues with the current contents. If the recorded version is
missing, resume fails instead of selecting another version.

Legacy unfinished state that records an unversioned on-disk filename must be
migrated to a versioned filename. A legacy `builtin:` run cannot be migrated by
renaming an embedded file: restart it with the current binary or finish it with
the older binary that created it.

Completed runs are read-only inspection, not resume execution. They remain
inspectable when the recorded definition is missing or unversioned as long as
saved state and audit evidence can reconstruct the view. Saved-run breadcrumbs
show the recorded `v<major>.<minor>` label, or `unversioned` for legacy state;
live runs and definition previews remain version-neutral.

## Run Metrics

`run-metrics.json` is the supported machine-readable metrics artifact for a run. Schema version 3 records:

- each completed model attempt with stable role/tool identity, separate requested and effective invocation identity, nesting prefix, outcome, duration, usage state, and reported API cost;
- each terminal accepted agent call as a `kind: "agent-call"` record with call, parent-attempt, target, session, usage, and cost fields;
- structured nested model invocations from declared metrics-producing tools as `kind: "nested-agent"` records;
- loop iteration completions with identity and duration only, avoiding duplicate usage rollups;
- execution sessions with a durable `execution_session_id`, observed active duration, clean/open status, and a per-session rollup; and
- run totals for active duration, token categories, usage coverage, estimated API cost, and cost coverage.

Every lifecycle event and metric record emitted by a current Runner invocation
has the same `execution_session_id`. This identifies one `agent-runner`
invocation, including a resume; it is separate from an agent CLI's `session_id`
and does not replace the stable run ID. A per-session rollup includes only work
performed during that invocation, while the run totals remain cumulative.

Codex reports session-cumulative usage; step metrics attribute the difference
from the prior snapshot for the same Codex session.

Executable leaf-step boundaries also retain local Git checkpoint evidence. When
available it contains HEAD plus index, worktree, and untracked state; the
metrics projection exposes aggregate `files_changed`, `lines_added`, and
`lines_deleted`. Outside a supported Git worktree, or if an ending checkpoint
was not captured, the evidence is explicitly unavailable rather than zero.

The artifact is rewritten atomically after every terminal step or iteration event and finalized at `run_end`. An interrupted run therefore retains every completion already observed without exposing a partially written JSON document.

On resume, Agent Runner reads this artifact directly, retains earlier attempts,
closes any previously open session at its last observed event, and appends a
new execution session. Schema-v1 artifacts are migrated through v2 to v3.
Schema-v2 sessions receive deterministic legacy execution-session IDs; legacy
records are associated only when the persisted history makes that association
unambiguous. Ambiguous record attribution remains `unknown` and sets
`history_complete: false`. Derivable CLI, provider, model, and tool values are
preserved; identity that v1 never recorded is represented explicitly as
`unknown` with `legacy` provenance rather than inferred. Paused time between
invocations is excluded from active duration. If the existing artifact is
corrupt or uses an unsupported schema version, Agent Runner preserves it under
a unique `run-metrics.json.bak-<timestamp>` name, starts a fresh artifact with
`history_complete: false`, and prints a warning.

## Run Detail View

The run detail view uses the workflow step tree to show progress, completed steps, pending steps, and the currently selected step. If an agent session can be resumed, the detail pane shows the CLI, model, session name, session ID, prompt, and duration.

Accepted agent calls appear as dynamic child executions beneath their exact parent. Their stdout and stderr are loaded from call-specific files in `output/`; audit metadata is not treated as the child's full response. A completed parent with calls drills into a `parent turn` row and chronological call rows. See [Agent Calls](agent-calls.md) for the rendering and resume contract.

![Agent Runner run detail view with an inactive resumable OpenSpec workflow](images/workflow-implement.png)

## Debug Inspection

Read-only debug inspection commands are available for state, audit summaries, and embedded workflow YAML:

```bash
run_id="replace-with-run-id"
session_dir="/path/to/session-dir"
workflow_ref="openspec:plan-change"

agent-runner debug --state "$run_id"
agent-runner debug --audit-summary "$run_id"
agent-runner debug --state-dir "$session_dir"
agent-runner debug --audit-summary-dir "$session_dir"
agent-runner debug --show-workflow "$workflow_ref"
```

See [CLI Reference](cli-reference.md) for the full debug command reference.

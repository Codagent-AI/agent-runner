## Why

When Agent Runner receives `SIGTERM` during a headless run, it can exit while the agent CLI it launched keeps running in its own process group. The surviving agent can keep editing the worktree, and a retry can start a second agent in the same worktree (Codagent-AI/agent-runner#267).

## What Changes

- Headless runs route `SIGTERM`, `SIGINT`, and `SIGHUP` through the invocation cancellation path while an agent is running.
- The runner waits for the agent process group to exit, forcing it after the termination grace period, before it exits.
- An interrupted run stops without running later steps and stays resumable.

## Capabilities

### Modified Capabilities

- `workflow-execution`: defines shutdown-signal behavior for headless runs.

## Impact

`cmd/agent-runner`, `internal/exec`, and `internal/liverun`. Descendants that create a separate session are tracked in Codagent-AI/agent-runner#259.

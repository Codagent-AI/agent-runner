## ADDED Requirements

### Requirement: Headless run shutdown signals

While an agent invocation is active in a headless run, Agent Runner SHALL handle `SIGTERM`, `SIGINT`, and `SIGHUP` by canceling every active agent invocation. A `SIGINT` or `SIGHUP` that was ignored when Agent Runner started SHALL stay ignored.

#### Scenario: Termination during a headless agent step
- **WHEN** Agent Runner receives `SIGTERM` while a headless agent step is running
- **THEN** Agent Runner cancels the invocation

#### Scenario: Interrupt and hangup share the path
- **WHEN** Agent Runner receives `SIGINT` or `SIGHUP` while a headless agent step is running
- **THEN** Agent Runner shuts down the same way it does for `SIGTERM`

### Requirement: Shutdown waits for agent process groups

A canceled invocation's process group SHALL receive `SIGTERM`, then `SIGKILL` if it outlives the termination grace period. Agent Runner MUST NOT exit before the group is gone or a bounded wait after `SIGKILL` expires, and SHALL report a group that survives that wait. Descendants that create a separate session are not covered.

#### Scenario: Agent exits on termination
- **WHEN** the agent CLI and its process group exit after `SIGTERM`
- **THEN** Agent Runner exits after the group is gone

#### Scenario: Descendant ignores termination
- **WHEN** a process in the agent's process group ignores `SIGTERM`
- **THEN** Agent Runner kills the group after the termination grace period and only then exits

#### Scenario: Group survives forced cleanup
- **WHEN** a process group still exists after the bounded wait that follows `SIGKILL`
- **THEN** Agent Runner reports the surviving process group and keeps the interrupted outcome

### Requirement: Interrupted runs stop and stay resumable

A run interrupted by a shutdown signal SHALL stop without executing later steps, even when the interrupted step sets `continue_on_failure`, and MUST NOT be recorded as completed.

#### Scenario: Interrupted step tolerates failure
- **WHEN** a shutdown signal interrupts a step that sets `continue_on_failure`
- **THEN** no later step runs and the run can be resumed

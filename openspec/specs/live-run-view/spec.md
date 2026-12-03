# live-run-view Specification

## Purpose
Define the live run terminal interface that displays workflow execution state, streams step output, and keeps interactive workflow control inside the TUI.
## Requirements
### Requirement: Workflow invocation launches the run-view TUI

When agent-runner is invoked to run a workflow — either a fresh invocation or `--resume <session-id>` — the run-view TUI SHALL launch as the foreground display immediately and remain the sole interface for the run's duration. No streaming console output SHALL precede TUI initialization.

#### Scenario: Fresh workflow launches TUI
- **WHEN** agent-runner is invoked with a workflow name or path
- **THEN** the run-view TUI takes over the terminal with the step list populated from the workflow file, all rows in `pending`, before any step dispatches

#### Scenario: --resume launches TUI
- **WHEN** agent-runner is invoked with `--resume <session-id>` for an inactive run
- **THEN** the run-view TUI takes over with the step tree hydrated from audit.log and execution resumes from the recorded latest-step pointer

### Requirement: TTY required for TUI-launching invocations

Any agent-runner invocation that launches the TUI — workflow execution, `--resume`, `--list`, `--inspect` — SHALL require stdout to be an interactive terminal. If stdout is not a TTY, agent-runner SHALL print an error message to stderr identifying the TTY requirement and exit with a non-zero status without launching the TUI or executing the workflow. Non-TUI invocations (`--validate`, `--version`, `-v`) SHALL remain usable without a TTY.

#### Scenario: Piped stdout rejected for workflow run
- **WHEN** agent-runner is invoked to run a workflow with its stdout piped to another process
- **THEN** it prints a clear error to stderr and exits non-zero; no workflow steps dispatch

#### Scenario: Redirected stdout rejected for workflow run
- **WHEN** agent-runner is invoked to run a workflow with stdout redirected to a file
- **THEN** it prints a clear error to stderr and exits non-zero

#### Scenario: Interactive terminal proceeds
- **WHEN** agent-runner is invoked from an interactive terminal
- **THEN** the TUI launches and the workflow executes normally

#### Scenario: --validate does not require TTY
- **WHEN** `agent-runner --validate <workflow>` is invoked without a TTY (piped, redirected, or in CI)
- **THEN** validation runs and agent-runner exits with the validation outcome; the TTY check does not fire

#### Scenario: --version does not require TTY
- **WHEN** `agent-runner --version` (or `-v`) is invoked without a TTY
- **THEN** the version string is printed and agent-runner exits zero; the TTY check does not fire

### Requirement: TUI stays open after workflow completion

When the workflow reaches a terminal state, the run-view TUI SHALL remain active until explicit user exit.

On ordinary successful completion, the TUI SHALL keep the detailed run view and focus the final top-level step; the summary is available through `s`. On successful completion with warning origins, it SHALL retain the same landing behavior and show breadcrumb status `complete with warnings (N)`, with `w warnings` available to inspect the origins. It SHALL NOT automatically move selection to a warning. On failure, the TUI SHALL remain in detail, expand the failed leaf's ancestry in the root tree, and select the failed leaf without creating a manual drill scope. If multiple failed leaves share the greatest depth, the TUI SHALL select the leaf whose failure was recorded most recently, falling back to workflow order when durable failure ordering is unavailable. The summary SHALL remain available through `s`.

Once execution is terminal, detailed behavior SHALL match an inactive historical run opened through `--inspect`, including manual tree navigation, warning navigation, optional drill scope, selected-detail scrolling, resume, and the legend.

#### Scenario: Successful completion keeps detailed view

- **WHEN** the last step in the workflow completes successfully and the run has no warning origins
- **THEN** the TUI remains open displaying the detailed run view focused on the final top-level step, with the breadcrumb status showing `completed`; the summary is not auto-shown

#### Scenario: Completion with warnings keeps final-step landing

- **WHEN** the workflow completes successfully with two warning origins
- **THEN** the TUI remains in detail focused on the final top-level step, displays `complete with warnings (2)`, advertises `w warnings`, and does not auto-select a warning

#### Scenario: Failure keeps TUI open in detailed view

- **WHEN** an execution fails and the workflow halts
- **THEN** the TUI remains in detail, expands the failed ancestry, selects the failed leaf, and retains root manual scope

#### Scenario: Equally deep failures select the latest failure

- **WHEN** terminal failure contains multiple failed leaves at the greatest depth
- **THEN** the TUI selects the most recently recorded failure, or the first in workflow order when durable failure ordering is unavailable

#### Scenario: Post-completion navigation matches inspect mode

- **WHEN** the workflow is terminal and the user opens or remains in detail
- **THEN** navigation, warning navigation, and selected-detail behavior match an inactive `view-run`

#### Scenario: Resume action available after completion

- **WHEN** a terminal run has a selected resumable agent execution and the user invokes resume
- **THEN** the existing `view-run` resume behavior applies

### Requirement: Real-time step output

Autonomous shell, script, headless-agent, and agent-call stdout and stderr SHALL continue to stream and persist as produced. When the producing execution is selected, bytes SHALL appear in that row's `Current output` or `Current response` rail without waiting for completion, with the existing first-byte visibility target of 100 ms. ANSI escape sequences, including sequences split across chunks, SHALL be removed from display without altering the raw persisted bytes.

Raw output SHALL continue to be written to `<sessionDir>/output/<step-prefix>.out` and `.err` for post-run inspection, independently of audit-log truncation, where the audit prefix is escaped by replacing `/` with `__` and `:` with `_`. Agent-call output SHALL remain attributed to the call rather than its parent and SHALL use its existing persisted call-output path. Interactive agent and interactive shell executions SHALL remain excluded because Agent Runner does not read or persist their terminal traffic.

If the user manually selects another row, incoming output SHALL continue accumulating and persisting without changing selection. Selecting the producing row again SHALL show all output accumulated so far, subject to the existing large-output loading threshold.

#### Scenario: Long-running shell step output streams
- **WHEN** a selected autonomous shell execution produces stdout or stderr
- **THEN** its `Current output` rail updates without waiting for completion

#### Scenario: Selected script output streams
- **WHEN** a selected script execution produces output
- **THEN** its `Current output` rail updates without waiting for completion

#### Scenario: Headless agent output streams
- **WHEN** a selected headless agent produces filtered response output
- **THEN** its `Current response` rail updates without waiting for completion

#### Scenario: Selected call response streams separately
- **WHEN** a selected active agent call produces output
- **THEN** its `Current response` updates and the parent agent's response remains unchanged

#### Scenario: Manual selection away is not stolen
- **WHEN** the user selects another row while an execution continues producing output
- **THEN** output accumulates for the producing execution without changing tree selection

#### Scenario: Returning shows accumulated output
- **WHEN** the user reselects an execution after output accumulated while it was not selected
- **THEN** its current detail includes all accumulated output subject to lazy loading

#### Scenario: ANSI sequences are stripped in the detail pane
- **WHEN** streamed output contains ANSI color or cursor sequences
- **THEN** the selected detail renders sanitized text without corrupting the TUI

#### Scenario: Split ANSI sequence is sanitized
- **WHEN** one ANSI sequence arrives across multiple output chunks
- **THEN** the selected detail removes the complete sequence without exposing partial escape bytes

#### Scenario: First byte remains responsive
- **WHEN** a selected autonomous execution produces its first output byte
- **THEN** the run view targets displaying it within 100 ms

#### Scenario: Output persists past step completion
- **WHEN** an autonomous shell, script, headless agent, or call completes
- **THEN** its full raw stdout and stderr remain available through the established escaped-prefix output path

#### Scenario: Post-completion detail pane reads from output files
- **WHEN** a terminal run's recorded execution is selected
- **THEN** the pane reads its output files and applies the existing large-output threshold

#### Scenario: Interactive agent step has no output files
- **WHEN** an interactive agent or interactive shell exits
- **THEN** Agent Runner creates no transcript output files and selected detail fabricates no response

### Requirement: Interactive agent steps suspend the TUI

When the workflow dispatches an interactive agent step, the run-view TUI SHALL suspend, releasing the terminal so the agent process has full control. When the agent process exits, the TUI SHALL re-enter automatically without user input, regardless of the agent's exit status.

#### Scenario: Interactive step takes over terminal
- **WHEN** an interactive agent step starts
- **THEN** the run-view TUI suspends and the agent process owns the terminal

#### Scenario: Agent exits successfully and returns to TUI
- **WHEN** the interactive agent process exits with a successful outcome (completion accepted and turn durability confirmed)
- **THEN** the run-view TUI re-enters automatically, the step's row reflects `success`, and workflow execution continues

#### Scenario: Agent exits abnormally and returns to TUI
- **WHEN** the interactive agent process exits without an accepted completion event (the session was abandoned or the CLI returned non-zero)
- **THEN** the run-view TUI re-enters automatically and the step's row reflects the recorded outcome (`aborted` or `failed`, per the existing interactive-agent behavior defined in the agent-runner engine)

### Requirement: Cursor auto-follows the active step

While the workflow is running, active-step auto-follow SHALL begin engaged. It SHALL expand the active ancestry in the root workflow tree, select the active leaf itself, and keep that row visible. Active leaves include ordinary steps, iterations when they are the execution frontier, UI steps, agent calls, and steps executing inside a repair attempt (the inline repair agent, or a replayed step under a `rerun` container). While a repair attempt is active, the owning check row SHALL show a static in-progress indicator and the `(repairing N/M)` suffix, and its attempt children SHALL be expanded inline.

Auto-follow SHALL NEVER drill into or out of a sub-workflow, loop, iteration, group, or agent parent. Entering and leaving nested execution SHALL change inline expansion and selection without changing the manual breadcrumb scope.

Up/Down tree navigation, manual drill-in or drill-out, and scrolling upward within the selected response SHALL pause active-step auto-follow. While paused, execution progress SHALL NOT change selection. When the active ancestry remains inside the current manual scope, it SHALL remain expanded while the user inspects another row.

Pressing `l` SHALL return to root manual scope when needed, expand the current active ancestry, select the active leaf, scroll its response to the tail, and re-engage both active-step follow and response tail-follow.

#### Scenario: Active step advances to peer
- **WHEN** auto-follow is engaged and execution moves to a peer
- **THEN** selection moves to that peer and its selected detail is shown

#### Scenario: Active step enters a sub-workflow
- **WHEN** auto-follow is engaged and execution enters a nested sub-workflow
- **THEN** the sub-workflow ancestry expands inline, the active leaf is selected, and the breadcrumb scope does not change

#### Scenario: Active step enters a loop iteration
- **WHEN** auto-follow is engaged and execution enters a loop iteration
- **THEN** the loop and iteration ancestry expand inline, the active leaf is selected, and the breadcrumb scope does not change

#### Scenario: Active call becomes selected leaf
- **WHEN** an accepted agent call becomes the active execution frontier
- **THEN** its parent expands inline and the call row becomes selected without drill-in

#### Scenario: Active step leaves a sub-workflow
- **WHEN** execution leaves nested work and advances elsewhere
- **THEN** inline active expansion updates without changing manual drill scope

#### Scenario: Manual navigation pauses auto-follow
- **WHEN** the user moves tree selection with Up or Down
- **THEN** auto-follow pauses and execution progress does not steal selection

#### Scenario: Manual drill pauses auto-follow
- **WHEN** the user drills in or out manually
- **THEN** auto-follow pauses and the chosen scope remains under user control

#### Scenario: Response scroll-up pauses auto-follow
- **WHEN** the user presses `k` or scrolls upward with the mouse within the selected response
- **THEN** active-step follow and response tail-follow both pause

#### Scenario: Paused active ancestry remains visible in scope
- **WHEN** auto-follow is paused, the user selects another row, and the active leaf remains inside the current scope
- **THEN** the active ancestry remains expanded while selection stays where the user placed it

#### Scenario: Jump-to-live re-engages auto-follow
- **WHEN** the user presses `l` while follow is paused
- **THEN** the view returns to root scope if needed, expands and selects the active leaf, moves its response to the tail, and resumes both follow modes without drilling

#### Scenario: Failure jumps cursor to the failed step
- **WHEN** the workflow reaches failed terminal state
- **THEN** the root tree expands and selects the failed leaf without creating a drill scope, regardless of the prior follow state

#### Scenario: Active step enters an inline repair
- **WHEN** auto-follow is engaged and a check starts its inline repair agent
- **THEN** the check row shows `(repairing 1/1)`, its attempt children expand, and selection moves to the `repair 1` row

#### Scenario: Active step replays under a rerun
- **WHEN** auto-follow is engaged and a rerun replays `open-draft-pr`
- **THEN** selection moves to the replayed `open-draft-pr` row under `rerun 1` without changing the breadcrumb scope

#### Scenario: Recovery collapses to the check
- **WHEN** the replayed check passes
- **THEN** the check row shows `✓` with `(repaired 1/1)` and auto-follow moves to the next peer

### Requirement: Detail-pane tail-follow

While response/output is streaming into the selected execution and response tail-follow is engaged, the detail viewport SHALL remain pinned to its tail. Active-step follow does not need to be engaged as long as that producing execution remains selected.

Pressing `k` or scrolling upward with the mouse SHALL expose earlier visual rows within that selected execution and pause both response tail-follow and active-step auto-follow. Later bytes and later workflow steps SHALL NOT change the selected row or its chosen scroll position while follow is paused.

Pressing `t` SHALL move to the tail of the same selected execution and re-engage response tail-follow only. It SHALL NOT change tree selection or re-engage active-step auto-follow. Pressing `l` SHALL perform the jump-to-live behavior and re-engage both. `End` and uppercase `G` SHALL remain unbound.

#### Scenario: Streaming output auto-tails
- **WHEN** new bytes arrive for the selected producing execution while response tail-follow is engaged
- **THEN** the newest response/output remains visible

#### Scenario: User scroll pauses tail-follow
- **WHEN** the user scrolls to earlier rows of the current response
- **THEN** the viewport and selected row remain where the user placed them as output and workflow execution continue

#### Scenario: Output arrives while paused
- **WHEN** new bytes arrive after response tail-follow was paused
- **THEN** the user's selected row and scroll position do not change

#### Scenario: t re-engages tail-follow
- **WHEN** the user presses `t` while follow is paused
- **THEN** the viewport moves to the selected execution's tail, re-engages continuous tail-follow for that selected execution, and does not select the workflow's active leaf

#### Scenario: l follows current active execution
- **WHEN** the user presses `l` while either follow mode is paused
- **THEN** the current active leaf is selected at its response tail and both follow modes resume

#### Scenario: End and G are not bound
- **WHEN** the user presses `End` or uppercase `G`
- **THEN** neither key changes selection or detail scrolling

### Requirement: Quit during live run

While the workflow is running, pressing `q` or Escape at the top level SHALL prompt the user for confirmation before quitting. Declining SHALL dismiss the prompt and leave the workflow running. Ctrl+C SHALL quit immediately, bypassing confirmation, in every live-run-view state while the TUI owns the terminal, including while confirmation prompts, overlays, or focused UI steps are visible.

When a supervised agent invocation (a headless agent CLI running in its own process group) is active, the confirmation prompt SHALL state that quitting stops the active agent step and that the run can be resumed. Confirming, or pressing Ctrl+C, SHALL cancel every active supervised agent invocation and wait, within a bound, for its process group to shut down (SIGTERM, then SIGKILL after the termination grace) before the app exits. The canceled step SHALL NOT record a result, so the run's persisted state is left as it was mid-step and the run remains resumable with `agent-runner --resume`. No later step, agent invocation, or subprocess SHALL start after the quit.

When no supervised agent invocation is active, the confirmation prompt SHALL state that any active subprocess is not stopped and keeps running in the background. Confirming, or pressing Ctrl+C, SHALL exit the app without killing a running shell command or script; it is orphaned. Interactive terminal handoff and terminal hangup are outside this quit behavior. After the workflow has finished, `q` and `Ctrl+C` SHALL exit the app immediately without confirmation; Escape at the top level SHALL follow the run-view exit behavior specified by the `view-run` capability. The confirmation does not fire while the TUI is suspended for an interactive agent step, because during that window keystrokes are received by the agent, not the TUI.

#### Scenario: Confirmation requested on q mid-run
- **WHEN** the user presses `q` while the workflow is running and the TUI is not suspended for an interactive step
- **THEN** a confirmation prompt is displayed stating that the active subprocess will be orphaned on confirm; the workflow continues while the prompt is open

#### Scenario: Ctrl+C exits immediately mid-run
- **WHEN** the user presses `Ctrl+C` while the workflow is running and the TUI is not suspended for an interactive step
- **THEN** the app quits without displaying a confirmation prompt, stopping any active supervised agent invocation as for a confirmed quit

#### Scenario: Confirmation requested on Escape at top level mid-run
- **WHEN** the user presses Escape at the top level of the run view while the workflow is running
- **THEN** the same confirmation prompt as for `q` is displayed; the workflow continues while the prompt is open

#### Scenario: Escape inside a drilled-in view drills out, not quit
- **WHEN** the user presses Escape while drilled into a sub-workflow, loop, or iteration (not at the top level) and the workflow is running
- **THEN** the view drills out one level as specified by the `view-run` capability; no confirmation is displayed

#### Scenario: Prompt describes stopping an active agent step
- **WHEN** the user presses `q` while a supervised agent invocation is active
- **THEN** the confirmation prompt states that quitting stops the active agent step and that the run can be resumed with `agent-runner --resume`

#### Scenario: Confirmation accepted stops the active agent step
- **WHEN** the user confirms quit while a supervised agent invocation is active
- **THEN** the invocation is canceled, its process group is shut down within a bounded wait, the app exits, the step records no result, no later step starts, and the run remains resumable

#### Scenario: Confirmation accepted orphans other subprocesses
- **WHEN** the user confirms quit while no supervised agent invocation is active and a shell command or script is running
- **THEN** the prompt had stated that the active subprocess keeps running; the app exits, the subprocess is not killed and continues executing in the background, and no later step starts

#### Scenario: Confirmation declined keeps running
- **WHEN** the user declines quit
- **THEN** the prompt is dismissed and the workflow continues uninterrupted

#### Scenario: Keystrokes during interactive step reach the agent
- **WHEN** the user presses `q` or `Ctrl+C` while the TUI is suspended for an interactive agent step
- **THEN** the keystroke is delivered to the agent process (not the TUI); no confirmation is displayed by agent-runner

#### Scenario: No confirmation after completion
- **WHEN** the workflow has finished and the user presses `q` or `Ctrl+C`
- **THEN** the app exits immediately

#### Scenario: Escape after completion follows run-view exit behavior
- **WHEN** the workflow has finished and the user presses Escape at the top level
- **THEN** the view follows the top-level Escape behavior specified by the `view-run` capability

### Requirement: UI steps render inside the live-run-view chrome

When the active execution is `mode: ui`, the live run view SHALL render its title, body, inputs, and actions inside the ordinary selected-detail chrome. The root tree SHALL expose the UI step through inline active-ancestry expansion without automatic drill-in, and the active UI row SHALL be selected while auto-follow is engaged.

The workflow breadcrumb and tree SHALL remain visible. UI content SHALL remain bounded by the detail width and height. The selected UI detail SHALL group form content under `Current form` and its eventual recorded result under `Current outcome`.

When auto-follow is paused because the user navigated or manually drilled elsewhere, a newly active UI step SHALL NOT force a scope or selection change. The explicit `l` action SHALL return to root scope, expand and select the active UI leaf, and re-engage follow without resolving the UI step.

Existing UI input routing and quit behavior SHALL remain: Left/Right, Tab, Shift-Tab, Enter, and other keys operate the selected form only when applicable to its focused control; Up/Down remain tree navigation; Ctrl+C exits immediately; and keys consumed by the form SHALL NOT trigger chrome actions. Enter SHALL drill only when a non-UI drillable container is selected. The live run view SHALL NOT retain a separate `d` drill shortcut.

#### Scenario: Workflow name and sidebar visible during a UI step
- **WHEN** a UI step is selected and active
- **THEN** the workflow breadcrumb, inline active tree, and UI form are visible together

#### Scenario: UI step body wraps within the content area
- **WHEN** UI content exceeds the available detail width
- **THEN** it wraps within that pane rather than extending beyond the chrome

#### Scenario: Active UI ancestry expands without drilling
- **WHEN** auto-follow is engaged and execution enters a nested UI step
- **THEN** the root tree expands and selects the UI leaf without changing breadcrumb scope

#### Scenario: Sidebar reflects the active UI step
- **WHEN** the active execution is a UI step and auto-follow is engaged
- **THEN** the tree highlights that UI leaf as in-progress and retains final statuses on prior steps

#### Scenario: UI step in sibling sub-workflow leaves stale drill-in
- **WHEN** the user manually navigated or drilled away before a UI step becomes active
- **THEN** the UI step remains pending without forcing a scope or selection change

#### Scenario: Jump-to-live returns to UI without drilling
- **WHEN** a UI step is active and the user presses `l`
- **THEN** the view returns to root scope, expands and selects the UI leaf, and leaves the form unresolved

#### Scenario: UI step input does not trigger chrome quit
- **WHEN** a selected UI control consumes Left, Right, Tab, Shift-Tab, or Enter
- **THEN** the form handles the key without triggering navigation or quit

#### Scenario: Ctrl+C during focused UI step exits immediately
- **WHEN** the user presses Ctrl+C while a UI step is selected
- **THEN** the application exits immediately and the UI step remains unresolved

### Requirement: Metrics update during an active run

While the workflow runs, completed executions SHALL expose collected usage and cost immediately through their selected detail. Run-so-far metrics SHALL remain available through the summary. A re-executed step SHALL show its latest attempt in selected detail while run totals include every attempt.

#### Scenario: Completed step shows metrics mid-run
- **WHEN** an agent step or call completes while later work remains active
- **THEN** selecting it shows its collected usage and cost without waiting for run completion

#### Scenario: Re-executed step shows latest attempt mid-run
- **WHEN** a logical step completes another attempt during the run
- **THEN** selected detail shows the latest attempt while run-so-far totals include all attempts

### Requirement: Live agent-call visibility

Accepted autonomous-headless agent calls SHALL appear as independently selectable child executions beneath their parent. Each call SHALL update status and output independently and SHALL remain visible after success, failure, or child CLI launch failure.

An active call SHALL participate in active-leaf expansion and selection. Its response SHALL stream separately into its own `Current response` rail. When an interactive parent owns the terminal, Agent Runner SHALL NOT interrupt terminal ownership; calls recorded during that interval SHALL appear when the TUI returns.

#### Scenario: Autonomous call appears live
- **WHEN** an autonomous-headless parent starts an accepted call
- **THEN** the tree inserts an in-progress call row beneath that parent

#### Scenario: Called-child output streams separately
- **WHEN** the active call produces output
- **THEN** its selected response updates without attributing bytes to the parent

#### Scenario: CLI launch failure updates live row
- **WHEN** the child CLI fails to launch
- **THEN** the call row transitions to failed and remains selectable

#### Scenario: Auto-follow enters and leaves call
- **WHEN** active-step follow is engaged as an agent call starts and later finishes
- **THEN** selection moves to the active call without drilling and then advances to the next active execution point

#### Scenario: Manual navigation pauses call auto-follow
- **WHEN** the user navigates manually before or during an active call
- **THEN** selection remains where the user placed it while the call stays visible in the in-scope active ancestry

#### Scenario: Active call carries running indicator
- **WHEN** a parent and its active call both have in-progress status
- **THEN** the call displays the blinking running indicator and the parent retains a static running indicator

#### Scenario: Call completion is independent of parent
- **WHEN** a called child succeeds or fails while its parent remains active
- **THEN** the call row displays its terminal status without assigning that status to the parent

#### Scenario: Interactive parent retains terminal ownership
- **WHEN** an interactive parent records calls while it owns the terminal
- **THEN** the TUI does not interrupt it

#### Scenario: Interactive-parent calls appear after return
- **WHEN** an interactive parent returns terminal ownership after recording calls
- **THEN** the resumed run view reconstructs those calls beneath the parent from persisted evidence

### Requirement: Breadcrumb shows a non-default profile set

When a run's resolved profile set is any name other than `default`, the run-view breadcrumb SHALL include a
`profile: <name>` segment, rendered in the same dim style and separated by the same `·` separator as the
existing recorded-version segment that follows the top-level workflow name. When the resolved profile set
is `default`, the breadcrumb SHALL be unchanged from its current form.

The rule depends only on the resolved name, not on where the selection came from, so an explicit
`--profile default` displays nothing extra.

The run view SHALL take the name from the profile set recorded in the run's state file, and SHALL render the
segment for every entry mode that displays a run, including a live run in progress. This differs from the
adjacent recorded-version segment, which is deliberately populated only when the run view is entered from
the run list or from `--inspect`; the profile segment SHALL NOT inherit that restriction.

#### Scenario: Overridden profile set shown

- **WHEN** the run view displays a run whose resolved profile set is `copilot`
- **THEN** the breadcrumb includes a dim `· profile: copilot` segment

#### Scenario: Config-selected non-default profile set shown

- **WHEN** the run view displays a run started with no `--profile` flag in a project whose config sets
  `active_profile: work`
- **THEN** the breadcrumb includes a dim `· profile: work` segment

#### Scenario: Default profile set not shown

- **WHEN** the run view displays a run whose resolved profile set is `default`
- **THEN** the breadcrumb includes no profile segment

#### Scenario: Explicit default override not shown

- **WHEN** the run view displays a run started with `--profile default`
- **THEN** the breadcrumb includes no profile segment

#### Scenario: Segment renders during a live run

- **WHEN** a run started with `--profile copilot` is in progress and its live run view is displayed
- **THEN** the breadcrumb includes the `profile: copilot` segment while the run is still executing

#### Scenario: Shell-only workflow with a non-default profile set

- **WHEN** the run view displays a run of a shell-only workflow whose resolved profile set is `copilot`
- **THEN** the breadcrumb includes the `profile: copilot` segment, since a profile set is resolved for every
  run

#### Scenario: Coexists with the recorded version segment

- **WHEN** the run view displays a run that has both a recorded workflow version and resolved profile set
  `copilot`
- **THEN** the breadcrumb shows both segments after the top-level workflow name, and neither replaces the
  other

#### Scenario: Profile segment survives navigation into nested scopes

- **WHEN** the run view for a run with resolved profile set `copilot` is navigated into a sub-workflow so the
  breadcrumb shows the nesting path
- **THEN** the `profile: copilot` segment is still present

#### Scenario: Inspecting a finished run

- **WHEN** `agent-runner --inspect <run-id>` opens a finished run whose state file records profile set
  `copilot`
- **THEN** the breadcrumb includes the `profile: copilot` segment

#### Scenario: Profile segment truncates with the breadcrumb

- **WHEN** the terminal is too narrow to render the breadcrumb and the profile segment alongside the chrome
  logo
- **THEN** the breadcrumb line truncates as it does today without wrapping or overflowing the chrome

### Requirement: Estimated costs during an active run

While a workflow runs, a completed Codex execution's estimated cost SHALL be available in its selected detail as soon as the execution completes, with the same estimate marker and label as the inspect view. Run-so-far totals in the summary SHALL include estimates and carry the estimate marker whenever they include one.

#### Scenario: Codex estimate shown mid-run
- **WHEN** a Codex step with an eligible estimate completes while later steps are still running
- **THEN** selecting it shows its estimated cost with the estimate marker without waiting for run completion

#### Scenario: Run-so-far total includes an estimate
- **WHEN** the run-so-far summary includes a completed Codex step's estimated cost
- **THEN** the total includes that amount and carries the estimate marker


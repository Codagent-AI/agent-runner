# validator-gate-coverage Specification

## Purpose
Keep `core/run-validator` from recording a validator pass when Agent Validator selected no gates for task work that configured gates cover.

## Requirements
### Requirement: No applicable gates after committed task work

`core/run-validator` SHALL accept an optional `baseline` parameter, defaulting to empty, naming the commit a task started from. `core/implement-task` SHALL pass the HEAD it captured before `generate-code` as `baseline`. When `baseline` is set and Agent Validator exits 0 with `Status: no_applicable_gates`, `run-validator.sh` SHALL run `agent-validator detect --commit <commit>` for each commit between `baseline` and `HEAD`. If any of those runs reports applicable gates (exit 0), or `baseline` is not a commit, or any of them fails with an exit other than 0 or 2, the step SHALL fail and SHALL NOT record `PASS`. A failure SHALL write `FAIL` to `result_file` when one is given, followed by a reason that starts with `required gates did not run` and names the baseline and the gated commits. When every commit reports no applicable gates (exit 2), or no commit follows `baseline`, the step SHALL pass as before. When `baseline` is empty, every validator outcome SHALL be handled as before this requirement. The `fix-violations` repair SHALL be told not to change or commit code for this failure.

#### Scenario: Committed gated change does not pass
- **WHEN** the task committed a change that configured gates cover, and Agent Validator then exits 0 with `Status: no_applicable_gates`
- **THEN** `run-validator` fails, and `result_file` starts with `FAIL` followed by a `required gates did not run` reason naming the gated commit

#### Scenario: Change with no applicable gates still passes
- **WHEN** the task committed only changes no gate covers, and Agent Validator exits 0 with `Status: no_applicable_gates`
- **THEN** `agent-validator detect --commit` exits 2 for every task commit, and `run-validator` records `PASS`

#### Scenario: No task commits
- **WHEN** `HEAD` equals `baseline` and Agent Validator exits 0 with `Status: no_applicable_gates`
- **THEN** `run-validator` records `PASS` without running `detect`

#### Scenario: Gate detection fails
- **WHEN** Agent Validator exits 0 with `Status: no_applicable_gates` and `agent-validator detect --commit` exits with a code other than 0 or 2
- **THEN** `run-validator` fails with a `required gates did not run` reason

#### Scenario: Callers without a baseline are unchanged
- **WHEN** `run-validator` runs without `baseline`
- **THEN** a validator exit of 0 records `PASS` and any other exit records `FAIL`, as before

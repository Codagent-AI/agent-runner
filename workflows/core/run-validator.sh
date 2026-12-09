#!/bin/sh
set -eu

validator=${AGENT_RUNNER_VALIDATOR_EXECUTABLE:-agent-validator}

IFS= read -r payload || :
task_file=$(printf '%s' "$payload" | "$AGENT_RUNNER_EXECUTABLE" internal json-value task_file)
task_compliance=$(printf '%s' "$payload" | "$AGENT_RUNNER_EXECUTABLE" internal json-value task_compliance)
result_file=$(printf '%s' "$payload" | "$AGENT_RUNNER_EXECUTABLE" internal json-value result_file)
# Optional: inputs written before baseline existed have no such key.
baseline=$(printf '%s' "$payload" | "$AGENT_RUNNER_EXECUTABLE" internal json-value baseline 2>/dev/null) || baseline=

set -- run --report
if [ "$task_compliance" = true ] && [ -n "$task_file" ]; then
  set -- "$@" --enable-review task-compliance --context-file "$task_file"
fi

if [ -n "${AGENT_RUNNER_METRICS_CONSUMER:-}" ] && [ -n "${AGENT_RUNNER_METRICS_CONTEXT:-}" ]; then
  set -- "$@" --metrics-consumer "$AGENT_RUNNER_METRICS_CONSUMER" --metrics-context "$AGENT_RUNNER_METRICS_CONTEXT"
fi

if [ -z "$result_file" ] && [ -z "$baseline" ]; then
  exec "$validator" "$@"
fi

# skipped_gates_reason prints why a validator run that selected no gates must
# not pass, or nothing when the task's committed work has no applicable gates.
# The validator picks its diff from its own state, so after the task commits
# its work it can select nothing even though gates cover the committed files.
# `detect --commit` takes precedence over that state, so each commit since the
# task baseline is checked on its own.
skipped_gates_reason() {
  if ! git rev-parse --verify --quiet "$baseline^{commit}" >/dev/null; then
    printf 'required gates did not run: Agent Validator reported no_applicable_gates and the task baseline %s is not a commit\n' "$baseline"
    return
  fi
  commits=$(git rev-list --reverse "$baseline..HEAD") || {
    printf 'required gates did not run: Agent Validator reported no_applicable_gates and commits since task baseline %s could not be listed\n' "$baseline"
    return
  }
  gated=
  for commit in $commits; do
    detect_status=0
    "$validator" detect --commit "$commit" >/dev/null 2>&1 || detect_status=$?
    case "$detect_status" in
      0) gated="$gated $commit" ;;
      2) ;;
      *)
        printf 'required gates did not run: Agent Validator reported no_applicable_gates and could not check gates for commit %s since task baseline %s (detect exit %s); commits found to change gated files before it:%s\n' "$commit" "$baseline" "$detect_status" "${gated:- none}"
        return
        ;;
    esac
  done
  if [ -n "$gated" ]; then
    printf 'required gates did not run: Agent Validator reported no_applicable_gates, but commits since task baseline %s change files covered by configured gates:%s\n' "$baseline" "$gated"
    printf 'The validator did not select the committed task work, so its checks and reviews were not run. Editing code cannot fix this; run the gated checks against the task baseline instead.\n'
  fi
}

stdout_file=$(mktemp)
stderr_file=$(mktemp)
trap 'rm -f "$stdout_file" "$stderr_file"' EXIT
result=0
"$validator" "$@" >"$stdout_file" 2>"$stderr_file" || result=$?
cat "$stdout_file"
cat "$stderr_file" >&2

reason=
if [ "$result" -eq 0 ] && [ -n "$baseline" ] && grep -Eq '^Status: no_applicable_gates[[:space:]]*$' "$stdout_file"; then
  reason=$(skipped_gates_reason)
fi

if [ "$result" -eq 0 ] && [ -z "$reason" ]; then
  if [ -n "$result_file" ]; then
    printf 'PASS\n' >"$result_file"
  fi
  exit 0
fi

if [ -n "$reason" ]; then
  printf '%s\n' "$reason" >&2
  result=1
fi
if [ -n "$result_file" ]; then
  {
    printf 'FAIL\n'
    if [ -n "$reason" ]; then
      printf '%s\n' "$reason"
    fi
    cat "$stdout_file" "$stderr_file"
  } >"$result_file"
fi
exit "$result"

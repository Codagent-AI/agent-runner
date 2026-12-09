//go:build darwin || linux

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/codagent/agent-runner/internal/stateio"
)

// The fake agent starts a descendant that ignores SIGTERM and holds none of the
// agent's pipes, so only the forced process-group cleanup can remove it.
const shutdownFakeAgent = `#!/bin/sh
(trap '' TERM INT HUP; exec sleep 60) </dev/null >/dev/null 2>&1 &
echo $$ > "$FAKE_AGENT_PID_FILE.tmp"
mv "$FAKE_AGENT_PID_FILE.tmp" "$FAKE_AGENT_PID_FILE"
sleep 60
`

const shutdownWorkflow = `name: shutdown-signal
description: waits on a headless agent
steps:
  - id: wait
    agent: headless
    session: new
    mode: autonomous
    prompt: wait
    continue_on_failure: true
  - id: after
    command: touch after-step-ran
`

const shutdownConfig = `profiles:
  default:
    agents:
      headless:
        default_mode: autonomous
        cli: claude
`

func TestHeadlessRunShutdownSignalsTerminateAgentProcessGroup(t *testing.T) {
	buildDir := t.TempDir()
	runnerBin := filepath.Join(buildDir, "agent-runner")
	buildAgentRunner(t, findRepoRoot(t), runnerBin)

	for _, tt := range []struct {
		sig          syscall.Signal
		externalUser bool
	}{
		{sig: syscall.SIGTERM},
		{sig: syscall.SIGINT},
		{sig: syscall.SIGHUP},
		{sig: syscall.SIGTERM, externalUser: true},
	} {
		name, workflow, args := tt.sig.String(), shutdownWorkflow, []string{"--headless"}
		if tt.externalUser {
			name += " external user"
			workflow = strings.Replace(workflow, "    mode: autonomous\n", "    mode: interactive\n", 1)
		}
		t.Run(name, func(t *testing.T) {
			if tt.externalUser {
				args = []string{"--external-user", t.TempDir()}
			}
			project, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			home := t.TempDir()
			binDir := t.TempDir()
			pidFile := filepath.Join(t.TempDir(), "agent.pid")
			writeShutdownFixture(t, filepath.Join(binDir, "claude"), shutdownFakeAgent, 0o755)
			writeShutdownFixture(t, filepath.Join(project, ".agent-runner", "workflows", "shutdown-signal-v1.0.yaml"), workflow, 0o600)
			writeShutdownFixture(t, filepath.Join(project, ".agent-runner", "config.yaml"), shutdownConfig, 0o600)

			var out bytes.Buffer
			cmd := exec.Command(runnerBin, append(args, "shutdown-signal")...)
			cmd.Dir = project
			cmd.Env = smokeCommandEnv(os.Environ(),
				"AGENT_RUNNER_NO_TUI=1",
				"HOME="+home,
				"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FAKE_AGENT_PID_FILE="+pidFile,
			)
			cmd.Stdout = &out
			cmd.Stderr = &out
			if err := cmd.Start(); err != nil {
				t.Fatalf("start runner: %v", err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()

			pgid := waitForAgentPID(t, pidFile, exited, &out)
			t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
			if err := cmd.Process.Signal(tt.sig); err != nil {
				t.Fatalf("signal runner: %v", err)
			}

			var waitErr error
			select {
			case waitErr = <-exited:
			case <-time.After(20 * time.Second):
				t.Fatal("runner did not exit after the signal")
			}
			// The group must already be gone when the runner has exited. Allow
			// only for the kernel reaping orphans that were just killed.
			deadline := time.Now().Add(time.Second)
			for !errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
				if time.Now().After(deadline) {
					t.Fatalf("agent process group %d survived the runner\n%s", pgid, out.String())
				}
				time.Sleep(10 * time.Millisecond)
			}
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("runner exit = %v, want a handled exit with code 1\n%s", waitErr, out.String())
			}
			if !strings.Contains(out.String(), "workflow stopped") {
				t.Fatalf("interrupted step did not stop the workflow\n%s", out.String())
			}
			if _, err := os.Stat(filepath.Join(project, "after-step-ran")); !os.IsNotExist(err) {
				t.Fatalf("run continued past the interrupted step\n%s", out.String())
			}
			states, err := filepath.Glob(filepath.Join(home, ".agent-runner", "projects", "*", "runs", "shutdown-signal-*", "state.json"))
			if err != nil || len(states) != 1 {
				t.Fatalf("run state files = %v, %v", states, err)
			}
			state, err := stateio.ReadState(states[0])
			if err != nil {
				t.Fatalf("read run state: %v", err)
			}
			if state.Completed {
				t.Fatal("interrupted run was recorded as completed")
			}
		})
	}
}

func writeShutdownFixture(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func waitForAgentPID(t *testing.T, pidFile string, exited <-chan error, out *bytes.Buffer) int {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		if data, err := os.ReadFile(pidFile); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatalf("parse agent pid: %v", err)
			}
			return pid
		}
		select {
		case err := <-exited:
			t.Fatalf("runner exited before the agent started: %v\n%s", err, out.String())
		case <-deadline:
			t.Fatal("fake agent did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

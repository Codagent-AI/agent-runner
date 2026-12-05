package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codagent/agent-runner/internal/audit"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/stateio"
)

func TestCloseCommand(t *testing.T) {
	// Same isolation as the metrics recover test: an isolated project under the
	// real home, removed on cleanup.
	project := t.TempDir()
	t.Chdir(project)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(home, ".agent-runner", "projects", audit.EncodePath(project))
	t.Cleanup(func() { _ = os.RemoveAll(projectDir) })
	newRun := func(id string) string {
		dir := filepath.Join(projectDir, "runs", id)
		state := model.RunState{RunID: id, WorkflowName: "missing-workflow", CurrentStep: model.CurrentStep{Nested: &model.NestedStepState{StepID: "step"}}}
		if err := stateio.WriteState(&state, dir); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("closes an interrupted run", func(t *testing.T) {
		dir := newRun("close-interrupted")
		if code := dispatchRunCommand([]string{"close", "close-interrupted"}, &commandFlags{}); code != 0 {
			t.Fatalf("close exit = %d", code)
		}
		if closed, err := runlock.IsClosed(dir); err != nil || !closed {
			t.Fatalf("closed=%v err=%v", closed, err)
		}
		origStderr := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		code := handleResume("close-interrupted")
		_ = w.Close()
		os.Stderr = origStderr
		out, _ := io.ReadAll(r)
		if code == 0 || !strings.Contains(string(out), "run is closed and cannot be resumed: close-interrupted") {
			t.Fatalf("--resume of a closed run: exit=%d stderr=%q", code, out)
		}
	})
	t.Run("audit-completed closed run is not refused", func(t *testing.T) {
		dir := newRun("close-audit-completed")
		auditLog := "2026-07-25T00:00:00Z run_end {\"outcome\":\"success\"}\n"
		if err := os.WriteFile(filepath.Join(dir, "audit.log"), []byte(auditLog), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runlock.Close(dir); err != nil {
			t.Fatal(err)
		}
		origStderr := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		_ = handleResume("close-audit-completed")
		_ = w.Close()
		os.Stderr = origStderr
		out, _ := io.ReadAll(r)
		if strings.Contains(string(out), "run is closed") {
			t.Fatalf("completed closed run was refused instead of opening for inspection: %q", out)
		}
	})
	t.Run("refuses an active run", func(t *testing.T) {
		dir := newRun("close-active")
		before, _ := os.ReadFile(filepath.Join(dir, "state.json"))
		if pid, err := runlock.Acquire(dir); err != nil || pid != 0 {
			t.Fatalf("acquire: pid=%d err=%v", pid, err)
		}
		defer runlock.Delete(dir)
		if code := dispatchRunCommand([]string{"close", "close-active"}, &commandFlags{}); code == 0 {
			t.Fatal("close of an active run exited 0")
		}
		if closed, _ := runlock.IsClosed(dir); closed {
			t.Fatal("close wrote the marker on an active run")
		}
		after, _ := os.ReadFile(filepath.Join(dir, "state.json"))
		if !bytes.Equal(before, after) {
			t.Fatal("close changed the active run's state")
		}
	})
	t.Run("rejects missing run", func(t *testing.T) {
		if code := dispatchRunCommand([]string{"close", "no-such-run"}, &commandFlags{}); code == 0 {
			t.Fatal("close of a missing run exited 0")
		}
	})
}

//go:build !windows

package runner

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/codagent/agent-runner/internal/exec"
	"github.com/codagent/agent-runner/internal/model"
	"github.com/codagent/agent-runner/internal/runlock"
	"github.com/codagent/agent-runner/internal/stateio"
)

// TestResumeRefusesRunClosedByLockHolder follows the documented manual close:
// another holder flocks <run dir>/lock without writing a PID, writes the
// marker, then releases. A resume waiting on that lock must stop with
// ErrRunClosed whether the lock is released while it waits or only after its
// acquisition attempts run out.
func TestResumeRefusesRunClosedByLockHolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	workflowPath := filepath.Join(t.TempDir(), "work-v1.0.yaml")
	if err := os.WriteFile(workflowPath, []byte("name: work\nsteps:\n  - id: step\n    command: echo ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		holdFor time.Duration
	}{
		{name: "released while the resume waits", holdFor: 50 * time.Millisecond},
		{name: "held past the acquisition attempts", holdFor: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := filepath.Join(t.TempDir(), "closed-run")
			state := model.RunState{WorkflowFile: workflowPath, WorkflowName: "work", CurrentStep: model.CurrentStep{Nested: &model.NestedStepState{StepID: "step"}}}
			if err := stateio.WriteState(&state, session); err != nil {
				t.Fatal(err)
			}
			released := make(chan struct{})
			closeAsExternalTool := func() {
				lock, err := os.OpenFile(filepath.Join(session, "lock"), os.O_RDWR|os.O_CREATE, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { // #nosec G115 -- live file descriptor
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(session, runlock.ClosedMarkerName), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				go func() {
					defer close(released)
					time.Sleep(tc.holdFor)
					_ = lock.Close()
				}()
			}

			process := &mockRunner{results: []exec.ProcessResult{{ExitCode: 0}}}
			result, err := ResumeWorkflow(filepath.Join(session, "state.json"), &Options{
				ProcessRunner: process, GlobExpander: &mockGlob{}, Log: &mockLog{}, BeforeResumeLock: closeAsExternalTool,
			})
			<-released
			if !errors.Is(err, ErrRunClosed) || result != ResultFailed {
				t.Fatalf("result=%s err=%v, want ErrRunClosed", result, err)
			}
			if len(process.calls) != 0 {
				t.Fatalf("closed run executed steps: %v", process.calls)
			}
		})
	}
}

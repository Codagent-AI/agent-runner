//go:build darwin || linux

package liverun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	iexec "github.com/codagent/agent-runner/internal/exec"
)

// releaseHalt unparks goroutines held by a quitting coordinator so tests do
// not leak them. Production never closes the halt channel: the process exits.
func releaseHalt(t *testing.T, c *Coordinator) {
	t.Helper()
	t.Cleanup(func() { close(c.halt) })
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(data)) != "" {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr != nil {
				t.Fatalf("parse pid: %v", parseErr)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// processGone polls briefly: a killed process can stay visible as a zombie
// until its new parent reaps it.
func processGone(pid int) bool {
	deadline := time.Now().Add(time.Second)
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStopForQuitCancelsSupervisedAgentAndReapsProcessGroup(t *testing.T) {
	program := &mockProgram{}
	coord := NewCoordinator(program, "")
	releaseHalt(t, coord)
	runner := coord.TUIProcessRunner(unusedRunner{})
	workdir := t.TempDir()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_, _ = runner.RunAgent(&iexec.AgentProcessOptions{
			Context: context.Background(),
			Args: []string{"sh", "-c",
				`trap '' TERM; sh -c 'trap "" TERM; echo $$ > child.pid; while :; do sleep 1; done' & wait`},
			Workdir:     workdir,
			Supervision: iexec.AgentProcessSupervision{ProcessGroup: true, TerminationGrace: 50 * time.Millisecond},
		})
	}()
	childPID := readPID(t, filepath.Join(workdir, "child.pid"))
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	result := coord.StopForQuit(2 * time.Second)

	if result.Canceled != 1 || result.TimedOut {
		t.Fatalf("StopForQuit() = %+v, want one canceled agent without timeout", result)
	}
	if !processGone(childPID) {
		t.Fatalf("term-ignoring descendant %d survived quit cleanup", childPID)
	}
	select {
	case <-returned:
		t.Fatal("canceled RunAgent returned to the runner; quit must not let the step record a result")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestStopForQuitWithoutActiveAgentReturnsImmediately(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)

	start := time.Now()
	result := coord.StopForQuit(5 * time.Second)

	if result.Canceled != 0 || result.TimedOut {
		t.Fatalf("StopForQuit() = %+v, want nothing canceled", result)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("StopForQuit() took %s with no active agent", elapsed)
	}
}

func TestStopForQuitLeavesUnsupervisedAgentAlone(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	runner := coord.TUIProcessRunner(unusedRunner{})
	workdir := t.TempDir()

	done := make(chan error, 1)
	go func() {
		_, err := runner.RunAgent(&iexec.AgentProcessOptions{
			Context: context.Background(),
			Args:    []string{"sh", "-c", `echo $$ > agent.pid; sleep 0.3`},
			Workdir: workdir,
		})
		done <- err
	}()
	readPID(t, filepath.Join(workdir, "agent.pid"))

	if result := coord.StopForQuit(time.Second); result.Canceled != 0 {
		t.Fatalf("StopForQuit() = %+v, want unsupervised invocation untouched", result)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unsupervised RunAgent error = %v, want normal exit", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unsupervised RunAgent did not finish")
	}
}

func TestStopForQuitBlocksLaterProcessLaunches(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	runner := coord.TUIProcessRunner(unusedRunner{})
	workdir := t.TempDir()
	coord.StopForQuit(time.Second)

	launches := map[string]func(){
		"agent": func() {
			_, _ = runner.RunAgent(&iexec.AgentProcessOptions{
				Context: context.Background(), Args: []string{"sh", "-c", "touch agent.ran"}, Workdir: workdir,
				Supervision: iexec.AgentProcessSupervision{ProcessGroup: true},
			})
		},
		"shell":       func() { _, _ = runner.RunShell("touch shell.ran", false, workdir) },
		"step":        func() { coord.PrepareForStep(false) },
		"interactive": func() { _ = coord.BeforeInteractive() },
	}
	for name, launch := range launches {
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			launch()
		}()
		select {
		case <-returned:
			t.Fatalf("%s launch returned after quit; later steps must not start", name)
		case <-time.After(100 * time.Millisecond):
		}
	}
	for _, marker := range []string{"agent.ran", "shell.ran"} {
		if _, err := os.Stat(filepath.Join(workdir, marker)); err == nil {
			t.Fatalf("%s exists: a process launched after quit", marker)
		}
	}
}

func TestSupervisedAgentReportsActiveAgentCount(t *testing.T) {
	program := &mockProgram{}
	coord := NewCoordinator(program, "")
	runner := coord.TUIProcessRunner(unusedRunner{})

	if _, err := runner.RunAgent(&iexec.AgentProcessOptions{
		Context: context.Background(), Args: []string{"sh", "-c", "exit 0"},
		Supervision: iexec.AgentProcessSupervision{ProcessGroup: true},
	}); err != nil {
		t.Fatalf("RunAgent() error = %v", err)
	}

	var counts []int
	program.mu.Lock()
	for _, msg := range program.msgs {
		if active, ok := msg.(ActiveAgentsMsg); ok {
			counts = append(counts, active.Count)
		}
	}
	program.mu.Unlock()
	if len(counts) != 2 || counts[0] != 1 || counts[1] != 0 {
		t.Fatalf("ActiveAgentsMsg counts = %v, want [1 0]", counts)
	}
}

func TestEndAgentCleansUpGroupWhenQuitStartsAfterAgentExited(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	_, agent := coord.beginAgent(context.Background())

	// The agent exited on its own, but the user quit before it unregistered:
	// its context carries no quit cause, yet StopForQuit is waiting on it.
	coord.mu.Lock()
	coord.quitting = true
	coord.mu.Unlock()
	cleaned := make(chan struct{})
	go coord.endAgent(agent, func() bool { close(cleaned); return true })

	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("endAgent skipped process-group cleanup for an invocation StopForQuit waits on")
	}
	<-agent.done
}

func TestStopForQuitReportsSurvivingProcessGroup(t *testing.T) {
	coord := NewCoordinator(&mockProgram{}, "")
	releaseHalt(t, coord)
	ctx, agent := coord.beginAgent(context.Background())
	go func() {
		<-ctx.Done()
		coord.endAgent(agent, func() bool { return false })
	}()

	result := coord.StopForQuit(time.Second)

	if result.Canceled != 1 || !result.TimedOut {
		t.Fatalf("StopForQuit() = %+v, want the surviving group reported as possibly still running", result)
	}
}

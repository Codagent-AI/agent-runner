//go:build darwin || linux

package exec

import (
	"context"
	"errors"
	"os"
	stdexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestConfigureAgentCommandCreatesInvocationProcessGroup(t *testing.T) {
	command := stdexec.Command("sh", "-c", "exit 0")
	ConfigureAgentCommand(command, AgentProcessSupervision{ProcessGroup: true})

	if command.SysProcAttr == nil || !command.SysProcAttr.Setpgid {
		t.Fatalf("agent command SysProcAttr = %#v, want invocation process group", command.SysProcAttr)
	}
	if command.Cancel == nil {
		t.Fatal("agent command cancellation was not configured")
	}
}

func TestConfigureAgentCommandCancellationKillsTermIgnoringDescendant(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workdir := t.TempDir()
	command := stdexec.CommandContext(ctx, "sh", "-c", `trap '' TERM; sh -c 'trap "" TERM; echo $$ > child.pid; while :; do sleep 1; done' & wait`)
	command.Dir = workdir
	supervisor := ConfigureAgentCommand(command, AgentProcessSupervision{ProcessGroup: true, TerminationGrace: 50 * time.Millisecond})
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL) }()

	childPID := waitForChildPID(t, filepath.Join(workdir, "child.pid"))
	cancel()
	if err := command.Wait(); err == nil {
		t.Fatal("canceled command returned no error")
	}
	if err := supervisor.ReapCanceled(ctx); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("term-ignoring descendant %d survived process-group cancellation: %v", childPID, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForChildPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr != nil {
				t.Fatalf("parse child PID: %v", parseErr)
			}
			return pid
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for child PID")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReapCanceledAgentGroupReportsSurvivingGroup(t *testing.T) {
	original := signalProcess
	defer func() { signalProcess = original }()
	signalProcess = func(int, syscall.Signal) error { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	command := &stdexec.Cmd{Process: &os.Process{Pid: 4242}}
	supervisor := ConfigureAgentCommand(command, AgentProcessSupervision{ProcessGroup: true, TerminationGrace: 20 * time.Millisecond})

	err := supervisor.ReapCanceled(ctx)

	if !errors.Is(err, ErrAgentGroupSurvived) || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("error = %v, want surviving process group 4242", err)
	}
}

type survivingGroupRunner struct{ mockRunner }

func (*survivingGroupRunner) RunAgent(*AgentProcessOptions) (ProcessResult, error) {
	return ProcessResult{Started: true}, errors.Join(ErrRunInterrupted, ErrAgentGroupSurvived)
}

func TestInterruptedAgentLogsSurvivingGroup(t *testing.T) {
	log := &mockLogger{}

	outcome, _, _, crashed, _ := runHeadlessAgentProcess(&survivingGroupRunner{}, nil, &AgentProcessOptions{Context: context.Background()}, log)

	if outcome != OutcomeAborted || crashed {
		t.Fatalf("outcome = %s crashed = %t, want aborted", outcome, crashed)
	}
	if got := strings.Join(log.lines, "\n"); !strings.Contains(got, ErrAgentGroupSurvived.Error()) {
		t.Fatalf("log = %q, want the surviving group", got)
	}
}

type recordedSignal struct {
	signal syscall.Signal
	at     time.Time
}

// recordSignals replaces the signal seam. The group stays alive until
// groupGone reports otherwise; only non-probe signals are recorded.
func recordSignals(t *testing.T, groupGone func() bool) func() []recordedSignal {
	t.Helper()
	original := signalProcess
	t.Cleanup(func() { signalProcess = original })
	var mu sync.Mutex
	var sent []recordedSignal
	signalProcess = func(_ int, signal syscall.Signal) error {
		if signal != 0 {
			mu.Lock()
			sent = append(sent, recordedSignal{signal: signal, at: time.Now()})
			mu.Unlock()
		}
		if groupGone() {
			return syscall.ESRCH
		}
		return nil
	}
	return func() []recordedSignal {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedSignal(nil), sent...)
	}
}

func countSignals(sent []recordedSignal, signal syscall.Signal) int {
	n := 0
	for _, s := range sent {
		if s.signal == signal {
			n++
		}
	}
	return n
}

func TestReapCanceledDoesNotResendTermAfterCancellation(t *testing.T) {
	var terms atomic.Int32
	sent := recordSignals(t, func() bool { return terms.Load() > 0 })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	command := &stdexec.Cmd{Process: &os.Process{Pid: 4242}}
	supervisor := ConfigureAgentCommand(command, AgentProcessSupervision{ProcessGroup: true, TerminationGrace: time.Hour})

	if err := command.Cancel(); err != nil {
		t.Fatal(err)
	}
	terms.Add(1)
	if err := supervisor.ReapCanceled(ctx); err != nil {
		t.Fatal(err)
	}

	if got := countSignals(sent(), syscall.SIGTERM); got != 1 {
		t.Fatalf("SIGTERM sent %d times, want 1", got)
	}
}

func TestReapCanceledKeepsCancellationGraceDeadline(t *testing.T) {
	sent := recordSignals(t, func() bool { return false })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	command := &stdexec.Cmd{Process: &os.Process{Pid: 4242}}
	grace := 400 * time.Millisecond
	supervisor := ConfigureAgentCommand(command, AgentProcessSupervision{ProcessGroup: true, TerminationGrace: grace})

	canceledAt := time.Now()
	if err := command.Cancel(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(grace / 2)
	err := supervisor.ReapCanceled(ctx)
	reapedAt := time.Now()

	if !errors.Is(err, ErrAgentGroupSurvived) {
		t.Fatalf("error = %v, want surviving group", err)
	}
	signals := sent()
	if got := countSignals(signals, syscall.SIGTERM); got != 1 {
		t.Fatalf("SIGTERM sent %d times, want 1", got)
	}
	for _, s := range signals {
		if s.signal == syscall.SIGKILL && s.at.Before(canceledAt.Add(grace)) {
			t.Fatalf("SIGKILL sent %s after cancellation, before the %s grace period", s.at.Sub(canceledAt), grace)
		}
	}
	// Reaping waits out the original deadline, not a fresh grace period,
	// before the bounded post-SIGKILL wait.
	if limit := canceledAt.Add(grace + time.Second + grace/4); reapedAt.After(limit) {
		t.Fatalf("reap took %s, want the original grace deadline to be kept", reapedAt.Sub(canceledAt))
	}
}

// RunAgent calls Cancel after ErrWaitDelay while the context is still live:
// the agent exited, but a descendant kept an output pipe open.
func TestReapCanceledForcesGroupCanceledWithLiveContext(t *testing.T) {
	sent := recordSignals(t, func() bool { return false })
	command := &stdexec.Cmd{Process: &os.Process{Pid: 4242}}
	supervisor := ConfigureAgentCommand(command, AgentProcessSupervision{ProcessGroup: true, TerminationGrace: 20 * time.Millisecond})

	if err := command.Cancel(); err != nil {
		t.Fatal(err)
	}
	err := supervisor.ReapCanceled(context.Background())

	if !errors.Is(err, ErrAgentGroupSurvived) {
		t.Fatalf("error = %v, want surviving group", err)
	}
	if got := countSignals(sent(), syscall.SIGKILL); got != 1 {
		t.Fatalf("SIGKILL sent %d times, want 1", got)
	}
}

func TestReapCanceledLeavesCompletedGroupWithoutTermination(t *testing.T) {
	sent := recordSignals(t, func() bool { return false })
	command := &stdexec.Cmd{Process: &os.Process{Pid: 4242}}
	supervisor := ConfigureAgentCommand(command, AgentProcessSupervision{ProcessGroup: true})

	if err := supervisor.ReapCanceled(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sent(); len(got) != 0 {
		t.Fatalf("signals sent = %v, want none", got)
	}
}

func TestCancelLeavesSIGKILLToReaping(t *testing.T) {
	sent := recordSignals(t, func() bool { return false })
	command := &stdexec.Cmd{Process: &os.Process{Pid: 4242}}
	grace := 20 * time.Millisecond
	ConfigureAgentCommand(command, AgentProcessSupervision{ProcessGroup: true, TerminationGrace: grace})

	if err := command.Cancel(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * grace)

	// Only reaping may escalate: it alone knows whether the group is gone, and
	// a process-group ID may be reused once it is.
	if got := countSignals(sent(), syscall.SIGKILL); got != 0 {
		t.Fatalf("cancellation sent SIGKILL %d times, want 0", got)
	}
}

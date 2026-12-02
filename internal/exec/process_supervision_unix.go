//go:build darwin || linux

package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	stdexec "os/exec"
	"sync"
	"syscall"
	"time"
)

// AgentGroupSupervisor owns the termination of one invocation's process group,
// so cancellation and reaping share a single SIGTERM and grace deadline.
type AgentGroupSupervisor struct {
	command *stdexec.Cmd
	grace   time.Duration

	mu           sync.Mutex
	termDeadline time.Time   // zero until the group has been sent SIGTERM
	killTimer    *time.Timer // escalates a cancellation that is never reaped
}

// ConfigureAgentCommand gives one invocation its own process group and makes
// context cancellation signal that group instead of only the direct child. The
// returned supervisor is nil when process-group supervision is off.
func ConfigureAgentCommand(command *stdexec.Cmd, supervision AgentProcessSupervision) *AgentGroupSupervisor {
	if command == nil || !supervision.ProcessGroup {
		return nil
	}
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setpgid = true
	supervisor := &AgentGroupSupervisor{command: command, grace: terminationGrace(supervision)}
	command.WaitDelay = supervisor.grace
	command.Cancel = supervisor.cancel
	return supervisor
}

func (s *AgentGroupSupervisor) cancel() error {
	if s.command.Process == nil {
		return os.ErrProcessDone
	}
	processGroupID := s.command.Process.Pid
	err := signalProcess(-processGroupID, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if err == nil {
		s.mu.Lock()
		s.termDeadline = time.Now().Add(s.grace)
		s.killTimer = time.AfterFunc(s.grace, func() {
			_ = signalProcess(-processGroupID, syscall.SIGKILL)
		})
		s.mu.Unlock()
	}
	return err
}

// signalProcess is a test seam: a group that survives SIGKILL cannot be staged.
var signalProcess = syscall.Kill

// ReapCanceled blocks until a canceled invocation's process group is gone. The
// direct child can exit while descendants are still running, so it terminates
// the group unless cancellation already did, waits out the grace period that
// SIGTERM started, and then forces it. A group that outlives the bounded wait
// after SIGKILL is reported. It takes over escalation from cancellation, whose
// delayed SIGKILL could otherwise hit a reused process-group ID after the group
// is gone. Call it after the command has been waited on; it does nothing
// without a cancellation.
func (s *AgentGroupSupervisor) ReapCanceled(ctx context.Context) error {
	if s == nil || ctx.Err() == nil || s.command.Process == nil {
		return nil
	}
	processGroupID := s.command.Process.Pid
	s.mu.Lock()
	termDeadline := s.termDeadline
	if s.killTimer != nil {
		s.killTimer.Stop()
	}
	s.mu.Unlock()
	if termDeadline.IsZero() {
		if errors.Is(signalProcess(-processGroupID, syscall.SIGTERM), syscall.ESRCH) {
			return nil
		}
		termDeadline = time.Now().Add(s.grace)
	}
	if processGroupGoneBy(processGroupID, termDeadline) {
		return nil
	}
	if errors.Is(signalProcess(-processGroupID, syscall.SIGKILL), syscall.ESRCH) {
		return nil
	}
	if processGroupGoneBy(processGroupID, time.Now().Add(time.Second)) {
		return nil
	}
	return fmt.Errorf("%w: process group %d", ErrAgentGroupSurvived, processGroupID)
}

func processGroupGoneBy(processGroupID int, deadline time.Time) bool {
	for {
		if errors.Is(signalProcess(-processGroupID, 0), syscall.ESRCH) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func terminationGrace(supervision AgentProcessSupervision) time.Duration {
	if supervision.TerminationGrace > 0 {
		return supervision.TerminationGrace
	}
	return 3 * time.Second
}

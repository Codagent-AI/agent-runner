//go:build darwin || linux

package exec

import (
	"context"
	"errors"
	"os"
	stdexec "os/exec"
	"syscall"
	"time"
)

// ConfigureAgentCommand gives one invocation its own process group and makes
// context cancellation signal that group instead of only the direct child.
func ConfigureAgentCommand(command *stdexec.Cmd, supervision AgentProcessSupervision) {
	if command == nil || !supervision.ProcessGroup {
		return
	}
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Setpgid = true
	grace := terminationGrace(supervision)
	command.WaitDelay = grace
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		processGroupID := command.Process.Pid
		err := syscall.Kill(-processGroupID, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if err == nil {
			time.AfterFunc(grace, func() {
				_ = syscall.Kill(-processGroupID, syscall.SIGKILL)
			})
		}
		return err
	}
}

// ReapCanceledAgentGroup blocks until a canceled invocation's process group is
// gone. The direct child can exit while descendants are still running, so it
// terminates the group, waits out the grace period, and then forces it. Call it
// after the command has been waited on; it does nothing without a cancellation.
func ReapCanceledAgentGroup(ctx context.Context, command *stdexec.Cmd, supervision AgentProcessSupervision) {
	if ctx.Err() == nil || command == nil || command.Process == nil || !supervision.ProcessGroup {
		return
	}
	processGroupID := command.Process.Pid
	if processGroupExitsAfter(processGroupID, syscall.SIGTERM, terminationGrace(supervision)) {
		return
	}
	processGroupExitsAfter(processGroupID, syscall.SIGKILL, time.Second)
}

func processGroupExitsAfter(processGroupID int, signal syscall.Signal, wait time.Duration) bool {
	if errors.Is(syscall.Kill(-processGroupID, signal), syscall.ESRCH) {
		return true
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		if errors.Is(syscall.Kill(-processGroupID, 0), syscall.ESRCH) {
			return true
		}
	}
	return false
}

func terminationGrace(supervision AgentProcessSupervision) time.Duration {
	if supervision.TerminationGrace > 0 {
		return supervision.TerminationGrace
	}
	return 3 * time.Second
}

//go:build darwin || linux

package exec

import (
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
	grace := effectiveTerminationGrace(supervision.TerminationGrace)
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

// effectiveTerminationGrace applies the default termination grace.
func effectiveTerminationGrace(grace time.Duration) time.Duration {
	if grace <= 0 {
		return 3 * time.Second
	}
	return grace
}

// KillAgentProcessGroup makes sure no member of a started supervised
// command's process group survives. It first gives the group up to grace
// (the supervision's termination grace; zero means the default) to exit on
// its own, so descendants still running a SIGTERM handler are not cut short,
// then sends SIGKILL and waits, up to reapWait, until no member remains. It
// reports whether the group is gone. It is a no-op (reporting true) for
// commands that were not configured with a process group.
func KillAgentProcessGroup(command *stdexec.Cmd, grace, reapWait time.Duration) bool {
	if command == nil || command.Process == nil || command.SysProcAttr == nil || !command.SysProcAttr.Setpgid {
		return true
	}
	processGroupID := command.Process.Pid
	if waitForProcessGroupExit(processGroupID, effectiveTerminationGrace(grace)) {
		return true
	}
	deadline := time.Now().Add(reapWait)
	for {
		if errors.Is(syscall.Kill(-processGroupID, syscall.SIGKILL), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForProcessGroupExit polls, up to wait, until no member of the process
// group remains. It reports whether the group is gone.
func waitForProcessGroupExit(processGroupID int, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if errors.Is(syscall.Kill(-processGroupID, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

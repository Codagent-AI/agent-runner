//go:build !darwin && !linux

package exec

import (
	stdexec "os/exec"
	"time"
)

// ConfigureAgentCommand is a no-op on platforms without Unix process groups.
func ConfigureAgentCommand(_ *stdexec.Cmd, _ AgentProcessSupervision) {}

// KillAgentProcessGroup is a no-op on platforms without Unix process groups.
func KillAgentProcessGroup(_ *stdexec.Cmd, _, _ time.Duration) bool { return true }

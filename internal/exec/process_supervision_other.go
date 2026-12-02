//go:build !darwin && !linux

package exec

import (
	"context"
	stdexec "os/exec"
)

// ConfigureAgentCommand is a no-op on platforms without Unix process groups.
func ConfigureAgentCommand(_ *stdexec.Cmd, _ AgentProcessSupervision) {}

// ReapCanceledAgentGroup is a no-op on platforms without Unix process groups.
func ReapCanceledAgentGroup(_ context.Context, _ *stdexec.Cmd, _ AgentProcessSupervision) error {
	return nil
}

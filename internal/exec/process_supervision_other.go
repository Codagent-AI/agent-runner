//go:build !darwin && !linux

package exec

import (
	"context"
	stdexec "os/exec"
)

// AgentGroupSupervisor is empty on platforms without Unix process groups.
type AgentGroupSupervisor struct{}

// ConfigureAgentCommand is a no-op on platforms without Unix process groups.
func ConfigureAgentCommand(_ *stdexec.Cmd, _ AgentProcessSupervision) *AgentGroupSupervisor {
	return nil
}

// ReapCanceled is a no-op on platforms without Unix process groups.
func (*AgentGroupSupervisor) ReapCanceled(_ context.Context) error {
	return nil
}

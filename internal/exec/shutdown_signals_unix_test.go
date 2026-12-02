//go:build darwin || linux

package exec

import (
	"fmt"
	"os"
	stdexec "os/exec"
	"syscall"
	"testing"
	"time"
)

const shutdownSignalChildEnv = "AGENT_RUNNER_SHUTDOWN_SIGNAL_CHILD"

func TestShutdownSignalContextKeepsInheritedHangupIgnore(t *testing.T) {
	if os.Getenv(shutdownSignalChildEnv) == "1" {
		os.Exit(runShutdownSignalChild())
	}
	command := stdexec.Command("nohup", os.Args[0], "-test.run=^TestShutdownSignalContextKeepsInheritedHangupIgnore$")
	command.Env = append(os.Environ(), shutdownSignalChildEnv+"=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("child under nohup failed: %v\n%s", err, output)
	}
}

// runShutdownSignalChild runs with SIGHUP ignored: hangup must not cancel the
// context, while SIGTERM still must.
func runShutdownSignalChild() int {
	ctx, stop := ShutdownSignalContext()
	defer stop()
	_ = syscall.Kill(os.Getpid(), syscall.SIGHUP)
	select {
	case <-ctx.Done():
		fmt.Println("SIGHUP canceled the shutdown context despite being ignored")
		return 1
	case <-time.After(200 * time.Millisecond):
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {
	case <-ctx.Done():
		return 0
	case <-time.After(2 * time.Second):
		fmt.Println("SIGTERM did not cancel the shutdown context")
		return 1
	}
}

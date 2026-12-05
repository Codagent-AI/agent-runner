package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/codagent/agent-runner/internal/runlock"
)

// handleCloseCommand marks a run closed so that --resume refuses it.
func handleCloseCommand(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: agent-runner close <run-id>")
		return 1
	}
	path, err := resolveResumeStatePath(args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-runner: %v\n", err)
		return 1
	}
	if err := runlock.Close(filepath.Dir(path)); err != nil {
		if errors.Is(err, runlock.ErrRunActive) {
			fmt.Fprintf(os.Stderr, "agent-runner: cannot close run %s: %v\n", args[0], err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "agent-runner: close run %s: %v\n", args[0], err)
		return 1
	}
	if _, err := fmt.Fprintf(os.Stdout, "run %s closed\n", args[0]); err != nil {
		return 1
	}
	return 0
}

package runlock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/codagent/agent-runner/internal/stateio"
)

// ClosedMarkerName is the file in a run directory whose presence marks the run
// as closed: it must never be resumed. Its contents are informational only.
// A tool that cannot run `agent-runner close` may create it directly, ideally
// while holding the run's lock.
const ClosedMarkerName = "closed"

// ErrRunActive is returned by Close when a live runner holds the run lock.
var ErrRunActive = errors.New("run is active")

var syncRunDirectory = stateio.SyncDirectory

// IsClosed reports whether sessionDir carries the closed marker.
func IsClosed(sessionDir string) (bool, error) {
	_, err := os.Lstat(filepath.Join(sessionDir, ClosedMarkerName))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("check closed marker: %w", err)
	}
}

// Close takes the run lock and writes the closed marker into sessionDir. It
// refuses with ErrRunActive when a live runner holds the lock, leaving the
// run unchanged. Closing an already closed run succeeds.
func Close(sessionDir string) error {
	activePID, err := Acquire(sessionDir)
	if errors.Is(err, fs.ErrNotExist) {
		if _, statErr := os.Stat(sessionDir); statErr == nil {
			// Acquire gave up while another process held the lock without a PID.
			return errors.New("run lock is busy; retry once the other holder releases it")
		}
	}
	if err != nil {
		return fmt.Errorf("acquire run lock: %w", err)
	}
	if activePID > 0 {
		return fmt.Errorf("%w (PID %d)", ErrRunActive, activePID)
	}
	defer Delete(sessionDir)

	tmp, err := os.CreateTemp(sessionDir, ClosedMarkerName+"-*.tmp")
	if err != nil {
		return fmt.Errorf("write closed marker: %w", err)
	}
	tmpPath := tmp.Name()
	_, writeErr := fmt.Fprintf(tmp, "closed_at: %s\n", time.Now().UTC().Format(time.RFC3339))
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write closed marker: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(sessionDir, ClosedMarkerName)); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write closed marker: %w", err)
	}
	// Without this, a crash can lose the renamed marker after Close reported
	// success, and a later resume would execute the run.
	if err := syncRunDirectory(sessionDir); err != nil {
		return fmt.Errorf("sync closed marker: %w", err)
	}
	return nil
}

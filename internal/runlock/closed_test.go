package runlock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCloseWritesMarkerAndReleasesLock(t *testing.T) {
	dir := t.TempDir()
	if closed, err := IsClosed(dir); err != nil || closed {
		t.Fatalf("fresh run: closed=%v err=%v", closed, err)
	}
	if err := Close(dir); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if closed, err := IsClosed(dir); err != nil || !closed {
		t.Fatalf("after Close: closed=%v err=%v", closed, err)
	}
	if status := Check(dir); status != LockNone {
		t.Fatalf("Close left the run lock behind: status=%v", status)
	}
	// Closing twice is harmless.
	if err := Close(dir); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestCloseRefusesActiveRun(t *testing.T) {
	dir := t.TempDir()
	if pid, err := Acquire(dir); err != nil || pid != 0 {
		t.Fatalf("Acquire: pid=%d err=%v", pid, err)
	}
	defer Delete(dir)

	err := Close(dir)
	if !errors.Is(err, ErrRunActive) {
		t.Fatalf("Close() error = %v, want ErrRunActive", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ClosedMarkerName)); !os.IsNotExist(statErr) {
		t.Fatalf("Close wrote the marker on an active run: %v", statErr)
	}
}

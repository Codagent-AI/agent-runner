//go:build !windows

package stateio

import "os"

// SyncDirectory makes a file just created or renamed in path durable by
// syncing the directory that holds its entry.
func SyncDirectory(path string) error {
	directory, err := os.Open(path) // #nosec G304 -- callers pass a directory they created or own.
	if err != nil {
		return err
	}
	defer func() { _ = directory.Close() }()
	return directory.Sync()
}

//go:build !windows

package commands

import "os"

// removeOwnBinary deletes the posthook binary this process is running from.
// Here a running program's file can be deleted; it is gone at once.
func removeOwnBinary(path string) (afterExit bool, err error) {
	return false, os.Remove(path)
}

// sweepOldBinaries has nothing to do here: an update writes the new binary
// over the old one, and nothing is moved aside.
func sweepOldBinaries(string) {}

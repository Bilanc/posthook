//go:build windows

package commands

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockOffset is where the lock sits: one byte at 1 GiB, far past the pid the
// worker writes at the start of its lock file. Windows locks are mandatory,
// so a lock over the pid would stop `posthook uninstall` from reading it.
// SQLite keeps its own Windows locks out of the data for the same reason.
const lockOffset = 1 << 30

// tryLockFile takes an exclusive lock on f without waiting, failing when
// another process holds it. The lock goes when it is released or f closes.
func tryLockFile(f *os.File) error {
	ol := windows.Overlapped{Offset: lockOffset}
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
}

// unlockFile releases a lock tryLockFile took.
func unlockFile(f *os.File) error {
	ol := windows.Overlapped{Offset: lockOffset}
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}

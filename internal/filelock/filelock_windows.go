//go:build windows

package filelock

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockOffset is where the lock sits: one byte at 1 GiB, far past the pid the
// process writes at the start of its lock file. Windows locks are mandatory,
// so a lock over the pid would stop `posthook uninstall` from reading it.
// SQLite keeps its own Windows locks out of the data for the same reason.
const lockOffset = 1 << 30

// TryLock takes an exclusive lock on f without waiting, failing when
// another process holds it. The lock goes when it is released or f closes.
func TryLock(f *os.File) error {
	ol := windows.Overlapped{Offset: lockOffset}
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
}

// Unlock releases a lock TryLock took.
func Unlock(f *os.File) error {
	ol := windows.Overlapped{Offset: lockOffset}
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}

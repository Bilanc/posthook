//go:build !windows

package filelock

import (
	"os"
	"syscall"
)

// TryLock takes an exclusive lock on f without waiting, failing when
// another process holds it. The lock goes when it is released or f closes.
func TryLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// Unlock releases a lock TryLock took.
func Unlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

//go:build !windows

package commands

import (
	"os"
	"syscall"
)

// tryLockFile takes an exclusive lock on f without waiting, failing when
// another process holds it. The lock goes when it is released or f closes.
func tryLockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// unlockFile releases a lock tryLockFile took.
func unlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

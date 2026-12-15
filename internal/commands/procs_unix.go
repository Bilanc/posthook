//go:build !windows

package commands

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// processAlive reports whether pid still exists. A pid we are not allowed
// to signal belongs to someone else's live process, so it counts as alive.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// signalAndWait sends sig to every pid and waits up to wait for them to go
// away. Returns the pids still alive at the deadline.
func signalAndWait(pids []int, sig syscall.Signal, wait time.Duration) []int {
	for _, pid := range pids {
		_ = syscall.Kill(pid, sig)
	}
	return waitForExit(pids, wait)
}

// terminateAndWait stops posthook's own background processes: SIGTERM, a
// grace period for a clean exit, then SIGKILL for anything still running.
// Returns the pids that survived even that (normally none). The caller must
// not be the pids' parent, or they linger as zombies until reaped.
func terminateAndWait(pids []int, grace time.Duration) []int {
	alive := signalAndWait(pids, syscall.SIGTERM, grace)
	if len(alive) > 0 {
		alive = signalAndWait(alive, syscall.SIGKILL, time.Second)
	}
	return alive
}

// pgrepPIDs returns the pids of this user's processes whose full command
// line matches pattern, excluding the current process. Empty when pgrep is
// unavailable or nothing matches.
func pgrepPIDs(pattern string) []int {
	out, err := exec.Command("pgrep", "-u", strconv.Itoa(os.Getuid()), "-f", pattern).Output()
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || pid <= 0 || pid == os.Getpid() {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// processElapsed is how long pid has been running according to ps, or
// ok=false when the process is gone. ps reports it on macOS and Linux.
func processElapsed(pid int) (time.Duration, bool) {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "etime=").Output()
	if err != nil {
		return 0, false
	}
	return parseElapsed(strings.TrimSpace(string(out)))
}

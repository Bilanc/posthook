//go:build windows

package commands

import (
	"errors"
	"os"
	gosync "sync"
	"time"

	"golang.org/x/sys/windows"

	"github.com/bilanc/posthook/internal/logx"
)

// openProcess opens pid for the two things posthook asks of another process
// on Windows: whether it has exited, and when it started.
func openProcess(pid int) (windows.Handle, error) {
	if pid <= 0 {
		return 0, windows.ERROR_INVALID_PARAMETER
	}
	return windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
}

// exited reports whether the process behind h has finished. Its exit code is
// no use for this: a process may exit with 259, the code that means "still
// running".
func exited(h windows.Handle) bool {
	event, _ := windows.WaitForSingleObject(h, 0)
	return event == windows.WAIT_OBJECT_0
}

// processAlive reports whether pid still exists. A process we are not
// allowed to open belongs to someone else and counts as alive.
func processAlive(pid int) bool {
	h, err := openProcess(pid)
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)
	return !exited(h)
}

// terminateAndWait stops posthook's own background processes. A detached
// process on Windows has no console, so there is nothing like SIGTERM to
// ask it to exit cleanly: each pid is terminated at once and grace goes
// unused. Returns the pids still alive a second later (normally none).
func terminateAndWait(pids []int, _ time.Duration) []int {
	for _, pid := range pids {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
			_ = p.Release()
		}
	}
	return waitForExit(pids, time.Second)
}

var warnNoProcessSearch gosync.Once

// pgrepPIDs cannot find processes by command line on Windows: there is no
// pgrep, and reading another process's command line takes more than this
// port does yet. It finds nothing and says so once per run. Nothing on
// Windows depends on it: the worker and the sync loop each hold a lock file
// with their process id in it (workerPIDs, syncLoopPIDs), so this is only
// reached for a worker that recorded no id, which no Windows build starts.
func pgrepPIDs(string) []int {
	warnNoProcessSearch.Do(func() {
		logx.Warn("on Windows posthook cannot find its own processes by command line; " +
			"a posthook process that recorded no process id has to be ended by hand")
	})
	return nil
}

// processElapsed is how long pid has been running, from its creation time,
// or ok=false when the process is gone.
func processElapsed(pid int) (time.Duration, bool) {
	h, err := openProcess(pid)
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(h)
	if exited(h) {
		return 0, false
	}
	var created, exitedAt, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exitedAt, &kernel, &user); err != nil {
		return 0, false
	}
	return time.Since(time.Unix(0, created.Nanoseconds())), true
}

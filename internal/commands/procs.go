package commands

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/bilanc/posthook/internal/service"
)

// stopGrace is how long a posthook background process (worker, dashboard
// server, sync loop) gets to exit after SIGTERM before it is killed.
const stopGrace = 5 * time.Second

// waitForExit waits up to wait for every pid to go away. Returns the pids
// still alive at the deadline.
func waitForExit(pids []int, wait time.Duration) []int {
	deadline := time.Now().Add(wait)
	for {
		var alive []int
		for _, pid := range pids {
			if processAlive(pid) {
				alive = append(alive, pid)
			}
		}
		if len(alive) == 0 || time.Now().After(deadline) {
			return alive
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// ownProcessPattern builds a pgrep -f pattern for one of posthook's own
// background processes running subcommand: this executable by path (how
// launchd / systemd and spawnWorker start it) or a bare `posthook` from PATH
// (how a person starts one by hand), followed by the subcommand and any
// further flags (`worker --managed`). Processes of another install — a dev
// build running from a scratch HOME, say — are not ours to stop.
func ownProcessPattern(subcommand string) string {
	alts := []string{"posthook"}
	if exe, err := os.Executable(); err == nil {
		alts = append(alts, regexp.QuoteMeta(exe))
		if real, err := filepath.EvalSymlinks(exe); err == nil && real != exe {
			alts = append(alts, regexp.QuoteMeta(real))
		}
	}
	return "^(" + strings.Join(alts, "|") + ") " + regexp.QuoteMeta(subcommand) + "( .*)?$"
}

// pidFileTolerance absorbs the one-second resolution of ps's elapsed time
// plus the moment between a process starting and its pid being written down.
const pidFileTolerance = 5 * time.Second

// processStartedBefore reports whether pid was already running at t. A pid
// read from a file is only as good as the process that wrote it: once that
// process is gone the OS may hand the pid to something else, and that
// something necessarily started after the file was written. Start time is
// derived from how long the process has been running (processElapsed).
func processStartedBefore(pid int, t time.Time) bool {
	elapsed, ok := processElapsed(pid)
	if !ok {
		return false
	}
	started := time.Now().Add(-elapsed)
	return !started.After(t.Add(pidFileTolerance))
}

// parseElapsed parses ps's etime column: [[dd-]hh:]mm:ss.
func parseElapsed(s string) (time.Duration, bool) {
	var days int64
	if i := strings.IndexByte(s, '-'); i >= 0 {
		d, err := strconv.ParseInt(s[:i], 10, 64)
		if err != nil {
			return 0, false
		}
		days, s = d, s[i+1:]
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	var secs int64
	for _, part := range parts {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return 0, false
		}
		secs = secs*60 + n
	}
	return time.Duration(days*86400+secs) * time.Second, true
}

// syncLoopPIDs finds this install's resident sync daemon (`posthook sync
// --loop`), whether launched by launchd / systemd or by hand. On Windows a
// loop cannot be found by its command line; there it holds a lock that names
// it (service.LoopPIDs), also when someone started it by hand.
func syncLoopPIDs() []int {
	if pids := service.LoopPIDs(); len(pids) > 0 || runtime.GOOS == "windows" {
		return pids
	}
	return pgrepPIDs(ownProcessPattern("sync --loop"))
}

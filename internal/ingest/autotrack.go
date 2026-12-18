package ingest

import (
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bilanc/posthook/internal/installers"
	"github.com/bilanc/posthook/internal/logx"
)

// trackedRepos are the repositories this process has already looked at, so
// that a repository costs its two git commands once per worker and not once
// per event. A worker lives for minutes, so a hook that went missing (a
// fresh clone in the same folder) is put back by the next one.
var trackedRepos struct {
	sync.Mutex
	seen map[string]bool
}

// trackingStopped is set by a process that is taking posthook off the
// machine.
var trackingStopped atomic.Bool

// StopTracking keeps this process from putting the hook into any repository
// from here on. `posthook uninstall` calls it before it ingests the events
// still queued: an event from a repository posthook had not seen yet would
// otherwise get that repository a hook while the hooks are being removed,
// and after the list of repositories to sweep was made.
func StopTracking() { trackingStopped.Store(true) }

// trackRepository gives the repository an agent event came from posthook's
// post-commit hook, where posthook tracks repositories by itself
// (installers.AutoTrackEnabled: Windows, which has no git shadow). It is how
// a repository cloned before posthook was installed comes to have its
// commits recorded without anyone running `posthook track` in it.
//
// Nothing more leaves the machine for it: the repository is one posthook
// already records agent events for, and its commits are the ones the
// catch-up at the end of a turn records anyway. The hook only records them
// when they are made, pushed straight away or not.
func trackRepository(repoRoot string) {
	if repoRoot == "" || trackingStopped.Load() || !installers.AutoTrackEnabled() {
		return
	}
	trackedRepos.Lock()
	if trackedRepos.seen == nil {
		trackedRepos.seen = map[string]bool{}
	}
	seen := trackedRepos.seen[repoRoot]
	trackedRepos.seen[repoRoot] = true
	trackedRepos.Unlock()
	if seen {
		return
	}

	bin := installers.DetectBinaryPath()
	if bin == "" || isGoTestBinary(bin) {
		return
	}
	state, err := installers.TrackRepo(repoRoot, bin)
	switch {
	case err != nil:
		logx.Warnf("could not put the post-commit hook into %s: %v", repoRoot, err)
	case state == installers.TrackInstalled:
		logx.Infof("now tracking commits in %s (post-commit hook installed)", repoRoot)
	case !state.Tracked():
		logx.Debugf("not tracking commits in %s: %s", repoRoot, state.Reason())
	}
}

// isGoTestBinary reports whether path is a Go test binary (pkg.test, or
// pkg.test.exe). A hook must never name one: the hook runs it with posthook's
// arguments, which a test binary does not read, so every commit would run
// that package's tests again. Tests name a binary with POSTHOOK_BIN.
func isGoTestBinary(path string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe")
	return strings.HasSuffix(base, ".test")
}

package ingest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bilanc/posthook/internal/paths"
)

// An agent event from a repository that was cloned before posthook was
// installed is what gets that repository its post-commit hook, where posthook
// tracks repositories by itself (Windows by default; switched on here).

const trackTestBin = "/opt/posthook/bin/posthook"

func promptFrom(t *testing.T, repo, session string) {
	t.Helper()
	deliverAt(t, "claude-code", repo, map[string]any{
		"hook_event_name": "UserPromptSubmit", "session_id": session, "cwd": repo, "prompt": "hello",
	}, time.Now())
}

func repoWithNoHook(t *testing.T) (repo, hook string) {
	t.Helper()
	home := isolateIngest(t)
	repo = filepath.Join(home, "existing-clone")
	initRepo(t, repo)
	hook = filepath.Join(repo, ".git", "hooks", "post-commit")
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Fatalf("the repository has a post-commit hook before the test starts: %v", err)
	}
	return repo, hook
}

func TestAnAgentEventTracksTheRepositoryItCameFrom(t *testing.T) {
	repo, hook := repoWithNoHook(t)
	t.Setenv("POSTHOOK_AUTO_TRACK", "1")
	t.Setenv("POSTHOOK_BIN", trackTestBin)

	promptFrom(t, repo, "track-1")

	data, err := os.ReadFile(hook)
	if err != nil {
		t.Fatalf("no post-commit hook after an agent event from the repository: %v", err)
	}
	if !paths.MentionsIngestCommand(string(data)) || !strings.Contains(string(data), trackTestBin) {
		t.Fatalf("not posthook's hook:\n%s", data)
	}

	// The repository is looked at once per process: a hook someone takes
	// out is not written back on every event that follows.
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	promptFrom(t, repo, "track-1")
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Errorf("the hook was written again by the next event in the same process: %v", err)
	}
}

// `posthook uninstall` ingests what is still queued while it takes posthook
// out. That must not put a hook into a repository.
func TestNothingIsTrackedOnceTrackingIsStopped(t *testing.T) {
	repo, hook := repoWithNoHook(t)
	t.Setenv("POSTHOOK_AUTO_TRACK", "1")
	t.Setenv("POSTHOOK_BIN", trackTestBin)
	StopTracking()
	t.Cleanup(func() { trackingStopped.Store(false) })

	promptFrom(t, repo, "track-stopped")
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Errorf("a hook was written after tracking was stopped: %v", err)
	}
}

func TestAnAgentEventTracksNothingWhereTrackingIsOff(t *testing.T) {
	repo, hook := repoWithNoHook(t)
	t.Setenv("POSTHOOK_AUTO_TRACK", "0")
	t.Setenv("POSTHOOK_BIN", trackTestBin)

	promptFrom(t, repo, "track-off")
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Errorf("a hook was written with tracking switched off: %v", err)
	}
}

// With no binary named, the binary is the running program, and in a test
// that is the test binary. A hook naming it would run this package's tests
// on every commit.
func TestAHookNeverNamesATestBinary(t *testing.T) {
	repo, hook := repoWithNoHook(t)
	t.Setenv("POSTHOOK_AUTO_TRACK", "1")
	t.Setenv("POSTHOOK_BIN", "")

	promptFrom(t, repo, "track-test-binary")
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Errorf("a hook naming the test binary was written: %v", err)
	}

	for path, want := range map[string]bool{
		"/tmp/go-build1/b001/ingest.test":                           true,
		`C:\Temp\go-build1\b001\ingest.test.exe`:                    true,
		`C:\Temp\go-build1\b001\INGEST.TEST.EXE`:                    true,
		"/usr/local/bin/posthook":                                   false,
		`C:\Users\dev\AppData\Local\Programs\posthook\posthook.exe`: false,
	} {
		// filepath.Base only splits on this system's separator; the
		// Windows-shaped paths are checked for their suffix alone.
		if got := isGoTestBinary(path); got != want {
			t.Errorf("isGoTestBinary(%q) = %v, want %v", path, got, want)
		}
	}
}

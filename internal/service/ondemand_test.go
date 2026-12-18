package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/testenv"
)

// The service starts `<this binary> sync --loop`. In these tests this binary
// is the test binary, so TestMain stands in for the loop: it takes the lock
// the real one takes and stays up until it is ended.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "sync" && os.Args[2] == "--loop" {
		os.Exit(actAsSyncLoop())
	}
	os.Exit(testenv.Run(m.Run))
}

func actAsSyncLoop() int {
	release, err := HoldLoop()
	if errors.Is(err, ErrLoopRunning) {
		return 0
	}
	if err != nil {
		return 1
	}
	defer release()
	// Long enough for any test, and not for ever: a loop a failed test left
	// behind ends by itself.
	time.Sleep(2 * time.Minute)
	return 0
}

// onDemandHome gives a test a home of its own with the Windows mechanism
// switched on, whatever system the test runs on, and stops whatever loop the
// test leaves running.
func onDemandHome(t *testing.T) {
	t.Helper()
	testenv.SetHome(t, t.TempDir())
	t.Setenv(onDemandEnv, "on-demand")
	t.Cleanup(func() {
		if err := uninstallOnDemand(); err != nil {
			t.Errorf("stopping the loop after the test: %v", err)
		}
	})
}

// waitForLoop waits for a sync loop to hold the lock and returns its pid.
func waitForLoop(t *testing.T) int {
	t.Helper()
	deadline := time.Now().Add(loopStartWait)
	for {
		if pid, running := loopHolder(); running && pid > 0 {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no sync loop holds %s after %s", loopLockPath(), loopStartWait)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestInstallStartsTheLoopAndASecondInstallReplacesIt(t *testing.T) {
	onDemandHome(t)

	if Installed() {
		t.Fatal("the service counts as installed before anything was installed")
	}
	if got := Status(); got != "not installed" {
		t.Errorf("status before the install: %q", got)
	}
	if err := Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !Installed() {
		t.Error("after Install the service does not count as installed")
	}
	first := waitForLoop(t)
	if got := Status(); !strings.HasPrefix(got, "installed and running (pid ") {
		t.Errorf("status with the loop running: %q", got)
	}
	if got := LoopPIDs(); len(got) != 1 || got[0] != first {
		t.Errorf("LoopPIDs() = %v, want the loop's pid %d", got, first)
	}
	// The marker names the binary to run, so that a hook started from an
	// older binary starts the installed one.
	exe, _ := os.Executable()
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if got, ok := installedBinary(); !ok || got != exe {
		t.Errorf("installedBinary() = %q, %v, want %q", got, ok, exe)
	}

	// An update installs again: the loop that is running is from the old
	// binary and has to make way for one from the new.
	if err := Restart(); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	second := waitForLoop(t)
	if second == first {
		t.Errorf("after a second install the same loop (pid %d) is still the one running", first)
	}
}

func TestEnsureStartsALoopThatIsNotRunning(t *testing.T) {
	onDemandHome(t)

	// Not installed: a hook must not start a loop nobody asked for.
	Ensure()
	time.Sleep(300 * time.Millisecond)
	if _, running := loopHolder(); running {
		t.Fatal("Ensure started a loop though the service is not installed")
	}
	if err := Restart(); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("Restart with nothing installed: %v, want ErrNotInstalled", err)
	}

	if err := Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	first := waitForLoop(t)
	// Running already: nothing to do, and no second loop.
	Ensure()
	time.Sleep(300 * time.Millisecond)
	if pid := waitForLoop(t); pid != first {
		t.Errorf("Ensure replaced a loop that was running (pid %d, now %d)", first, pid)
	}

	// The loop ends: a sign-out, an update, somebody ending it.
	if err := stopLoop(); err != nil {
		t.Fatalf("stopLoop: %v", err)
	}
	if got := Status(); !strings.HasPrefix(got, "installed, not running now") {
		t.Errorf("status with the loop ended: %q", got)
	}
	Ensure()
	if pid := waitForLoop(t); pid == first {
		t.Errorf("the loop that was ended (pid %d) is reported as running", first)
	}
}

func TestUninstallStopsTheLoopAndNothingStartsItAgain(t *testing.T) {
	onDemandHome(t)

	if err := Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	waitForLoop(t)
	if err := Uninstall(); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if Installed() {
		t.Error("after Uninstall the service still counts as installed")
	}
	if pid, running := loopHolder(); running {
		t.Errorf("after Uninstall a sync loop is still running (pid %d)", pid)
	}
	Ensure()
	time.Sleep(300 * time.Millisecond)
	if _, running := loopHolder(); running {
		t.Error("a hook started the loop again after the service was uninstalled")
	}
	// Uninstalling what is not installed is not an error.
	if err := Uninstall(); err != nil {
		t.Errorf("a second Uninstall: %v", err)
	}
}

func TestOnlyOneLoopHoldsTheLock(t *testing.T) {
	onDemandHome(t)

	release, err := HoldLoop()
	if err != nil {
		t.Fatalf("HoldLoop: %v", err)
	}
	if _, err := HoldLoop(); !errors.Is(err, ErrLoopRunning) {
		t.Errorf("a second HoldLoop: %v, want ErrLoopRunning", err)
	}
	if pid, running := loopHolder(); !running || pid != os.Getpid() {
		t.Errorf("loopHolder() = %d, %v, want this process (%d) running", pid, running, os.Getpid())
	}
	// A loop somebody started by hand, with no service installed.
	if got := Status(); !strings.HasPrefix(got, "not installed (a `posthook sync --loop`") {
		t.Errorf("status with a hand-started loop: %q", got)
	}
	release()
	if _, running := loopHolder(); running {
		t.Error("the lock is still held after release")
	}
	again, err := HoldLoop()
	if err != nil {
		t.Fatalf("HoldLoop after release: %v", err)
	}
	again()
}

func TestAMarkerNamingABinaryThatIsGoneFallsBackToThisOne(t *testing.T) {
	onDemandHome(t)

	if err := os.MkdirAll(paths.PosthookDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "posthook-that-was-moved")
	if err := os.WriteFile(markerPath(), []byte(gone+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	if got, ok := installedBinary(); !ok || got != exe {
		t.Errorf("installedBinary() = %q, %v, want this binary %q", got, ok, exe)
	}
}

// Off Windows, and without the switch the tests use, none of this is in
// play: launchd and systemd supervise the loop, and it takes no lock.
func TestWithASupervisorTheLoopTakesNoLock(t *testing.T) {
	if OnDemand() {
		t.Skip("this system uses the mechanism under test")
	}
	testenv.SetHome(t, t.TempDir())
	release, err := HoldLoop()
	if err != nil {
		t.Fatalf("HoldLoop: %v", err)
	}
	defer release()
	if _, err := os.Stat(loopLockPath()); !os.IsNotExist(err) {
		t.Errorf("a lock file was created where a supervisor runs the loop: %v", err)
	}
	if got := LoopPIDs(); got != nil {
		t.Errorf("LoopPIDs() = %v, want none", got)
	}
}

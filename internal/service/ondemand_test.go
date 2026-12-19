package service

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/testenv"
)

// The service starts `<this binary> sync --loop --service`. In these tests
// this binary is the test binary, so TestMain stands in for the loop: it
// takes the lock the real one takes and stays up until it is ended.
func TestMain(m *testing.M) {
	if len(os.Args) >= 3 && os.Args[1] == "sync" && os.Args[2] == "--loop" {
		os.Exit(actAsSyncLoop(len(os.Args) == 4 && os.Args[3] == "--service"))
	}
	os.Exit(testenv.Run(m.Run))
}

func actAsSyncLoop(asService bool) int {
	release, err := HoldLoop(asService)
	if errors.Is(err, ErrLoopRunning) || errors.Is(err, ErrNotInstalled) {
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

	release, err := HoldLoop(false)
	if err != nil {
		t.Fatalf("HoldLoop: %v", err)
	}
	if _, err := HoldLoop(false); !errors.Is(err, ErrLoopRunning) {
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
	again, err := HoldLoop(false)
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
	release, err := HoldLoop(false)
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

// `posthook service uninstall` can come between the start of a loop and the
// moment the loop takes the lock. It finds no loop to stop then, so the loop
// has to see for itself that the service is gone.
func TestALoopStartedForTheServiceDoesNotRunOnceItIsUninstalled(t *testing.T) {
	onDemandHome(t)

	if _, err := HoldLoop(true); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("HoldLoop for a service that is not installed: %v, want ErrNotInstalled", err)
	}
	if _, running := loopHolder(); running {
		t.Error("the loop that was turned away still holds the lock")
	}

	// The same, as it happens: a loop is started, and by the time it runs
	// the marker is gone.
	exe, err := binaryPath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := startLoop(exe); err != nil {
		t.Fatalf("startLoop: %v", err)
	}
	// Time for it to start, take the lock, look and go. One that stays
	// would hold the lock for as long as it runs.
	time.Sleep(2 * time.Second)
	if pid, running := loopHolder(); running {
		t.Errorf("a loop started for a service that is not installed keeps running (pid %d)", pid)
	}

	// A loop someone starts by hand needs no service.
	release, err := HoldLoop(false)
	if err != nil {
		t.Fatalf("HoldLoop by hand, with no service installed: %v", err)
	}
	release()
}

func TestReloadReplacesTheRunningLoopAndStartsNone(t *testing.T) {
	onDemandHome(t)

	// Nothing installed, nothing running: nothing to do.
	if err := Reload(); err != nil {
		t.Fatalf("Reload with no service: %v", err)
	}
	if _, running := loopHolder(); running {
		t.Fatal("Reload started a loop where no service is installed")
	}

	if err := Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	first := waitForLoop(t)
	if err := Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	second := waitForLoop(t)
	if second == first {
		t.Errorf("after Reload the same loop (pid %d) is still the one running", first)
	}

	// Installed and not running, as after a sign-in: the next hook starts
	// it, with the settings as they are then. Reload does not.
	if err := stopLoop(); err != nil {
		t.Fatalf("stopLoop: %v", err)
	}
	if err := Reload(); err != nil {
		t.Fatalf("Reload with no loop running: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if pid, running := loopHolder(); running {
		t.Errorf("Reload started a loop (pid %d) though none was running", pid)
	}
}

// With the service installed, the loop that holds the lock is not always the
// service's: after a sign-in the service's own waits for the first hook, and
// someone can start `posthook sync --loop` in a terminal before that, with an
// endpoint of their own in its environment. Reload is what `posthook sync
// --set-sync-mode full` calls. It replaces the service's loop and leaves that
// one alone.
func TestReloadLeavesALoopSomeoneStartedByHand(t *testing.T) {
	onDemandHome(t)

	if err := Install(); err != nil {
		t.Fatalf("Install: %v", err)
	}
	waitForLoop(t)
	if loop, running := readLoop(); !running || !loop.service {
		t.Fatalf("the loop the service started is not marked as the service's: %+v, running %v", loop, running)
	}
	if got := Status(); !strings.HasPrefix(got, "installed and running (pid ") {
		t.Errorf("status with the service's loop running: %q", got)
	}
	// As after a sign-in: installed, and nothing running yet.
	if err := stopLoop(); err != nil {
		t.Fatalf("stopLoop: %v", err)
	}

	byHand := exec.Command(os.Args[0], "sync", "--loop")
	if err := byHand.Start(); err != nil {
		t.Fatalf("starting a loop by hand: %v", err)
	}
	ended := make(chan struct{})
	go func() { _ = byHand.Wait(); close(ended) }()
	t.Cleanup(func() {
		_ = byHand.Process.Kill()
		<-ended
	})
	if pid := waitForLoop(t); pid != byHand.Process.Pid {
		t.Fatalf("the loop holding the lock is pid %d, want the one started by hand (%d)", pid, byHand.Process.Pid)
	}
	if loop, _ := readLoop(); loop.service {
		t.Fatalf("a loop started by hand is marked as the service's: %+v", loop)
	}
	if got := Status(); !strings.Contains(got, "someone started is running (pid "+strconv.Itoa(byHand.Process.Pid)+")") {
		t.Errorf("status with a loop started by hand: %q", got)
	}

	if err := Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	// Time for a loop Reload had started to take the lock.
	time.Sleep(500 * time.Millisecond)
	select {
	case <-ended:
		t.Fatal("Reload ended the loop someone started by hand")
	default:
	}
	if pid, running := loopHolder(); !running || pid != byHand.Process.Pid {
		t.Errorf("after Reload the lock is held by pid %d (running %v), want the loop started by hand (%d)", pid, running, byHand.Process.Pid)
	}

	// The commands that are about the loop still end it: the service's own
	// cannot run while another holds the lock.
	if err := Restart(); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if pid := waitForLoop(t); pid == byHand.Process.Pid {
		t.Errorf("after `service restart` the loop started by hand (pid %d) still holds the lock", pid)
	}
	if loop, _ := readLoop(); !loop.service {
		t.Errorf("after `service restart` the loop running is not the service's: %+v", loop)
	}
}

// What the lock file says about who started the loop is read with the same
// care as the pid: a loop that was ended leaves its entry behind, and the
// next loop to take the lock may have been started the other way.
func TestTheLockFileSaysWhoStartedTheLoopHoldingTheLock(t *testing.T) {
	onDemandHome(t)
	if err := os.MkdirAll(filepath.Dir(loopLockPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	// Left by a loop of the service's that was ended.
	if err := os.WriteFile(loopLockPath(), []byte("4242 "+serviceLoopWord), 0o644); err != nil {
		t.Fatal(err)
	}
	if loop, running := holderToEnd(); running || loop != (heldLoop{}) {
		t.Fatalf("with an entry left in the lock file and nothing holding the lock, holderToEnd() = %+v, %v", loop, running)
	}

	release, err := HoldLoop(false)
	if err != nil {
		t.Fatalf("HoldLoop: %v", err)
	}
	if loop, running := holderToEnd(); !running || loop != (heldLoop{pid: os.Getpid()}) {
		release()
		t.Fatalf("holderToEnd() with a loop started by hand = %+v, %v, want this process (%d), not the service's", loop, running, os.Getpid())
	}
	release()

	// The service has to be installed for a loop of its own to stay.
	if err := os.WriteFile(markerPath(), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	release, err = HoldLoop(true)
	if err != nil {
		t.Fatalf("HoldLoop for the service: %v", err)
	}
	if loop, running := holderToEnd(); !running || loop != (heldLoop{pid: os.Getpid(), service: true}) {
		release()
		t.Fatalf("holderToEnd() with a loop started for the service = %+v, %v, want this process (%d), the service's", loop, running, os.Getpid())
	}
	release()
	if data, _ := os.ReadFile(loopLockPath()); strings.TrimSpace(string(data)) != "" {
		t.Errorf("a loop that ended by itself left %q in the lock file", data)
	}
}

// The lock file outlives the loop that wrote it: a loop that is ended has no
// chance to clear it. The pid in it then belongs to nothing, or by now to
// some other program, and it is the pid `service uninstall` and `posthook
// update` end. So it counts only while the lock is held, the loop that takes
// the lock puts its own pid there first, and a loop that ends by itself
// leaves none behind.
func TestThePidInTheLockFileIsOnlyEverTheLoopHoldingTheLock(t *testing.T) {
	onDemandHome(t)
	if err := os.MkdirAll(filepath.Dir(loopLockPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	const stale = "4242"
	if err := os.WriteFile(loopLockPath(), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	if loop, running := holderToEnd(); running || loop.pid != 0 {
		t.Fatalf("with a pid left in the lock file and nothing holding the lock, holderToEnd() = %+v, %v", loop, running)
	}
	if got := LoopPIDs(); len(got) != 0 {
		t.Fatalf("LoopPIDs() = %v from a lock file nobody holds", got)
	}

	release, err := HoldLoop(false)
	if err != nil {
		t.Fatalf("HoldLoop: %v", err)
	}
	if data, _ := os.ReadFile(loopLockPath()); strings.TrimSpace(string(data)) != strconv.Itoa(os.Getpid()) {
		release()
		t.Fatalf("the lock file holds %q once a loop has the lock, want this process (%d)", data, os.Getpid())
	}
	if loop, running := holderToEnd(); !running || loop.pid != os.Getpid() {
		release()
		t.Fatalf("holderToEnd() = %+v, %v, want this process (%d) running", loop, running, os.Getpid())
	}
	release()
	if data, _ := os.ReadFile(loopLockPath()); strings.TrimSpace(string(data)) != "" {
		t.Errorf("a loop that ended by itself left %q in the lock file", data)
	}
}

// The loop inherits the environment of whatever starts it. Where it sends
// and whether must come from config.json, as under launchd and systemd, so
// the variables that would override those are not passed on. What can only
// hold a machine back is.
func TestTheLoopInheritsRestrictionsAndNotWhereItSends(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"=C:=C:\\Users\\a", // Windows keeps a drive's folder in a variable like this
		"POSTHOOK_API_KEY=team-key",
		"POSTHOOK_CLOUD_ENDPOINT=https://elsewhere.example",
		"Posthook_Cloud_Token=stale",
		"POSTHOOK_CLOUD_SYNC_MODE=metadata_only",
		"POSTHOOK_ENGINEER_EMAIL=a@example.com",
	}
	want := []string{
		"PATH=/usr/bin",
		"=C:=C:\\Users\\a",
		"POSTHOOK_CLOUD_SYNC_MODE=metadata_only",
		"POSTHOOK_ENGINEER_EMAIL=a@example.com",
	}
	if got := loopEnv(in); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("loopEnv passed on\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// On is the file's to say. Off, in any spelling config.Load reads as
	// off, stays.
	for value, kept := range map[string]bool{
		"1": false, "true": false, "TRUE": false,
		"0": true, "false": true, "no": true, "": true,
	} {
		kv := "POSTHOOK_CLOUD_ENABLED=" + value
		got := loopEnv([]string{kv})
		if kept && (len(got) != 1 || got[0] != kv) {
			t.Errorf("loopEnv dropped %q, which turns sync off", kv)
		}
		if !kept && len(got) != 0 {
			t.Errorf("loopEnv passed on %q, which turns sync on whatever config.json says", kv)
		}
	}
}

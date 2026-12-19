package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/bilanc/posthook/internal/atomicfs"
	"github.com/bilanc/posthook/internal/detach"
	"github.com/bilanc/posthook/internal/filelock"
	"github.com/bilanc/posthook/internal/paths"
)

// The background sync service on Windows.
//
// macOS and Linux hand `posthook sync --loop` to a supervisor that starts it
// at login and restarts it (launchd, systemd --user). Windows has no
// counterpart that a user without administrator rights can register and that
// runs a console program without showing a window: a service needs an
// administrator, and a Scheduled Task or a Run key starts a console program
// in a console window of its own, for as long as it runs.
//
// So on Windows nothing is registered with the system. posthook starts the
// loop itself and keeps it running, the way it does its spool worker:
//
//   - `posthook service install` leaves a marker file (sync-service) and
//     starts the loop, hidden and detached from the terminal;
//   - the spool worker, which every agent hook starts, and the post-commit
//     hook start it again whenever the marker is there and no loop is
//     running: after a sign-in, after an update replaced the binary, after
//     the loop was ended;
//   - the loop holds a lock (sync.lock) for as long as it runs and writes
//     its process id into it, so there is one loop at most, and
//     `posthook service uninstall` and `posthook uninstall` know which
//     process to stop.
//
// Everything there is to sync comes from a hook, so a loop that starts with
// the first hook after a sign-in misses nothing. What it does not do is run
// while the machine is signed in and nothing is being recorded; rows that
// were captured in the last seconds before a shutdown go out with the next
// agent event or commit.
//
// Nothing here is specific to Windows except the choice to use it there, so
// the tests run it on every system.

// ErrLoopRunning is what HoldLoop returns when another sync loop already
// holds the lock.
var ErrLoopRunning = errors.New("a posthook sync loop is already running")

// onDemandEnv selects this mechanism on a system that has a supervisor. It
// is for the tests, which run the Windows mechanism on macOS and Linux too.
const onDemandEnv = "POSTHOOK_SERVICE"

// OnDemand reports whether the sync loop is started and kept running by
// posthook itself (Windows) and not by launchd or systemd.
func OnDemand() bool {
	return runtime.GOOS == "windows" || os.Getenv(onDemandEnv) == "on-demand"
}

// markerPath is the file whose presence says the service is installed. It
// holds the path of the posthook binary to run.
func markerPath() string { return filepath.Join(paths.PosthookDir(), "sync-service") }

// loopLockPath is the lock a running sync loop holds, with its pid in it.
func loopLockPath() string { return filepath.Join(paths.PosthookDir(), "sync.lock") }

// loopStartWait is how long Install waits for the loop it started to take
// the lock. The loop opens the database first, which on a first run creates
// it.
const loopStartWait = 20 * time.Second

// loopStopWait is how long a loop that was ended gets to let go of the lock.
const loopStopWait = 10 * time.Second

// pidSettleWait is how far apart the two looks are that have to agree on a
// loop's pid before the process is ended (holderToEnd). A loop writes its pid
// in the instant after it takes the lock.
const pidSettleWait = 25 * time.Millisecond

// serviceLoopWord follows the pid in the lock file of a loop that posthook
// started for the service (heldLoop.service).
const serviceLoopWord = "service"

// heldLoop is what the lock file says about the loop that holds the lock.
type heldLoop struct {
	// pid is 0 when the loop did not record one.
	pid int
	// service says posthook started the loop for the service (startLoop). A
	// loop without it is one someone started by typing `posthook sync --loop`:
	// theirs, in their terminal, with the variables they gave it.
	service bool
}

// holdAttempts and holdRetryWait are how often and how far apart a starting
// loop tries for the lock before it concludes that another loop has it.
const (
	holdAttempts  = 5
	holdRetryWait = 50 * time.Millisecond
)

// HoldLoop is called by `posthook sync --loop` before it starts flushing.
// Where posthook supervises the loop itself it takes the lock, so that a
// second loop ends at once (ErrLoopRunning) and the first can be found and
// stopped. The lock is held until release is called or the process ends.
// Elsewhere it does nothing: launchd and systemd keep to one instance.
//
// asService says the loop was started by posthook for the service (startLoop)
// and not by someone typing the command. Such a loop does not run when the
// service is no longer installed (ErrNotInstalled): `posthook service
// uninstall` may have come between its start and this call, found no loop
// to stop, and reported the service as gone.
func HoldLoop(asService bool) (release func(), err error) {
	if !OnDemand() {
		return func() {}, nil
	}
	if err := os.MkdirAll(paths.PosthookDir(), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(loopLockPath(), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	// Whoever asks whether a loop is running (Ensure, `posthook service
	// status`) takes the lock for an instant to see that it is free. A loop
	// starting in that instant would take the question for another loop and
	// end, leaving none. So it looks more than once: a loop holds the lock
	// for as long as it runs, a question for microseconds.
	for attempt := 1; ; attempt++ {
		if err = filelock.TryLock(f); err == nil {
			break
		}
		if attempt == holdAttempts {
			f.Close()
			return nil, ErrLoopRunning
		}
		time.Sleep(holdRetryWait)
	}
	// The pid first, before anything else: the file may still hold the pid
	// of a loop that was ended without a chance to clear it (a sign-out, a
	// stop), and from here on whoever sees the lock held reads the file to
	// learn which process to end. A loop started for the service says so
	// after its pid, in the same write: Reload replaces only such a loop.
	entry := strconv.Itoa(os.Getpid())
	if asService {
		entry += " " + serviceLoopWord
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(entry), 0)
	release = func() {
		_ = f.Truncate(0)
		_ = filelock.Unlock(f)
		_ = f.Close()
	}
	// The marker is looked at with the lock held, and an uninstall takes the
	// marker away before it looks for a lock holder. So either the uninstall
	// sees this loop and ends it, or this loop sees that the marker is gone.
	if asService && !onDemandInstalled() {
		release()
		return nil, ErrNotInstalled
	}
	return release, nil
}

// loopHolder reports whether a sync loop holds the lock, and its pid (0 when
// it did not record one). It never creates the lock file.
func loopHolder() (pid int, running bool) {
	loop, running := readLoop()
	return loop.pid, running
}

// readLoop reports whether a sync loop holds the lock, and what the lock
// file says about it. It never creates the lock file.
func readLoop() (loop heldLoop, running bool) {
	f, err := os.OpenFile(loopLockPath(), os.O_RDWR, 0)
	if err != nil {
		return heldLoop{}, false
	}
	defer f.Close()
	if err := filelock.TryLock(f); err == nil {
		_ = filelock.Unlock(f)
		return heldLoop{}, false
	}
	// The file is only as good as the lock: it is read while the lock is
	// held, so the process that wrote it is the one still running.
	buf := make([]byte, 64)
	n, _ := f.ReadAt(buf, 0)
	fields := strings.Fields(string(buf[:n]))
	if len(fields) > 0 {
		if pid, err := strconv.Atoi(fields[0]); err == nil && pid > 0 {
			loop.pid = pid
		}
	}
	loop.service = loop.pid > 0 && len(fields) > 1 && fields[1] == serviceLoopWord
	return loop, true
}

// holderToEnd is readLoop for a caller that is about to end the process it
// names. A loop writes its entry as soon as it has the lock, but for that
// instant the file can still hold the entry of an earlier loop, whose pid by
// now may belong to any program. So the entry counts only when two looks, a
// moment apart, find the lock held and the same entry: the same pid, started
// the same way.
func holderToEnd() (loop heldLoop, running bool) {
	for attempt := 0; attempt < 5; attempt++ {
		first, running := readLoop()
		if !running {
			return heldLoop{}, false
		}
		time.Sleep(pidSettleWait)
		second, running := readLoop()
		if !running {
			return heldLoop{}, false
		}
		if first == second {
			return second, true
		}
	}
	// A different loop at every look: something is starting and ending them
	// faster than this can follow. Running, and nobody to name.
	return heldLoop{}, true
}

// LoopPIDs is the running sync loop, where posthook supervises it itself:
// one pid, or none. Elsewhere it is always empty, and the loop is found by
// its command line. `posthook uninstall` ends the process it names.
func LoopPIDs() []int {
	if !OnDemand() {
		return nil
	}
	if loop, running := holderToEnd(); running && loop.pid > 0 {
		return []int{loop.pid}
	}
	return nil
}

// Ensure starts the sync loop when the service is installed and no loop is
// running. The spool worker and the post-commit hook call it, so it costs
// one file check when there is nothing to do, and never reports a failure:
// a loop that could not be started is tried again by the next call. It does
// nothing where launchd or systemd supervise the loop.
func Ensure() {
	if !OnDemand() {
		return
	}
	exe, installed := installedBinary()
	if !installed {
		return
	}
	if _, running := loopHolder(); running {
		return
	}
	_, _ = startLoop(exe)
}

// installedBinary is the posthook binary the service runs, and whether the
// service is installed at all. The marker names the binary `posthook service
// install` ran from, which is where the installer keeps posthook. That is
// not always the binary of the process asking: a worker that was running
// when an update replaced posthook still runs the old one, and a loop
// started from that would keep the old one running too.
func installedBinary() (string, bool) {
	data, err := os.ReadFile(markerPath())
	if err != nil {
		return "", false
	}
	exe := strings.TrimSpace(string(data))
	if exe != "" {
		if st, err := os.Stat(exe); err == nil && !st.IsDir() {
			return exe, true
		}
	}
	// The marker is there and the binary it names is not: posthook was moved.
	exe, err = binaryPath()
	if err != nil {
		return "", false
	}
	return exe, true
}

// startLoop starts `posthook sync --loop` hidden and detached from whatever
// starts it, with its output in sync.log, and returns its pid.
func startLoop(exe string) (int, error) {
	if err := os.MkdirAll(paths.PosthookDir(), 0o755); err != nil {
		return 0, err
	}
	logFile, err := os.OpenFile(syncLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		logFile = nil
	}
	cmd := exec.Command(exe, "sync", "--loop", "--service")
	cmd.Env = loopEnv(os.Environ())
	detach.Set(cmd)
	// Not the folder of whoever starts it (a repository, when that is a
	// hook): Windows does not let a folder be renamed or deleted while a
	// program is working in it, and this one runs until sign-out.
	cmd.Dir = paths.PosthookDir()
	cmd.Stdin = nil
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	err = cmd.Start()
	if logFile != nil {
		_ = logFile.Close()
	}
	if err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

// loopEnv is the environment a sync loop is started with: that of whoever
// starts it (the installer, an agent's hook, a commit), without the variables
// that would decide where the loop sends and whether it does.
//
// Under launchd and systemd the loop sees none of the user's variables, and
// config.json alone says where it sends. Here it inherits them, and one that
// it inherited would go on overriding the file for as long as the loop
// lives: the endpoint of the installer that started it after `posthook sync
// --set-endpoint` named another, an "on" after `--set-enabled false`. So
// those are taken out, and config.json decides them here as well. The
// installer's team key has no business in a process that stays, either.
//
// What can only restrict stays: POSTHOOK_CLOUD_SYNC_MODE, which config.Load
// lets tighten or pause and never widen, and a POSTHOOK_CLOUD_ENABLED that
// turns sync off. A variable set for the whole account to hold a machine
// back therefore holds every loop back.
func loopEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		// Windows does not tell upper case from lower in a variable's name.
		switch strings.ToUpper(name) {
		case "POSTHOOK_API_KEY", "POSTHOOK_CLOUD_ENDPOINT", "POSTHOOK_CLOUD_TOKEN":
			continue
		case "POSTHOOK_CLOUD_ENABLED":
			// The values config.Load reads as on. Any other turns sync off.
			if value == "1" || value == "true" || value == "TRUE" {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

// stopLoop ends the running sync loop, if there is one, and waits for it to
// let go of the lock. Whoever started it: `posthook service install`,
// `restart` and `uninstall` are commands about the loop, and the service's
// own cannot run while another holds the lock.
func stopLoop() error {
	loop, running := holderToEnd()
	if !running {
		return nil
	}
	return endLoop(loop)
}

// endLoop ends the loop holderToEnd named and waits for it to let go of the
// lock.
func endLoop(loop heldLoop) error {
	pid := loop.pid
	if pid == 0 {
		return errors.New("a sync loop holds " + loopLockPath() + " but did not record its process id; end it by hand")
	}
	if p, err := os.FindProcess(pid); err == nil {
		// There is no asking a hidden, detached process on Windows to end
		// by itself, so it is ended. A flush that was cut short is sent
		// again by the next loop: rows are marked as synced only once the
		// server has answered.
		_ = p.Kill()
		_ = p.Release()
	}
	deadline := time.Now().Add(loopStopWait)
	for {
		if _, running := loopHolder(); !running {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the sync loop (pid %d) is still running", pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// installOnDemand marks the service as installed and starts the loop, or
// starts it again so that the binary it runs is the current one.
func installOnDemand() error {
	exe, err := binaryPath()
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	// The marker first: from here on a hook may start the loop too, and
	// whichever gets there first holds the lock.
	if err := atomicfs.WriteString(markerPath(), exe+"\n"); err != nil {
		return err
	}
	if err := stopLoop(); err != nil {
		return err
	}
	started, err := startLoop(exe)
	if err != nil {
		return fmt.Errorf("could not start the sync loop: %w", err)
	}
	deadline := time.Now().Add(loopStartWait)
	for {
		if _, running := loopHolder(); running {
			// Ours, or one a hook started in the same moment. Either is the
			// loop that was asked for.
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the sync loop (pid %d) did not start within %s; see %s", started, loopStartWait, syncLogPath())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Reload replaces the sync loop the service is running with one that has the
// environment of the caller. The loop reads config.json again before every
// flush, and where it sends comes from there alone (loopEnv), but a
// restriction in the environment it was started with goes on deciding: the
// installer sets POSTHOOK_CLOUD_SYNC_MODE for an organisation on
// metadata_only. Since the new loop may lack a restriction the old one had,
// this is only for a caller that was asked to widen: `posthook sync
// --set-sync-mode full`. It does nothing where launchd or systemd run the
// loop, where no service is installed, and where no loop is running: the next
// one starts with the settings as they are then.
//
// Nor does it touch a loop someone started by hand, which can hold the lock
// while the service is installed (after a sign-in the service's own waits
// for the first hook). That one runs in their terminal with the variables
// they gave it, an endpoint for one; a command that changes a setting has no
// business ending it and putting a loop of the service's in its place. It
// reads config.json before every flush as any loop does.
func Reload() error {
	if !OnDemand() {
		return nil
	}
	exe, installed := installedBinary()
	if !installed {
		return nil
	}
	loop, running := holderToEnd()
	if !running {
		return nil
	}
	if loop.pid > 0 && !loop.service {
		return nil
	}
	if err := endLoop(loop); err != nil {
		return err
	}
	_, err := startLoop(exe)
	return err
}

// uninstallOnDemand takes the marker away, so that nothing starts the loop
// again, and ends the loop that is running.
func uninstallOnDemand() error {
	if err := os.Remove(markerPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return stopLoop()
}

func onDemandInstalled() bool { return fileExists(markerPath()) }

func onDemandStatus() string {
	loop, running := readLoop()
	pid := loop.pid
	switch {
	case onDemandInstalled() && running && pid > 0 && !loop.service:
		return fmt.Sprintf("installed; a `posthook sync --loop` someone started is running (pid %d), and the service starts its own after that one ends", pid)
	case onDemandInstalled() && running:
		return fmt.Sprintf("installed and running (pid %d)", pid)
	case onDemandInstalled():
		return "installed, not running now — it starts with the next agent event or commit (start it now with `posthook service restart`)"
	case running:
		return fmt.Sprintf("not installed (a `posthook sync --loop` someone started is running, pid %d)", pid)
	}
	return "not installed"
}

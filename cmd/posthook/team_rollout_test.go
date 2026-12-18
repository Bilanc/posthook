package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// What a team install has to leave behind on a Windows machine, with the
// real binary and nothing done by hand after `posthook service install`
// (which the installer runs):
//
//   - a sync loop that is running, and that comes back by itself after it
//     ends, as it does at every sign-out;
//   - a repository that was cloned before posthook was installed getting the
//     post-commit hook when an agent first works in it, so that a commit made
//     there is recorded as it is made;
//   - that commit reaching the cloud endpoint, in the sync mode that was set.
//
// The cloud endpoint is this test's own server, the home folder is a scratch
// one, and the repository is made here.
//
// On Windows this runs posthook as it is. On macOS and Linux, where launchd
// and systemd run the loop and the git shadow sees commits, the two Windows
// mechanisms are switched on through the environment, so that the same path
// through the code can be run on a developer's machine; launchctl and
// systemctl are replaced by stand-ins that fail the test if anything calls
// them.
func TestTeamRolloutNeedsNoManualStep(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH")
	}
	bin := filepath.Join(t.TempDir(), "posthook")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}

	home := rolloutHome(t)
	env, supervisorCalls := rolloutEnv(t, home)
	posthook := func(args ...string) (string, int) {
		t.Helper()
		return run(t, env, bin, args...)
	}
	// Whatever this test leaves running is stopped before the scratch home
	// is removed (cleanups run last-first, and rolloutHome's came first).
	workerLock := filepath.Join(home, ".posthook", "worker.lock")
	// A lock file keeps the id of a process that has ended. Each process is
	// ended once, so that an id the system has given to another program in
	// the meantime is never touched.
	ended := map[int]bool{}
	end := func(pid int) {
		if pid <= 1 || ended[pid] {
			return
		}
		ended[pid] = true
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
			_ = p.Release()
		}
	}
	endWorker := func() {
		data, err := os.ReadFile(workerLock)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			end(pid)
		}
	}
	t.Cleanup(func() {
		// `service uninstall` ends the loop itself, and only one that holds
		// its lock.
		posthook("service", "uninstall")
		endWorker()
	})

	cloud := newFakeCloud()
	server := httptest.NewServer(cloud)
	defer server.Close()

	// A clone from before posthook: a repository with history and no hook.
	repo := filepath.Join(home, "src", "existing-clone")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(file string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(fileContentMarker+" in "+file+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", file)
		git("commit", "-q", "-m", "add "+file)
		return git("rev-parse", "HEAD")
	}
	git("init", "-q")
	git("config", "user.email", "dev@example.com")
	git("config", "user.name", "Dev Example")
	commit("before-posthook.txt")
	hook := filepath.Join(repo, ".git", "hooks", "post-commit")
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Fatalf("the repository has a post-commit hook before posthook was set up: %v", err)
	}

	// What the installer does with a team key: the sync settings, then the
	// service.
	if out, code := posthook("sync", "--set-endpoint", server.URL+"/cloud", "--set-token", "test-key",
		"--set-enabled", "true", "--set-sync-mode", "metadata_only"); code != 0 {
		t.Fatalf("writing the sync settings exited with %d:\n%s", code, out)
	}
	out, code := posthook("service", "install")
	t.Logf("`posthook service install`:\n%s", out)
	if code != 0 {
		t.Fatalf("`posthook service install` exited with %d", code)
	}
	firstLoop := loopPID(t, posthook)
	if firstLoop == 0 {
		t.Fatalf("after `posthook service install` no sync loop is running")
	}
	// There is one loop: a second, started by hand, ends at once.
	if out, code := posthook("sync", "--loop"); code != 0 || !strings.Contains(out, "already running") {
		t.Errorf("a second `posthook sync --loop` exited with %d and said:\n%s", code, out)
	}
	if got := loopPID(t, posthook); got != firstLoop {
		t.Errorf("the second loop replaced the first (pid %d, now %d)", firstLoop, got)
	}

	// An agent works in the repository: the hook command, as the agent runs
	// it, with the event on stdin.
	agentEvent := func(payload map[string]any) {
		t.Helper()
		payload["cwd"] = filepath.ToSlash(repo)
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "ingest", "--agent", "claude-code")
		cmd.Dir = repo
		cmd.Env = env
		cmd.Stdin = bytes.NewReader(raw)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err != nil || stdout.Len() != 0 {
			t.Fatalf("the hook command: %v, printed %q", err, stdout.String())
		}
	}
	agentEvent(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "rollout", "prompt": promptMarker})
	if !waitFor(45*time.Second, func() bool { return fileExists(hook) }) {
		t.Fatalf("an agent event came from the repository and it still has no post-commit hook\nworker.log:\n%s",
			readOrNote(filepath.Join(home, ".posthook", "worker.log")))
	}
	if data, _ := os.ReadFile(hook); !strings.Contains(string(data), "# posthook v") {
		t.Fatalf("the hook is not posthook's:\n%s", data)
	}

	// A commit, made the way the engineer makes it. git runs the hook.
	first := commit("after-posthook.txt")
	if !waitFor(90*time.Second, func() bool { return cloud.hasCommit(first) }) {
		t.Fatalf("the commit %s did not reach the cloud endpoint within 90s (%d request(s) received)\nsync.log:\n%s",
			first, cloud.count(), readOrNote(filepath.Join(home, ".posthook", "sync.log")))
	}

	// After a sign-out nothing of posthook's is running. The next agent
	// event starts a worker, and the worker starts the loop.
	endWorker()
	end(firstLoop)
	if !waitFor(15*time.Second, func() bool { return loopPID(t, posthook) == 0 }) {
		t.Fatalf("the sync loop (pid %d) is still reported as running after it was ended", firstLoop)
	}
	if out, _ := posthook("service", "status"); !strings.Contains(out, "installed, not running now") {
		t.Errorf("`posthook service status` with the loop ended says:\n%s", out)
	}
	agentEvent(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "rollout", "prompt": promptMarker})
	var secondLoop int
	if !waitFor(45*time.Second, func() bool { secondLoop = loopPID(t, posthook); return secondLoop != 0 }) {
		t.Fatalf("an agent event did not start the sync loop again\nworker.log:\n%s",
			readOrNote(filepath.Join(home, ".posthook", "worker.log")))
	}
	if secondLoop == firstLoop {
		t.Errorf("the loop that was ended (pid %d) is reported as running", firstLoop)
	}

	// The same from a commit alone: an engineer who commits before any agent
	// has run since the sign-in.
	endWorker()
	end(secondLoop)
	if !waitFor(15*time.Second, func() bool { return loopPID(t, posthook) == 0 }) {
		t.Fatalf("the sync loop (pid %d) is still reported as running after it was ended", secondLoop)
	}
	second := commit("after-sign-in.txt")
	if !waitFor(45*time.Second, func() bool { return loopPID(t, posthook) != 0 }) {
		t.Fatalf("a commit did not start the sync loop again")
	}
	if !waitFor(90*time.Second, func() bool { return cloud.hasCommit(second) }) {
		t.Fatalf("the commit %s, made with no loop running, did not reach the cloud endpoint within 90s\nsync.log:\n%s",
			second, readOrNote(filepath.Join(home, ".posthook", "sync.log")))
	}

	// Nothing more left the machine than the sync mode allows: every batch
	// went out as metadata only, with the team's key, and neither the prompt
	// nor the file's text is in any of them.
	for i, req := range cloud.all() {
		if req.auth != "Bearer test-key" {
			t.Errorf("request %d: Authorization %q", i, req.auth)
		}
		if req.mode != "metadata_only" {
			t.Errorf("request %d went out in sync mode %q, want metadata_only", i, req.mode)
		}
		for _, secret := range []string{promptMarker, fileContentMarker} {
			if bytes.Contains(req.body, []byte(secret)) {
				t.Errorf("request %d carries %q, which metadata_only keeps on the machine", i, secret)
			}
		}
	}
	if !cloud.hasTable("events") {
		t.Errorf("no agent event reached the cloud endpoint")
	}
	if data, err := os.ReadFile(filepath.Join(home, ".posthook", "config.json")); err != nil || !strings.Contains(string(data), "metadata_only") {
		t.Errorf("config.json no longer says metadata_only (%v):\n%s", err, data)
	}

	// Taking the service out stops the loop, and nothing starts it again.
	if out, code := posthook("service", "uninstall"); code != 0 {
		t.Fatalf("`posthook service uninstall` exited with %d:\n%s", code, out)
	}
	if got := loopPID(t, posthook); got != 0 {
		t.Fatalf("after `posthook service uninstall` the sync loop is still running (pid %d)", got)
	}
	endWorker()
	agentEvent(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "rollout", "prompt": promptMarker})
	commit("after-service-uninstall.txt")
	if waitFor(5*time.Second, func() bool { return loopPID(t, posthook) != 0 }) {
		t.Errorf("with the service uninstalled, an agent event or a commit started a sync loop")
	}
	if out, _ := posthook("service", "status"); !strings.Contains(out, "not installed") {
		t.Errorf("`posthook service status` after the uninstall says:\n%s", out)
	}
	// A loop that a hook started just before the uninstall, and that gets
	// to run only after it: it finds the service gone and ends by itself.
	if out, code := posthook("sync", "--loop", "--service"); code != 0 || !strings.Contains(out, "not starting") {
		t.Errorf("a loop started for the service after its uninstall exited with %d and said:\n%s", code, out)
	}
	if got := loopPID(t, posthook); got != 0 {
		t.Errorf("a loop started for the service after its uninstall is running (pid %d)", got)
	}

	if calls, _ := os.ReadFile(supervisorCalls); len(calls) > 0 {
		t.Errorf("launchctl or systemctl was called, though posthook runs the loop itself here:\n%s", calls)
	}
}

// The loop posthook starts itself inherits the environment of whatever
// started it, the installer for one. Where it sends and with which key must
// come from config.json all the same, so that what `posthook sync --set-…`
// writes reaches the loop that is running. A restriction it inherited stays
// (the installer sets POSTHOOK_CLOUD_SYNC_MODE for an organisation on
// metadata_only) until the engineer sets full on purpose.
func TestSettingTheSyncModeReachesTheRunningService(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "posthook")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	home := rolloutHome(t)
	env, _ := rolloutEnv(t, home)
	posthook := func(args ...string) (string, int) {
		t.Helper()
		return run(t, env, bin, args...)
	}
	t.Cleanup(func() { posthook("service", "uninstall") })

	cloud := newFakeCloud()
	server := httptest.NewServer(cloud)
	defer server.Close()

	if out, code := posthook("sync", "--set-endpoint", server.URL+"/cloud", "--set-token", "test-key",
		"--set-enabled", "true", "--set-sync-mode", "metadata_only"); code != 0 {
		t.Fatalf("writing the sync settings exited with %d:\n%s", code, out)
	}
	// Started the way an installer starts it, with the installer's
	// variables still set. The endpoint and the token among them are not the
	// ones in config.json: requests that went by them would never be seen.
	asInstaller := append(append([]string{}, env...),
		"POSTHOOK_CLOUD_SYNC_MODE=metadata_only",
		"POSTHOOK_API_KEY=installer-key",
		"POSTHOOK_CLOUD_ENDPOINT="+server.URL+"/elsewhere",
		"POSTHOOK_CLOUD_TOKEN=stale-key",
		"POSTHOOK_CLOUD_ENABLED=true",
	)
	if out, code := run(t, asInstaller, bin, "service", "install"); code != 0 {
		t.Fatalf("`posthook service install` exited with %d:\n%s", code, out)
	}
	first := loopPID(t, posthook)
	if first == 0 {
		t.Fatal("after `posthook service install` no sync loop is running")
	}

	// Setting what is already set leaves the loop alone.
	if out, code := posthook("sync", "--set-sync-mode", "metadata_only"); code != 0 {
		t.Fatalf("`posthook sync --set-sync-mode metadata_only` exited with %d:\n%s", code, out)
	}
	if got := loopPID(t, posthook); got != first {
		t.Errorf("setting the mode the machine already has replaced the loop (pid %d, now %d)", first, got)
	}
	// Nor does any other setting: a loop that is replaced gets the
	// environment of whoever replaced it, and may lose a restriction it had.
	// The loop reads the file again before its next flush.
	if out, code := posthook("sync", "--set-token", "test-key-2"); code != 0 {
		t.Fatalf("`posthook sync --set-token` exited with %d:\n%s", code, out)
	}
	if got := loopPID(t, posthook); got != first {
		t.Errorf("changing the token replaced the loop (pid %d, now %d)", first, got)
	}

	// Blank is not a mode, and must not be read as the default, full.
	if out, code := posthook("sync", "--set-sync-mode", "  "); code == 0 {
		t.Errorf("`posthook sync --set-sync-mode` with only spaces was accepted:\n%s", out)
	}
	if data, _ := os.ReadFile(filepath.Join(home, ".posthook", "config.json")); !strings.Contains(string(data), `"metadata_only"`) {
		t.Fatalf("a blank --set-sync-mode changed the sync mode:\n%s", data)
	}

	repo := filepath.Join(home, "src", "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit := exec.Command("git", "init", "-q")
	gitInit.Dir = repo
	gitInit.Env = env
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	agentEvent := func(session string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"hook_event_name": "UserPromptSubmit", "session_id": session, "prompt": promptMarker, "cwd": filepath.ToSlash(repo),
		})
		event := exec.Command(bin, "ingest", "--agent", "claude-code")
		event.Dir = repo
		event.Env = env
		event.Stdin = bytes.NewReader(raw)
		if out, err := event.CombinedOutput(); err != nil {
			t.Fatalf("the hook command: %v\n%s", err, out)
		}
	}
	t.Cleanup(func() {
		// The worker the hook started holds files in the scratch home.
		data, err := os.ReadFile(filepath.Join(home, ".posthook", "worker.lock"))
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
				_ = p.Release()
			}
		}
	})

	// What the loop sends now goes where config.json says, with the key
	// that was just set there, and still without content: the loop was not
	// replaced, and of what it was started with only the restriction counts.
	agentEvent("before")
	if !waitFor(90*time.Second, func() bool { return cloud.count() > 0 }) {
		t.Fatalf("nothing reached the endpoint in config.json, so the loop still goes by the endpoint it was started with\nsync.log:\n%s",
			readOrNote(filepath.Join(home, ".posthook", "sync.log")))
	}
	if got := loopPID(t, posthook); got != first {
		t.Errorf("the loop was replaced before anyone set full (pid %d, now %d)", first, got)
	}
	restricted := cloud.all()
	for i, req := range restricted {
		if !strings.Contains(req.auth, "test-key-2") {
			t.Errorf("request %d was sent with %q, not with the key in config.json", i, req.auth)
		}
		if req.mode != "metadata_only" {
			t.Errorf("request %d went out in sync mode %q from a loop started with metadata_only", i, req.mode)
		}
		if bytes.Contains(req.body, []byte(promptMarker)) {
			t.Errorf("request %d carries the prompt in metadata_only mode", i)
		}
	}

	// Widening, on purpose, from a terminal that has no such variable.
	if out, code := posthook("sync", "--set-sync-mode", "full"); code != 0 {
		t.Fatalf("`posthook sync --set-sync-mode full` exited with %d:\n%s", code, out)
	}
	var second int
	if !waitFor(20*time.Second, func() bool {
		second = loopPID(t, posthook)
		return second != 0 && second != first
	}) {
		t.Fatalf("after `posthook sync --set-sync-mode full` the loop is pid %d, was %d: it was not replaced, so it keeps the mode it was started with", second, first)
	}

	// The next thing it sends goes out in the mode that was set.
	agentEvent("after")
	if !waitFor(90*time.Second, func() bool { return cloud.count() > len(restricted) }) {
		t.Fatalf("nothing more reached the cloud endpoint\nsync.log:\n%s", readOrNote(filepath.Join(home, ".posthook", "sync.log")))
	}
	for i, req := range cloud.all()[len(restricted):] {
		if req.mode != "full" {
			t.Errorf("request %d after the mode was set to full went out in sync mode %q", i, req.mode)
		}
	}

	// Set from the terminal the install was run in, which still has the
	// variable: the loop that replaces the old one inherits it and stays
	// restricted, and the command has to say so, not just report full.
	out, code := run(t, append(append([]string{}, env...), "POSTHOOK_CLOUD_SYNC_MODE=metadata_only"), bin, "sync", "--set-sync-mode", "full")
	if code != 0 {
		t.Fatalf("`posthook sync --set-sync-mode full` exited with %d:\n%s", code, out)
	}
	if !strings.Contains(out, "POSTHOOK_CLOUD_SYNC_MODE=metadata_only is set in this terminal") {
		t.Errorf("setting full from a terminal that has POSTHOOK_CLOUD_SYNC_MODE=metadata_only does not say that it still applies:\n%s", out)
	}
	if out, _ := posthook("sync", "--set-sync-mode", "full"); strings.Contains(out, "is set in this terminal") {
		t.Errorf("setting full from a terminal without the variable warns about it:\n%s", out)
	}
}

// With the service installed, the loop that is running is not always the
// service's. After a sign-in the service's own waits for the first agent
// event or commit, and someone can start `posthook sync --loop` in a terminal
// before that, with an endpoint of their own in its environment. `posthook
// sync --set-sync-mode full` replaces the loop posthook started (above). It
// must not end this one and put a loop of the service's in its place, which
// would send what is waiting to the endpoint in config.json.
func TestSettingFullLeavesALoopStartedByHand(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "posthook")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}
	home := rolloutHome(t)
	env, _ := rolloutEnv(t, home)
	posthook := func(args ...string) (string, int) {
		t.Helper()
		return run(t, env, bin, args...)
	}
	t.Cleanup(func() { posthook("service", "uninstall") })

	server := httptest.NewServer(newFakeCloud())
	defer server.Close()

	if out, code := posthook("sync", "--set-endpoint", server.URL+"/cloud", "--set-token", "test-key",
		"--set-enabled", "true", "--set-sync-mode", "full"); code != 0 {
		t.Fatalf("writing the sync settings exited with %d:\n%s", code, out)
	}
	if out, code := posthook("service", "install"); code != 0 {
		t.Fatalf("`posthook service install` exited with %d:\n%s", code, out)
	}
	first := loopPID(t, posthook)
	if first == 0 {
		t.Fatal("after `posthook service install` no sync loop is running")
	}
	// A sign-out ends the loop, and after the sign-in nothing has started it
	// again yet.
	if p, err := os.FindProcess(first); err == nil {
		_ = p.Kill()
		_ = p.Release()
	}
	if !waitFor(20*time.Second, func() bool { return loopPID(t, posthook) == 0 }) {
		t.Fatalf("the sync loop (pid %d) is still reported as running after it was ended", first)
	}

	byHand := exec.Command(bin, "sync", "--loop")
	byHand.Env = append(append([]string{}, env...), "POSTHOOK_CLOUD_ENDPOINT="+server.URL+"/staging")
	if err := byHand.Start(); err != nil {
		t.Fatalf("starting `posthook sync --loop` by hand: %v", err)
	}
	ended := make(chan struct{})
	go func() { _ = byHand.Wait(); close(ended) }()
	t.Cleanup(func() {
		_ = byHand.Process.Kill()
		<-ended
	})
	if !waitFor(20*time.Second, func() bool { return loopPID(t, posthook) == byHand.Process.Pid }) {
		out, _ := posthook("service", "status")
		t.Fatalf("the loop started by hand (pid %d) is not the one reported as running:\n%s", byHand.Process.Pid, out)
	}
	if out, _ := posthook("service", "status"); !strings.Contains(out, "someone started") {
		t.Errorf("`posthook service status` does not say that the loop running is one someone started:\n%s", out)
	}

	if out, code := posthook("sync", "--set-sync-mode", "full"); code != 0 {
		t.Fatalf("`posthook sync --set-sync-mode full` exited with %d:\n%s", code, out)
	}
	// Time for a loop the command had started to take the lock.
	time.Sleep(2 * time.Second)
	select {
	case <-ended:
		t.Fatal("`posthook sync --set-sync-mode full` ended the loop someone started by hand")
	default:
	}
	if got := loopPID(t, posthook); got != byHand.Process.Pid {
		t.Errorf("after `posthook sync --set-sync-mode full` the loop running is pid %d, want the one started by hand (%d)", got, byHand.Process.Pid)
	}
}

// promptMarker and fileContentMarker are text that must stay on the machine
// in metadata_only mode: what the engineer typed, and what is in the file.
const (
	promptMarker      = "ROLLOUT-TEST-PROMPT-TEXT"
	fileContentMarker = "ROLLOUT-TEST-FILE-CONTENT"
)

// rolloutHome is a home folder for the test, removed with some patience: a
// program that has just ended can hold a file a moment longer on Windows.
func rolloutHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("", "posthook-rollout-test-")
	if err != nil {
		t.Fatal(err)
	}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	t.Cleanup(func() {
		var err error
		for i := 0; i < 20; i++ {
			if err = os.RemoveAll(home); err == nil {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Errorf("something still holds files in the scratch home: %v", err)
	})
	for _, dir := range []string{".claude", ".posthook", filepath.Join("AppData", "Roaming")} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// rolloutEnv is this process's environment with home as the home folder and
// nothing in it that points posthook, git or an agent somewhere else. Off
// Windows it also switches on the two mechanisms Windows uses, and puts
// stand-ins for launchctl, systemctl and loginctl first on PATH; the file it
// returns lists every call to one of them.
func rolloutEnv(t *testing.T, home string) (env []string, supervisorCalls string) {
	t.Helper()
	replaced := map[string]bool{
		"HOME": true, "USERPROFILE": true, "APPDATA": true,
		"GIT_CONFIG_GLOBAL": true, "XDG_CONFIG_HOME": true, "PI_CODING_AGENT_DIR": true, "COPILOT_HOME": true,
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
	}
	path := os.Getenv("PATH")
	for _, kv := range os.Environ() {
		name := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if replaced[name] || name == "PATH" || strings.HasPrefix(name, "POSTHOOK_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"APPDATA="+filepath.Join(home, "AppData", "Roaming"),
		"GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"),
		"POSTHOOK_DASH_AUTOSTART=0",
		// A `git` that is an installed posthook's shadow passes straight
		// through: the test's commits are not that install's to record.
		"POSTHOOK_BYPASS=1",
	)
	supervisorCalls = filepath.Join(home, "supervisor-calls.txt")
	if runtime.GOOS != "windows" {
		stand := filepath.Join(home, "stand-ins")
		if err := os.MkdirAll(stand, 0o755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\necho \"$0 $*\" >> '" + supervisorCalls + "'\nexit 1\n"
		for _, name := range []string{"launchctl", "systemctl", "loginctl"} {
			if err := os.WriteFile(filepath.Join(stand, name), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		path = stand + string(os.PathListSeparator) + path
		env = append(env, "POSTHOOK_SERVICE=on-demand", "POSTHOOK_AUTO_TRACK=1")
	}
	return append(env, "PATH="+path), supervisorCalls
}

var runningLoop = regexp.MustCompile(`running \(pid (\d+)\)`)

// loopPID is the sync loop `posthook service status` reports as running, or
// 0 when it reports none.
func loopPID(t *testing.T, posthook func(...string) (string, int)) int {
	t.Helper()
	out, code := posthook("service", "status")
	if code != 0 {
		t.Fatalf("`posthook service status` exited with %d:\n%s", code, out)
	}
	m := runningLoop.FindStringSubmatch(out)
	if m == nil {
		return 0
	}
	pid, _ := strconv.Atoi(m[1])
	return pid
}

// waitFor polls done until it is true or the time is up, and says which.
func waitFor(limit time.Duration, done func() bool) bool {
	deadline := time.Now().Add(limit)
	for {
		if done() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func readOrNote(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return string(data)
}

// fakeCloud stands in for the cloud ingest endpoint and keeps what it is
// sent.
type fakeCloud struct {
	mu       sync.Mutex
	requests []cloudRequest
}

type cloudRequest struct {
	auth, mode string
	body       []byte
	tables     map[string][]map[string]any
}

func newFakeCloud() *fakeCloud { return &fakeCloud{} }

func (c *fakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/cloud/posthook/ingest" {
		http.NotFound(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var payload struct {
		Tables map[string][]map[string]any `json:"tables"`
	}
	_ = json.Unmarshal(body, &payload)
	c.mu.Lock()
	c.requests = append(c.requests, cloudRequest{
		auth: r.Header.Get("Authorization"), mode: r.Header.Get("X-Posthook-Sync-Mode"),
		body: body, tables: payload.Tables,
	})
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func (c *fakeCloud) all() []cloudRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]cloudRequest(nil), c.requests...)
}

func (c *fakeCloud) count() int { return len(c.all()) }

func (c *fakeCloud) hasTable(name string) bool {
	for _, req := range c.all() {
		if len(req.tables[name]) > 0 {
			return true
		}
	}
	return false
}

func (c *fakeCloud) hasCommit(sha string) bool {
	for _, req := range c.all() {
		for _, row := range req.tables["commits"] {
			if got, _ := row["sha"].(string); got == sha {
				return true
			}
		}
	}
	return false
}

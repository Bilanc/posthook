//go:build windows

package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows/registry"
)

// The Windows installer, from the first line to the last, the way a user
// runs it: PowerShell fetches install.ps1 and the release files over HTTP and
// installs into a home folder. Here the release is two posthook builds made
// by this test, the server is the test's own, and the home is a scratch
// folder. Then `posthook update` to the second build while the first is
// still running, and `posthook uninstall` while the second is.
//
// A team install is run the same way: it has to leave the machine syncing
// with nothing done by hand, an update has to keep it syncing and keep its
// sync mode, and an uninstall has to stop it.
//
// Nothing outside the scratch home is touched, with one exception that only
// runs on a GitHub Actions runner, a machine that is thrown away afterwards:
// the user PATH in the registry. The background sync service of a team
// install registers nothing with Windows; all there is of it is in the
// scratch home.
func TestWindowsInstaller(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary twice")
	}
	windowsPowerShell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if _, err := os.Stat(windowsPowerShell); err != nil {
		t.Skipf("no Windows PowerShell at %s", windowsPowerShell)
	}
	onThrowawayMachine := os.Getenv("GITHUB_ACTIONS") == "true"

	script, err := os.ReadFile("../../install.ps1")
	if err != nil {
		t.Fatal(err)
	}

	// The release: what GoReleaser attaches, for two versions.
	dist := t.TempDir()
	mux := http.NewServeMux()
	mux.HandleFunc("/install.ps1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(script)
	})
	// The cloud endpoint a team install syncs to.
	cloud := newFakeCloud()
	mux.Handle("/cloud/", cloud)
	mux.Handle("/", http.FileServer(http.Dir(dist)))
	server := httptest.NewServer(mux)
	defer server.Close()
	scriptURL := server.URL + "/install.ps1"

	var sums, wrongSums strings.Builder
	for _, version := range []string{"0.0.1", "0.0.2"} {
		exe := filepath.Join(t.TempDir(), "posthook.exe")
		ldflags := "-X github.com/bilanc/posthook/internal/commands.version=" + version +
			" -X github.com/bilanc/posthook/internal/commands.windowsInstallScriptURL=" + scriptURL
		if out, err := exec.Command("go", "build", "-ldflags", ldflags, "-o", exe, ".").CombinedOutput(); err != nil {
			t.Fatalf("go build: %v: %s", err, out)
		}
		binary, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		// The same build under both names, so the test does not depend on
		// which of the two this machine is.
		for _, arch := range []string{"amd64", "arm64"} {
			name := "posthook_" + version + "_windows_" + arch + ".zip"
			archive := zipOf(t, map[string][]byte{"posthook.exe": binary, "README.md": []byte("posthook\n")})
			writeFile(t, filepath.Join(dist, name), archive)
			fmt.Fprintf(&sums, "%s  %s\n", sha256Hex(archive), name)
			// A release whose checksums file does not match its archives.
			writeFile(t, filepath.Join(dist, "tampered", name), archive)
			fmt.Fprintf(&wrongSums, "%s  %s\n", strings.Repeat("0", 64), name)
		}
	}
	writeFile(t, filepath.Join(dist, "checksums.txt"), []byte(sums.String()))
	writeFile(t, filepath.Join(dist, "tampered", "checksums.txt"), []byte(wrongSums.String()))
	// The dashboard bundle is laid out as release.yml makes it: tar -C stage .
	writeFile(t, filepath.Join(dist, "posthook-dash.tar.gz"), tarGzOf(t, map[string][]byte{
		"./server.js":             []byte("// stand-in for the dashboard server\n"),
		"./.next/static/chunk.js": []byte("// stand-in\n"),
	}))
	// A release from before there were Windows builds.
	writeFile(t, filepath.Join(dist, "no-windows-build", "checksums.txt"), []byte("\n"))

	// install runs the installer in shell, as its header says to for an
	// unattended run, and returns what it printed and its exit code.
	install := func(t *testing.T, shell string, shellArgs []string, home string, env ...string) (string, int) {
		t.Helper()
		args := append([]string{"-NoLogo", "-NoProfile"}, shellArgs...)
		args = append(args, "-Command",
			"$ErrorActionPreference = 'Stop'; $LASTEXITCODE = 1; irm '"+scriptURL+"' | iex; exit $LASTEXITCODE")
		return run(t, installEnv(home, env...), shell, args...)
	}
	// Restricted is the execution policy of a Windows machine nobody has
	// configured: no script file may run. The installer has to work under it.
	restricted := []string{"-ExecutionPolicy", "Restricted"}
	release := "POSTHOOK_RELEASE_BASE_URL=" + server.URL

	t.Run("install, update while running, uninstall", func(t *testing.T) {
		home := scratchHome(t)
		binDir := filepath.Join(home, ".local", "bin")
		exe := filepath.Join(binDir, "posthook.exe")
		settings := filepath.Join(home, ".claude", "settings.json")
		env := installEnv(home)

		out, code := install(t, windowsPowerShell, restricted, home, release, "POSTHOOK_VERSION=0.0.1", "POSTHOOK_NO_MODIFY_PATH=1")
		// With -v this is the only place the output a Windows user sees can
		// be read from a machine that is not one.
		t.Logf("installer output:\n%s", out)
		if code != 0 {
			t.Fatalf("the installer exited with %d", code)
		}
		if _, err := os.Stat(exe); err != nil {
			t.Fatalf("the installer reported success and left no binary: %v\n%s", err, out)
		}
		if got, _ := run(t, env, exe, "version"); !strings.Contains(got, "posthook 0.0.1 ") {
			t.Fatalf("installed posthook reports %q, want version 0.0.1\ninstaller output:\n%s", got, out)
		}
		if !strings.Contains(out, "is not on your PATH") {
			t.Errorf("told to leave PATH alone, the installer did not say posthook is not on it:\n%s", out)
		}
		if data, err := os.ReadFile(settings); err != nil || !strings.Contains(strings.ToLower(string(data)), "posthook.exe") {
			t.Errorf("Claude Code's settings do not call posthook.exe (%v):\n%s\ninstaller output:\n%s", err, data, out)
		}
		for _, path := range []string{
			filepath.Join(home, ".posthook", "posthook.db"),
			filepath.Join(home, ".posthook", "dash", "server.js"),
			filepath.Join(home, ".posthook", "dash", ".next", "static", "chunk.js"),
		} {
			if _, err := os.Stat(path); err != nil {
				t.Errorf("after the install: %v\ninstaller output:\n%s", err, out)
			}
		}

		// Copies the user made by hand, with names close to the ones posthook
		// gives a binary it moved aside: one with a word after it, one with a
		// date. They are theirs: neither the update nor the uninstall may
		// delete them.
		backups := []string{"posthook.exe.old-manual", "posthook.exe.old-20261218"}
		for _, backup := range backups {
			writeFile(t, filepath.Join(binDir, backup), []byte("the user's own copy"))
		}

		// Something of posthook's has to be running while the binary under it
		// is replaced. On a real machine that is the spool worker: a hook
		// starts it, and it stays for two minutes after the last event.
		// (A hook command would not do. It ends itself after three seconds,
		// whatever its input does.)
		old := startWorker(t, exe, env, home)

		out, code = run(t, installEnv(home, release, "POSTHOOK_NO_MODIFY_PATH=1"), exe, "update", "--version", "0.0.2")
		t.Logf("update output:\n%s", out)
		if code != 0 {
			t.Fatalf("`posthook update` exited with %d", code)
		}
		if got, _ := run(t, env, exe, "version"); !strings.Contains(got, "posthook 0.0.2 ") {
			t.Fatalf("after the update posthook reports %q, want version 0.0.2\nupdate output:\n%s", got, out)
		}
		if !old.running() {
			t.Errorf("the update ended the worker that was running (%v)", old.err)
		}
		// The worker still runs the 0.0.1 binary, so Windows cannot have
		// deleted it: it is there under the name it was moved aside to. If it
		// is not, this test is no longer replacing a binary that is in use.
		if aside := filesStarting(binDir, "posthook.exe.posthook-old-"); len(aside) == 0 {
			t.Errorf("a worker runs the old binary, and the update left no binary moved aside")
		}
		// The worker ends, and what the update left behind to delete the old
		// binary gets to do it.
		old.stop()
		if left := waitUntilGone(binDir, "posthook.exe.posthook-old-", 45*time.Second); len(left) > 0 {
			t.Errorf("binaries moved aside by the update are still there: %v", left)
		}
		for _, backup := range backups {
			if _, err := os.Stat(filepath.Join(binDir, backup)); err != nil {
				t.Errorf("the update deleted a file of the user's that posthook did not make: %v", err)
			}
		}

		// An uninstall on a machine where an agent was used a moment ago: a
		// worker is running, from the binary that is about to be removed and
		// with the database open that is about to be deleted.
		current := startWorker(t, exe, env, home)
		out, code = run(t, env, exe, "uninstall", "--yes")
		t.Logf("uninstall output:\n%s", out)
		if code != 0 {
			t.Errorf("`posthook uninstall --yes` exited with %d", code)
		}
		if !current.endsWithin(15 * time.Second) {
			t.Errorf("the uninstall left the worker running")
		}
		if left := waitUntilGone(binDir, "posthook.exe", 45*time.Second, backups...); len(left) > 0 {
			t.Errorf("after the uninstall the binary is still there: %v\nuninstall output:\n%s", left, out)
		}
		for _, backup := range backups {
			if _, err := os.Stat(filepath.Join(binDir, backup)); err != nil {
				t.Errorf("the uninstall deleted a file of the user's that posthook did not make: %v", err)
			}
		}
		if _, err := os.Stat(filepath.Join(home, ".posthook")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after the uninstall %s is still there (%v)\nuninstall output:\n%s", filepath.Join(home, ".posthook"), err, out)
		}
		// (Not just "posthook": the scratch home has that in its name.)
		if data, _ := os.ReadFile(settings); strings.Contains(strings.ToLower(string(data)), "posthook.exe") {
			t.Errorf("after the uninstall Claude Code's settings still call posthook.exe:\n%s", data)
		}
	})

	t.Run("an update replaces posthook in a folder the user chose", func(t *testing.T) {
		home := scratchHome(t)
		custom := filepath.Join(home, "tools", "posthook")
		exe := filepath.Join(custom, "posthook.exe")
		out, code := install(t, windowsPowerShell, restricted, home, release,
			"POSTHOOK_VERSION=0.0.1", "POSTHOOK_NO_MODIFY_PATH=1", "POSTHOOK_INSTALL_DIR="+custom)
		if code != 0 {
			t.Fatalf("the installer exited with %d:\n%s", code, out)
		}
		if got, _ := run(t, installEnv(home), exe, "version"); !strings.Contains(got, "posthook 0.0.1 ") {
			t.Fatalf("posthook in the chosen folder reports %q, want version 0.0.1\ninstaller output:\n%s", got, out)
		}

		// A terminal opened later: POSTHOOK_INSTALL_DIR is no longer set.
		out, code = run(t, installEnv(home, release, "POSTHOOK_NO_MODIFY_PATH=1"), exe, "update", "--version", "0.0.2")
		t.Logf("update output:\n%s", out)
		if code != 0 {
			t.Fatalf("`posthook update` exited with %d", code)
		}
		if got, _ := run(t, installEnv(home), exe, "version"); !strings.Contains(got, "posthook 0.0.2 ") {
			t.Errorf("after the update the posthook that was run still reports %q, want version 0.0.2", got)
		}
		if stray := filepath.Join(home, ".local", "bin", "posthook.exe"); fileExists(stray) {
			t.Errorf("the update put a second posthook in the default folder: %s", stray)
		}
		// The binary the update itself ran from goes a moment after it ends.
		if left := waitUntilGone(custom, "posthook.exe.posthook-old-", 45*time.Second); len(left) > 0 {
			t.Errorf("binaries moved aside by the update are still there: %v", left)
		}
	})

	t.Run("a mirror that is not https is refused", func(t *testing.T) {
		home := scratchHome(t)
		out, code := install(t, windowsPowerShell, restricted, home,
			"POSTHOOK_RELEASE_BASE_URL=http://mirror.example.com/posthook", "POSTHOOK_VERSION=0.0.1", "POSTHOOK_NO_MODIFY_PATH=1")
		if code != 1 || !strings.Contains(out, "must be an https:// address") {
			t.Errorf("exit code %d, want 1 and a line that the address must be https:\n%s", code, out)
		}
		assertNothingInstalled(t, home)
	})

	t.Run("PowerShell 7", func(t *testing.T) {
		pwsh, err := exec.LookPath("pwsh.exe")
		if err != nil {
			t.Skip("no PowerShell 7 on this machine")
		}
		home := scratchHome(t)
		out, code := install(t, pwsh, nil, home, release, "POSTHOOK_VERSION=0.0.2", "POSTHOOK_NO_MODIFY_PATH=1")
		if code != 0 {
			t.Fatalf("the installer exited with %d:\n%s", code, out)
		}
		exe := filepath.Join(home, ".local", "bin", "posthook.exe")
		if got, _ := run(t, installEnv(home), exe, "version"); !strings.Contains(got, "posthook 0.0.2 ") {
			t.Errorf("installed posthook reports %q, want version 0.0.2\ninstaller output:\n%s", got, out)
		}
		if _, err := os.Stat(filepath.Join(home, ".posthook", "dash", "server.js")); err != nil {
			t.Errorf("the dashboard bundle was not unpacked: %v\ninstaller output:\n%s", err, out)
		}
	})

	t.Run("an archive that does not match its checksum is not installed", func(t *testing.T) {
		home := scratchHome(t)
		out, code := install(t, windowsPowerShell, restricted, home,
			"POSTHOOK_RELEASE_BASE_URL="+server.URL+"/tampered", "POSTHOOK_VERSION=0.0.1", "POSTHOOK_NO_MODIFY_PATH=1")
		if code != 1 || !strings.Contains(out, "checksum mismatch") {
			t.Errorf("exit code %d, want 1 and a checksum mismatch:\n%s", code, out)
		}
		assertNothingInstalled(t, home)
	})

	t.Run("a release with no Windows build says so", func(t *testing.T) {
		home := scratchHome(t)
		out, code := install(t, windowsPowerShell, restricted, home,
			"POSTHOOK_RELEASE_BASE_URL="+server.URL+"/no-windows-build", "POSTHOOK_VERSION=0.0.1", "POSTHOOK_NO_MODIFY_PATH=1")
		if code != 1 || !strings.Contains(out, "has no build for Windows") {
			t.Errorf("exit code %d, want 1 and a line saying the release has no build for Windows:\n%s", code, out)
		}
		assertNothingInstalled(t, home)
	})

	t.Run("the install folder is added to the user PATH once and nothing else changes", func(t *testing.T) {
		if !onThrowawayMachine {
			t.Skip("changes the user PATH in the registry; only on a GitHub Actions runner")
		}
		key, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE|registry.SET_VALUE)
		if err != nil {
			t.Fatal(err)
		}
		defer key.Close()
		original, originalType, err := key.GetStringValue("Path")
		hadPath := err == nil
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			switch {
			case !hadPath:
				_ = key.DeleteValue("Path")
			case originalType == registry.EXPAND_SZ:
				_ = key.SetExpandStringValue("Path", original)
			default:
				_ = key.SetStringValue("Path", original)
			}
		})
		// An entry with a variable in it, which must come back as written.
		before := `%USERPROFILE%\posthook-path-test`
		if original != "" {
			before = strings.TrimRight(original, ";") + ";" + before
		}
		if err := key.SetExpandStringValue("Path", before); err != nil {
			t.Fatal(err)
		}

		home := scratchHome(t)
		binDir := filepath.Join(home, ".local", "bin")
		for attempt := 1; attempt <= 2; attempt++ {
			out, code := install(t, windowsPowerShell, restricted, home, release, "POSTHOOK_VERSION=0.0.1")
			if code != 0 {
				t.Fatalf("install %d: the installer exited with %d:\n%s", attempt, code, out)
			}
			after, afterType, err := key.GetStringValue("Path")
			if err != nil {
				t.Fatal(err)
			}
			if want := before + ";" + binDir; after != want {
				t.Errorf("install %d: the user PATH is\n  %s\nwant\n  %s\ninstaller output:\n%s", attempt, after, want, out)
			}
			if afterType != registry.EXPAND_SZ {
				t.Errorf("install %d: the user PATH is stored as type %d, want %d (a value with variables)", attempt, afterType, registry.EXPAND_SZ)
			}
			if said := strings.Contains(out, "to your user PATH"); said != (attempt == 1) {
				t.Errorf("install %d: the installer said it added to PATH: %v\n%s", attempt, said, out)
			}
		}
	})

	t.Run("a team install syncs with no manual step, through an update, until the uninstall", func(t *testing.T) {
		home := scratchHome(t)
		binDir := filepath.Join(home, ".local", "bin")
		exe := filepath.Join(binDir, "posthook.exe")
		env := installEnv(home)
		posthook := func(args ...string) (string, int) {
			t.Helper()
			return run(t, env, exe, args...)
		}
		// Whatever happens, no sync loop or worker of this install is left
		// running: both hold files in the scratch home. When the test gets
		// to its end the uninstall has stopped both, and the binary is gone.
		stopped := map[int]bool{}
		stopWorker := func() {
			data, err := os.ReadFile(filepath.Join(home, ".posthook", "worker.lock"))
			if err != nil {
				return
			}
			// Once per process: the lock file keeps the id of a worker that
			// has ended, and Windows hands ids out again quickly.
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid <= 1 || stopped[pid] {
				return
			}
			stopped[pid] = true
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
				_, _ = p.Wait()
			}
		}
		t.Cleanup(func() {
			if _, err := os.Stat(exe); err != nil {
				return
			}
			run(t, env, exe, "service", "uninstall")
			stopWorker()
		})
		team := []string{"POSTHOOK_API_KEY=test-key", "POSTHOOK_CLOUD_ENDPOINT=" + server.URL + "/cloud",
			"POSTHOOK_ENGINEER_EMAIL=dev@example.com", "POSTHOOK_ENGINEER_NAME=Dev Example"}

		// The install IT pushes: a key, the org's sync mode, nobody at the
		// keyboard.
		args := append([]string{release, "POSTHOOK_VERSION=0.0.1", "POSTHOOK_NO_MODIFY_PATH=1", "POSTHOOK_CLOUD_SYNC_MODE=metadata_only"}, team...)
		out, code := install(t, windowsPowerShell, restricted, home, args...)
		t.Logf("team installer output:\n%s", out)
		if code != 0 {
			t.Fatalf("the installer exited with %d", code)
		}
		configPath := filepath.Join(home, ".posthook", "config.json")
		config, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatalf("no config after a team install: %v", err)
		}
		for _, want := range []string{server.URL + "/cloud", "test-key", "metadata_only", "dev@example.com"} {
			if !strings.Contains(string(config), want) {
				t.Errorf("config.json does not hold %q:\n%s", want, config)
			}
		}
		if strings.Contains(out, "Could not install the background sync service") {
			t.Errorf("the installer could not install the background sync service")
		}

		// Nothing was started by hand, and the machine is syncing.
		installed := loopPID(t, posthook)
		if installed == 0 {
			status, _ := posthook("service", "status")
			t.Fatalf("after a team install no sync loop is running; `posthook service status` says:\n%s\nsync.log:\n%s",
				status, readOrNote(filepath.Join(home, ".posthook", "sync.log")))
		}
		if status, _ := posthook("status"); !strings.Contains(status, "sync service: installed and running") {
			t.Errorf("`posthook status` does not show the sync service running:\n%s", status)
		}

		// `posthook update` from a terminal that still has the team install's
		// variables, with the sync mode the org had before it tightened.
		updateEnv := installEnv(home, append([]string{release, "POSTHOOK_NO_MODIFY_PATH=1", "POSTHOOK_CLOUD_SYNC_MODE=full"}, team...)...)
		out, code = run(t, updateEnv, exe, "update", "--version", "0.0.2")
		t.Logf("update output:\n%s", out)
		if code != 0 {
			t.Fatalf("`posthook update` exited with %d", code)
		}
		if got, _ := posthook("version"); !strings.Contains(got, "posthook 0.0.2 ") {
			t.Fatalf("after the update posthook reports %q, want version 0.0.2", got)
		}
		config, _ = os.ReadFile(configPath)
		if !strings.Contains(string(config), `"metadata_only"`) {
			t.Fatalf("`posthook update` with POSTHOOK_CLOUD_SYNC_MODE=full exported changed the sync mode; config.json:\n%s", config)
		}
		if !strings.Contains(out, "posthook sync --set-sync-mode full") {
			t.Errorf("the installer left the mode alone and did not say how to change it")
		}
		// The same with a variable that holds only spaces: it is not a mode,
		// and must not be written as posthook's default, full.
		blankEnv := installEnv(home, append([]string{release, "POSTHOOK_NO_MODIFY_PATH=1", "POSTHOOK_CLOUD_SYNC_MODE=  "}, team...)...)
		if out, code := run(t, blankEnv, exe, "update", "--version", "0.0.2"); code != 0 {
			t.Fatalf("`posthook update` with a blank POSTHOOK_CLOUD_SYNC_MODE exited with %d:\n%s", code, out)
		}
		if config, _ = os.ReadFile(configPath); !strings.Contains(string(config), `"metadata_only"`) {
			t.Fatalf("`posthook update` with a blank POSTHOOK_CLOUD_SYNC_MODE changed the sync mode; config.json:\n%s", config)
		}
		// The loop that was running was the 0.0.1 binary. The one running
		// now is another, and the old binary, no longer in use, is gone.
		updated := loopPID(t, posthook)
		if updated == 0 {
			t.Fatalf("after the update no sync loop is running\nsync.log:\n%s", readOrNote(filepath.Join(home, ".posthook", "sync.log")))
		}
		if updated == installed {
			t.Errorf("after the update the sync loop is still the one the old binary started (pid %d)", installed)
		}
		if left := waitUntilGone(binDir, "posthook.exe.posthook-old-", 45*time.Second); len(left) > 0 {
			t.Errorf("binaries moved aside by the update are still there, so something still runs the old one: %v", left)
		}

		// An agent is used after the update. What it produces goes out as
		// metadata only: the prompt stays on the machine.
		before := cloud.count()
		hook := exec.Command(exe, "ingest", "--agent", "claude-code")
		hook.Env = env
		hook.Dir = home
		hook.Stdin = strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"team-install","cwd":"` +
			filepath.ToSlash(home) + `","prompt":"` + promptMarker + `"}`)
		if err := hook.Run(); err != nil {
			t.Fatalf("the hook command: %v", err)
		}
		if !waitFor(90*time.Second, func() bool { return cloud.count() > before && cloud.hasTable("events") }) {
			t.Fatalf("an agent event did not reach the cloud endpoint within 90s\nsync.log:\n%s", readOrNote(filepath.Join(home, ".posthook", "sync.log")))
		}
		for i, req := range cloud.all() {
			if req.mode != "metadata_only" {
				t.Errorf("request %d went out in sync mode %q, want metadata_only", i, req.mode)
			}
			if bytes.Contains(req.body, []byte(promptMarker)) {
				t.Errorf("request %d carries the prompt text, which metadata_only keeps on the machine", i)
			}
		}

		// An update with no key in the environment, as from a terminal
		// opened later: the service is restarted on the new binary. (The
		// worker the hook started is ended first, so that the sync loop is
		// the only thing of posthook's running across this update.)
		stopWorker()
		out, code = run(t, installEnv(home, release, "POSTHOOK_NO_MODIFY_PATH=1"), exe, "update", "--version", "0.0.1")
		if code != 0 {
			t.Fatalf("`posthook update` with no key exited with %d:\n%s", code, out)
		}
		restarted := loopPID(t, posthook)
		if restarted == 0 || restarted == updated {
			t.Errorf("after an update with no key the sync loop is pid %d, was %d: it was not restarted on the new binary", restarted, updated)
		}
		if config, _ = os.ReadFile(configPath); !strings.Contains(string(config), `"metadata_only"`) || !strings.Contains(string(config), "test-key") {
			t.Errorf("an update with no key changed the sync settings:\n%s", config)
		}

		// The uninstall ends the loop, which runs the binary that is being
		// removed and holds files in the folder that is being deleted.
		out, code = posthook("uninstall", "--yes")
		t.Logf("uninstall output:\n%s", out)
		if code != 0 {
			t.Errorf("`posthook uninstall --yes` exited with %d", code)
		}
		if left := waitUntilGone(binDir, "posthook.exe", 45*time.Second); len(left) > 0 {
			t.Errorf("after the uninstall the binary is still there, so something still runs it: %v", left)
		}
		if _, err := os.Stat(filepath.Join(home, ".posthook")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after the uninstall %s is still there (%v)", filepath.Join(home, ".posthook"), err)
		}
	})

	// A device management tool (Intune, or anything that runs PowerShell in
	// the user's session) does not paste a command: it runs a script file,
	// and reads the exit code to mark the device as done or failed.
	t.Run("the script a device management tool runs, as a file", func(t *testing.T) {
		rollout := func(t *testing.T, home, script string) (string, int) {
			t.Helper()
			file := filepath.Join(t.TempDir(), "install-posthook.ps1")
			writeFile(t, file, []byte(script))
			env := installEnv(home, release, "POSTHOOK_VERSION=0.0.2", "POSTHOOK_NO_MODIFY_PATH=1",
				"POSTHOOK_CLOUD_ENDPOINT="+server.URL+"/cloud")
			return run(t, env, windowsPowerShell, "-NoLogo", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", file)
		}
		fill := func(script, url, email, syncMode string) string {
			for old, new := range map[string]string{
				"https://raw.githubusercontent.com/Bilanc/posthook/main/install.ps1": url,
				"$EngineerEmail = ''": "$EngineerEmail = '" + email + "'",
				"$SyncMode      = ''": "$SyncMode      = '" + syncMode + "'",
				"<team-key>":          "test-key",
			} {
				if !strings.Contains(script, old) {
					t.Fatalf("the rollout script has no %q to fill in", old)
				}
				script = strings.Replace(script, old, new, 1)
			}
			return script
		}

		t.Run("it installs, with the sync mode and the email it was given", func(t *testing.T) {
			home := scratchHome(t)
			exe := filepath.Join(home, ".local", "bin", "posthook.exe")
			env := installEnv(home)
			t.Cleanup(func() {
				// The sync loop holds files in the scratch home.
				if _, err := os.Stat(exe); err == nil {
					run(t, env, exe, "service", "uninstall")
				}
			})
			out, code := rollout(t, home, fill(rolloutScript, scriptURL, "mdm@example.com", "metadata_only"))
			t.Logf("rollout script output:\n%s", out)
			if code != 0 {
				t.Fatalf("the rollout script exited with %d", code)
			}
			config, err := os.ReadFile(filepath.Join(home, ".posthook", "config.json"))
			if err != nil {
				t.Fatalf("no config after the rollout script: %v", err)
			}
			for _, want := range []string{"test-key", `"metadata_only"`, "mdm@example.com"} {
				if !strings.Contains(string(config), want) {
					t.Errorf("config.json has no %s after the rollout script:\n%s", want, config)
				}
			}
			if pid := loopPID(t, func(args ...string) (string, int) { return run(t, env, exe, args...) }); pid == 0 {
				t.Errorf("after the rollout script no sync loop is running")
			}
		})

		t.Run("a download that fails is an exit code the tool can see", func(t *testing.T) {
			home := scratchHome(t)
			// No email given: the script asks Windows for the account's
			// sign-in name, which this machine may not have. That must not
			// be what decides the exit code.
			out, code := rollout(t, home, fill(rolloutScript, server.URL+"/no-such-installer.ps1", "", "full"))
			t.Logf("rollout script output:\n%s", out)
			if code == 0 {
				t.Errorf("the rollout script exited with 0 though the installer could not be downloaded")
			}
			assertNothingInstalled(t, home)
		})

		// Windows has no install link that carries the organisation's sync
		// mode, so the script has to be told. Left as it comes, it must not
		// install a machine that would send its first batch in full.
		t.Run("with no sync mode filled in it installs nothing", func(t *testing.T) {
			for _, mode := range []string{"", "metadata"} {
				home := scratchHome(t)
				out, code := rollout(t, home, fill(rolloutScript, scriptURL, "mdm@example.com", mode))
				t.Logf("rollout script output with $SyncMode = %q:\n%s", mode, out)
				if code == 0 {
					t.Errorf("the rollout script exited with 0 with $SyncMode = %q", mode)
				}
				if !strings.Contains(out, "$SyncMode") {
					t.Errorf("the rollout script does not say that $SyncMode has to be set:\n%s", out)
				}
				assertNothingInstalled(t, home)
			}
		})
	})
}

// rolloutScript is the script the MDM page of the docs gives for native
// Windows (Bilanc/docs, posthook/mdm-deployment.mdx, the Windows tab). Keep
// the two the same: this is the only place it is run.
const rolloutScript = `$TeamKey       = '<team-key>'
$SyncMode      = ''   # 'full' or 'metadata_only': your organisation's choice under Data sent to Bilanc
$EngineerEmail = ''   # leave empty to use the signed-in account's UPN

if ($SyncMode -ne 'full' -and $SyncMode -ne 'metadata_only') {
    Write-Output 'Set $SyncMode to full or metadata_only before running this script. Nothing was installed.'
    exit 1
}

if (-not $EngineerEmail) {
    $upn = whoami /upn 2>$null
    if ($LASTEXITCODE -eq 0) { $EngineerEmail = "$upn".Trim() }
}

$env:POSTHOOK_API_KEY = $TeamKey
$env:POSTHOOK_CLOUD_SYNC_MODE = $SyncMode
if ($EngineerEmail) { $env:POSTHOOK_ENGINEER_EMAIL = $EngineerEmail }

# Windows PowerShell on an older Windows 10 does not offer TLS 1.2 by itself, and GitHub accepts nothing older.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

# Download first, then run, so a failed download fails the script.
try {
    $installer = Invoke-RestMethod -Uri 'https://raw.githubusercontent.com/Bilanc/posthook/main/install.ps1'
} catch {
    Write-Output "Could not download the posthook installer: $_"
    exit 1
}
Invoke-Expression $installer
exit $LASTEXITCODE
`

// scratchHome is a home folder for one install. It is removed with some
// patience: a program that has just ended can hold a file a moment longer.
func scratchHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("", "posthook-install-test-")
	if err != nil {
		t.Fatal(err)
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
	// .claude: posthook installs a hook for each agent it finds a folder of.
	// The other two are where Windows keeps a user's settings and temporary
	// files, inside the home folder as on a real machine.
	for _, dir := range []string{".claude", filepath.Join("AppData", "Roaming"), filepath.Join("AppData", "Local", "Temp")} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// installEnv is this process's environment with home as the home folder, and
// with nothing left in it that points posthook, git or an agent's folder
// somewhere else.
func installEnv(home string, extra ...string) []string {
	replaced := map[string]bool{
		"HOME": true, "USERPROFILE": true, "APPDATA": true, "TMP": true, "TEMP": true,
		"GIT_CONFIG_GLOBAL": true, "XDG_CONFIG_HOME": true, "PI_CODING_AGENT_DIR": true, "COPILOT_HOME": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		name := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
		if replaced[name] || strings.HasPrefix(name, "POSTHOOK_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"APPDATA="+filepath.Join(home, "AppData", "Roaming"),
		// The scratch home is itself in this machine's temporary folder, and
		// `posthook uninstall` leaves a binary under the temporary folder
		// alone, taking it for a developer's build. With the temporary
		// folder inside the home, the installed binary is not under it.
		"TMP="+filepath.Join(home, "AppData", "Local", "Temp"),
		"TEMP="+filepath.Join(home, "AppData", "Local", "Temp"),
		// No dashboard server left running after the test.
		"POSTHOOK_DASH_AUTOSTART=0",
	)
	return append(env, extra...)
}

// worker is a spool worker that this test started.
type worker struct {
	cmd    *exec.Cmd
	exited chan struct{} // closed once the process has ended
	err    error         // how it ended; read it only after exited is closed
}

// startWorker starts posthook's spool worker and returns once it is up:
// when it holds its lock, which is when its process id is in the lock file.
// --managed takes away the two minutes after which a worker with nothing to
// do ends itself, so that only this test or posthook ends it. The worker is
// stopped when the test is over, if it is still running then.
func startWorker(t *testing.T, exe string, env []string, home string) *worker {
	t.Helper()
	cmd := exec.Command(exe, "worker", "--managed")
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w := &worker{cmd: cmd, exited: make(chan struct{})}
	go func() {
		w.err = cmd.Wait()
		close(w.exited)
	}()
	t.Cleanup(w.stop)

	lock := filepath.Join(home, ".posthook", "worker.lock")
	pid := strconv.Itoa(cmd.Process.Pid)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if data, _ := os.ReadFile(lock); strings.TrimSpace(string(data)) == pid {
			return w
		}
		if !w.running() {
			t.Fatalf("the worker ended as soon as it was started (%v)", w.err)
		}
		if time.Now().After(deadline) {
			data, err := os.ReadFile(lock)
			t.Fatalf("the worker (pid %s) did not take its lock within 30s; %s holds %q (%v)", pid, lock, data, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (w *worker) running() bool {
	select {
	case <-w.exited:
		return false
	default:
		return true
	}
}

// endsWithin reports whether the worker has ended, waiting up to wait for it.
func (w *worker) endsWithin(wait time.Duration) bool {
	select {
	case <-w.exited:
		return true
	case <-time.After(wait):
		return false
	}
}

// stop ends the worker, if it is still running, and waits for it to be gone.
func (w *worker) stop() {
	_ = w.cmd.Process.Kill()
	<-w.exited
}

// filesStarting lists the files in dir whose name starts with prefix,
// whatever the case of the letters, leaving out the ones named in except.
func filesStarting(dir, prefix string, except ...string) []string {
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !strings.HasPrefix(strings.ToLower(e.Name()), prefix) {
			continue
		}
		excepted := false
		for _, name := range except {
			excepted = excepted || strings.EqualFold(e.Name(), name)
		}
		if !excepted {
			names = append(names, e.Name())
		}
	}
	return names
}

// waitUntilGone waits for dir to hold no file whose name starts with prefix,
// other than the ones named in except, and returns the ones still there when
// the wait is over.
func waitUntilGone(dir, prefix string, wait time.Duration, except ...string) []string {
	deadline := time.Now().Add(wait)
	for {
		left := filesStarting(dir, prefix, except...)
		if len(left) == 0 || time.Now().After(deadline) {
			return left
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func assertNothingInstalled(t *testing.T, home string) {
	t.Helper()
	for _, path := range []string{
		filepath.Join(home, ".local", "bin", "posthook.exe"),
		filepath.Join(home, ".posthook"),
		filepath.Join(home, ".claude", "settings.json"),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists after an install that failed (%v)", path, err)
		}
	}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func zipOf(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, data := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tarGzOf(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	w := tar.NewWriter(gz)
	for name, data := range files {
		if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

package commands

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bilanc/posthook/internal/ingest"
	"github.com/bilanc/posthook/internal/installers"
	"github.com/bilanc/posthook/internal/store"
	"github.com/bilanc/posthook/internal/wslpath"
)

// TestWSLHookIngestHelper is not a test. The self-test below needs a posthook
// binary at the end of the forwarding command; this is the test binary acting
// as `posthook ingest --agent github-copilot`, with the real hook code.
func TestWSLHookIngestHelper(t *testing.T) {
	if os.Getenv("POSTHOOK_TEST_ACT_AS_INGEST") != "1" {
		t.Skip("helper process for TestWSLHookSelfTest")
	}
	if err := ingest.SpoolAgentEvent("github-copilot"); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// wslStandIns puts a powershell.exe and a wsl.exe on PATH that do the one
// thing the real ones do for a hook: run the line, drop wsl.exe's own
// arguments, start the Linux program with stdin passed through. The hook's
// PowerShell line, with its single-quoted words, reads the same in sh. It
// returns a posthook that is the test binary running the real hook code, or
// with corrupt set, one that sees a damaged copy of the event.
func wslStandIns(t *testing.T, corrupt bool) (posthook string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stand-ins are sh scripts")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeScript(t, filepath.Join(bin, "powershell.exe"), "shift 3\nexec sh -c \"$1\"\n")
	feed := ""
	if corrupt {
		// What a pipe that re-encodes text would do to it.
		feed = "sed 's/é/?/g' | "
	}
	writeScript(t, filepath.Join(bin, "wsl.exe"), "while [ \"$1\" != \"-e\" ]; do shift; done\nshift\n"+feed+"\"$@\"\n")
	posthook = filepath.Join(bin, "tools dir", "posthook")
	writeScript(t, posthook, "POSTHOOK_TEST_ACT_AS_INGEST=1 exec '"+self+"' -test.run='^TestWSLHookIngestHelper$'\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return posthook
}

func isolateWSLHooks(t *testing.T) (home, winHome string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("POSTHOOK_BIN", "")
	t.Setenv("POSTHOOK_WINDOWS_HOME", "")
	t.Setenv("POSTHOOK_BYPASS", "1")
	// store.Open caches one handle per process. Drop whatever an earlier
	// test opened, so a repository registered here lands under this HOME.
	_ = store.Close()
	t.Cleanup(func() { _ = store.Close() })
	return home, t.TempDir()
}

func gitInit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return dir
}

func TestWSLHooksOnlyInsideWSL(t *testing.T) {
	if _, ok := wslpath.Detect(); ok {
		t.Skip("this machine is WSL")
	}
	isolateWSLHooks(t)
	if err := runWSLHooks(wslHooksOptions{}); err != errNotWSL {
		t.Errorf("outside WSL: err = %v, want errNotWSL", err)
	}
}

// The whole self-test, command to hook and back: install the hook, run its
// own PowerShell line, have the real hook code receive the event and write
// down what it saw, compare.
func TestWSLHookSelfTest(t *testing.T) {
	home, winHome := isolateWSLHooks(t)
	posthook := wslStandIns(t, false)
	env := wslpath.Env{Distro: "Ubuntu"}
	bridge := installers.WSLBridge{Distro: "Ubuntu", User: "me", Binary: posthook}

	for name, o := range map[string]wslHooksOptions{
		"the Windows user's hook file": {windowsHome: winHome},
		"a repository's hook file":     {repo: gitInit(t)},
	} {
		t.Run(name, func(t *testing.T) {
			target, err := o.target(env)
			if err != nil {
				t.Fatal(err)
			}
			if err := testWSLHook(env, target); err == nil {
				t.Fatal("a hook that is not installed cannot pass its test")
			}
			if _, err := target.install(bridge); err != nil {
				t.Fatal(err)
			}
			if err := testWSLHook(env, target); err != nil {
				t.Fatalf("self-test of an installed hook: %v", err)
			}
			// A self-test is not an event: nothing is queued for the worker,
			// and its report is cleared away.
			if entries, _ := os.ReadDir(filepath.Join(home, ".posthook", "spool")); len(entries) != 0 {
				t.Errorf("the self-test queued %d event(s)", len(entries))
			}
			if entries, _ := os.ReadDir(ingest.SelfTestDir()); len(entries) != 0 {
				t.Errorf("the self-test left %d report(s) behind", len(entries))
			}
			if _, err := target.uninstall(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(target.path); !os.IsNotExist(err) {
				t.Errorf("hook file still there after removal: %v", err)
			}
		})
	}
}

func TestWSLHookSelfTestCatchesADamagedEvent(t *testing.T) {
	_, winHome := isolateWSLHooks(t)
	posthook := wslStandIns(t, true)
	env := wslpath.Env{Distro: "Ubuntu"}
	target, err := wslHooksOptions{windowsHome: winHome}.target(env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.install(installers.WSLBridge{Distro: "Ubuntu", User: "me", Binary: posthook}); err != nil {
		t.Fatal(err)
	}
	err = testWSLHook(env, target)
	if err == nil || !strings.Contains(err.Error(), "altered") {
		t.Errorf("err = %v, want the altered-event failure", err)
	}
}

func TestWSLHookSelfTestCatchesAHookThatGoesNowhere(t *testing.T) {
	_, winHome := isolateWSLHooks(t)
	wslStandIns(t, false)
	env := wslpath.Env{Distro: "Ubuntu"}
	target, err := wslHooksOptions{windowsHome: winHome}.target(env)
	if err != nil {
		t.Fatal(err)
	}
	// posthook has moved since the hook was written.
	gone := filepath.Join(t.TempDir(), "posthook")
	if _, err := target.install(installers.WSLBridge{Distro: "Ubuntu", User: "me", Binary: gone}); err != nil {
		t.Fatal(err)
	}
	err = testWSLHook(env, target)
	if err == nil || !strings.Contains(err.Error(), "did not reach") {
		t.Errorf("err = %v, want the did-not-reach failure", err)
	}
}

func TestWSLBridgeInitLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The profile directory is checked as a path inside the distribution,
		// which a temporary directory on Windows itself can never be.
		t.Skip("WSL-side behaviour; nothing to check on Windows itself")
	}
	_, winHome := isolateWSLHooks(t)
	env := wslpath.Env{Distro: "Ubuntu"}
	t.Setenv("POSTHOOK_WINDOWS_HOME", winHome)
	path := installers.CopilotWSLBridgePath(winHome)

	// No Copilot on the Windows side: init leaves it alone.
	if line := wslBridgeInitLine(env, "/home/me/.local/bin/posthook"); !strings.Contains(line, "not detected") {
		t.Errorf("line = %q, want a skip", line)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("init wrote a Windows-side hook with no Copilot there: %v", err)
	}

	// The JetBrains plugin has been used there.
	if err := os.MkdirAll(filepath.Join(winHome, "AppData", "Local", "github-copilot"), 0o755); err != nil {
		t.Fatal(err)
	}
	if line := wslBridgeInitLine(env, "/home/me/.local/bin/posthook"); !strings.Contains(line, "hooks installed") {
		t.Errorf("line = %q, want an install", line)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "-d 'Ubuntu'") || !strings.Contains(string(data), "/home/me/.local/bin/posthook") {
		t.Errorf("hook file does not forward into this distribution:\n%s", data)
	}

	// A Windows side that cannot be reached is a skipped line, never a
	// failed init.
	t.Setenv("POSTHOOK_WINDOWS_HOME", filepath.Join(winHome, "nope"))
	if line := wslBridgeInitLine(env, "/home/me/.local/bin/posthook"); !strings.Contains(line, "skipped") {
		t.Errorf("line = %q, want a skip", line)
	}
}

// `posthook uninstall` sweeps the repositories the store knows. A repository
// posthook has seen nothing else of, no commit and no agent event, has to be
// known from installing the hook alone, or its hook file is left behind
// pointing at a binary that is gone.
func TestWSLHooksRepoIsFoundByUninstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("WSL-side behaviour; nothing to check on Windows itself")
	}
	isolateWSLHooks(t)
	o := wslHooksOptions{repo: gitInit(t)}
	target, err := o.target(wslpath.Env{Distro: "Ubuntu"})
	if err != nil {
		t.Fatal(err)
	}
	bridge := installers.WSLBridge{Distro: "Ubuntu", User: "me", Binary: "/home/me/.local/bin/posthook"}
	if _, err := target.install(bridge); err != nil {
		t.Fatal(err)
	}

	repos, err := knownRepos()
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 || repos[0] != target.startDir {
		t.Fatalf("repositories uninstall would sweep = %v, want only %s", repos, target.startDir)
	}
	if n := sweepCopilotRepoHooks(repos); n != 1 {
		t.Errorf("removed from %d repositories, want 1", n)
	}
	if _, err := os.Stat(target.path); !os.IsNotExist(err) {
		t.Errorf("hook file still there after the sweep: %v", err)
	}
}

func TestSweepCopilotRepoHooks(t *testing.T) {
	isolateWSLHooks(t)
	bridge := installers.WSLBridge{Distro: "Ubuntu", User: "me", Binary: "/home/me/.local/bin/posthook"}
	withHook, without, theirs := gitInit(t), gitInit(t), gitInit(t)
	if _, err := installers.InstallCopilotRepoHooks(withHook, bridge); err != nil {
		t.Fatal(err)
	}
	// A hook file of the same name that has nothing to do with posthook.
	theirFile := installers.CopilotRepoHooksPath(theirs)
	if err := os.MkdirAll(filepath.Dir(theirFile), 0o755); err != nil {
		t.Fatal(err)
	}
	const theirHook = `{"version":1,"hooks":{"postToolUse":[{"type":"command","bash":"./lint.sh"}]}}`
	if err := os.WriteFile(theirFile, []byte(theirHook), 0o644); err != nil {
		t.Fatal(err)
	}

	if n := sweepCopilotRepoHooks([]string{withHook, without, theirs}); n != 1 {
		t.Errorf("removed from %d repositories, want 1", n)
	}
	if _, err := os.Stat(installers.CopilotRepoHooksPath(withHook)); !os.IsNotExist(err) {
		t.Errorf("posthook's hook file is still there: %v", err)
	}
	if data, _ := os.ReadFile(theirFile); string(data) != theirHook {
		t.Errorf("someone else's hook file changed: %s", data)
	}
}

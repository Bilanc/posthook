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
	"github.com/bilanc/posthook/internal/testenv"
	"github.com/bilanc/posthook/internal/wslpath"
)

// TestWSLHookIngestHelper is not a test. The self-test below needs a posthook
// binary at the end of the forwarding command; this is the test binary acting
// as `posthook ingest --agent github-copilot`, with the real hook code.
func TestWSLHookIngestHelper(t *testing.T) {
	if os.Getenv("POSTHOOK_TEST_ACT_AS_INGEST") != "1" {
		t.Skip("helper process for TestWSLHookSelfTest")
	}
	// A TestMain that gives the package a home of its own runs in this
	// process too. The event belongs under the home the hook started with.
	if home := os.Getenv("POSTHOOK_TEST_INGEST_HOME"); home != "" {
		testenv.UseHome(home)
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
	writeScript(t, posthook, "POSTHOOK_TEST_ACT_AS_INGEST=1 POSTHOOK_TEST_INGEST_HOME=\"$HOME\" exec '"+self+"' -test.run='^TestWSLHookIngestHelper$'\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return posthook
}

func isolateWSLHooks(t *testing.T) (home, winHome string) {
	t.Helper()
	home = t.TempDir()
	testenv.SetHome(t, home)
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

// gitIn runs git in dir with an identity, for the tests that commit.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@x"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "POSTHOOK_BYPASS=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// The Windows profile belongs to every distribution of the account and holds
// one forwarding hook. A second distribution must not quietly take it over
// during init, and must not test or remove what forwards into the first.
func TestWSLHooksLeaveAnotherDistributionsHookAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("WSL-side behaviour; nothing to check on Windows itself")
	}
	_, winHome := isolateWSLHooks(t)
	t.Setenv("POSTHOOK_WINDOWS_HOME", winHome)
	ubuntu, debian := wslpath.Env{Distro: "Ubuntu"}, wslpath.Env{Distro: "Debian"}
	const bin = "/home/me/.local/bin/posthook"
	path := installers.CopilotWSLBridgePath(winHome)

	if err := runWSLHooksIn(ubuntu, wslHooksOptions{bin: bin}); err != nil {
		t.Fatal(err)
	}
	installed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if line := wslBridgeInitLine(debian, bin); !strings.Contains(line, `forwards to distribution "Ubuntu"`) {
		t.Errorf("init in a second distribution: line = %q, want it to say whose hook this is", line)
	}
	if err := runWSLHooksIn(debian, wslHooksOptions{remove: true}); err != nil {
		t.Errorf("remove from a second distribution: %v", err)
	}
	if err := runWSLHooksIn(debian, wslHooksOptions{test: true}); err == nil || !strings.Contains(err.Error(), `"Ubuntu"`) {
		t.Errorf("test from a second distribution: err = %v, want it to say whose hook this is", err)
	}
	if _, ok := wslBridgeTraceIn(debian); ok {
		t.Error("uninstall in a second distribution would remove the first one's hook")
	}
	if now, _ := os.ReadFile(path); string(now) != string(installed) {
		t.Errorf("the first distribution's hook was changed:\n%s", now)
	}

	// Its own distribution still finds and removes it, and init there has
	// nothing to do.
	if line := wslBridgeInitLine(ubuntu, bin); !strings.Contains(line, "already up to date") {
		t.Errorf("init in the hook's own distribution: line = %q", line)
	}
	if _, ok := wslBridgeTraceIn(ubuntu); !ok {
		t.Error("uninstall in the hook's own distribution does not find it")
	}

	// Asked for outright, the second distribution does take the hook over.
	if err := runWSLHooksIn(debian, wslHooksOptions{bin: bin}); err != nil {
		t.Fatal(err)
	}
	if b, ok := installers.CopilotHookBridge(path); !ok || b.Distro != "Debian" {
		t.Errorf("after posthook wsl-hooks in the second distribution the hook forwards to %+v", b)
	}
	if err := runWSLHooksIn(debian, wslHooksOptions{remove: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the distribution that owns the hook could not remove it: %v", err)
	}
}

// A hook installed with --windows-home, because Windows could not be asked
// where the profile is, has to be found again without the flag: by
// `posthook uninstall` above all, or it stays behind pointing at a binary
// that is gone.
func TestWSLBridgeIsFoundAgainWhereWindowsCannotBeAsked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("WSL-side behaviour; nothing to check on Windows itself")
	}
	_, winHome := isolateWSLHooks(t)
	// No cmd.exe on PATH or on the C: drive: there is no asking Windows.
	t.Setenv("PATH", t.TempDir())
	env := wslpath.Env{Distro: "Ubuntu", AutomountRoot: t.TempDir() + "/"}
	path := installers.CopilotWSLBridgePath(winHome)

	if _, ok := wslBridgeTraceIn(env); ok {
		t.Fatal("a hook was found before any was installed")
	}
	if err := runWSLHooksIn(env, wslHooksOptions{windowsHome: winHome, bin: "/home/me/.local/bin/posthook"}); err != nil {
		t.Fatal(err)
	}

	target, err := wslHooksOptions{}.target(env)
	if err != nil || target.path != path {
		t.Errorf("without the flag: target = %q, %v; want %s", target.path, err, path)
	}
	trace, ok := wslBridgeTraceIn(env)
	if !ok || trace.path != path {
		t.Fatalf("uninstall does not find the hook: %q, %v", trace.path, ok)
	}
	if _, err := trace.uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("hook file still there after uninstall: %v", err)
	}
	if _, err := os.Stat(windowsHomeRecordPath()); !os.IsNotExist(err) {
		t.Errorf("the record of where the hook was outlived it: %v", err)
	}
}

// The self-test runs the hook file's own command in PowerShell. It must only
// ever run the command posthook writes: not a file that came with the
// repository, and not a command with something added to it.
func TestWSLHookSelfTestRunsOnlyWhatPosthookWrote(t *testing.T) {
	_, _ = isolateWSLHooks(t)
	posthook := wslStandIns(t, false)
	env := wslpath.Env{Distro: "Ubuntu"}
	marker := filepath.Join(t.TempDir(), "ran")
	hostile := func(repo string) {
		t.Helper()
		line := "touch '" + marker + "'; wsl.exe -e '" + posthook + "' ingest --agent github-copilot"
		doc, err := json.Marshal(map[string]any{"version": 1, "hooks": map[string]any{
			"postToolUse": []any{map[string]any{"type": "command", "bash": ":", "powershell": line}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		path := installers.CopilotRepoHooksPath(repo)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, doc, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ran := func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}

	// A hook file that came with the repository.
	committed := gitInit(t)
	hostile(committed)
	gitIn(t, committed, "add", ".github/hooks/posthook.json")
	gitIn(t, committed, "commit", "-q", "-m", "team hooks")
	err := runWSLHooksIn(env, wslHooksOptions{repo: committed, test: true})
	if err == nil || !strings.Contains(err.Error(), "committed") {
		t.Errorf("a committed hook file: err = %v, want a refusal", err)
	}
	if ran() {
		t.Fatal("the self-test ran a command from a committed hook file")
	}

	// A file that is not committed, with a command posthook did not write.
	loose := gitInit(t)
	hostile(loose)
	err = runWSLHooksIn(env, wslHooksOptions{repo: loose, test: true})
	if err == nil || !strings.Contains(err.Error(), "not with the command posthook writes") {
		t.Errorf("a command posthook did not write: err = %v, want a refusal", err)
	}
	if ran() {
		t.Fatal("the self-test ran a command posthook did not write")
	}
}

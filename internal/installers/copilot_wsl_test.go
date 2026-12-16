package installers

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/bilanc/posthook/internal/wslpath"
)

// linuxPathsOnly skips a test that stands on Linux path rules or a POSIX
// shell: what it checks only ever runs inside WSL.
func linuxPathsOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("WSL-side behaviour; nothing to check on Windows itself")
	}
}

var testBridge = WSLBridge{Distro: "Ubuntu", User: "me", Binary: "/home/me/.local/bin/posthook"}

func TestWSLBridgeCommands(t *testing.T) {
	if got, want := testBridge.Command(), "wsl.exe -d Ubuntu -u me -e /home/me/.local/bin/posthook ingest --agent github-copilot"; got != want {
		t.Errorf("Command() = %q\n want %q", got, want)
	}
	if got, want := testBridge.PowerShell(), "wsl.exe -d 'Ubuntu' -u 'me' -e '/home/me/.local/bin/posthook' ingest --agent github-copilot"; got != want {
		t.Errorf("PowerShell() = %q\n want %q", got, want)
	}
	// Both are recognised as posthook's, so a reinstall refreshes them in
	// place and uninstall finds them.
	for _, cmd := range []string{testBridge.Command(), testBridge.PowerShell()} {
		if !IsPosthookCommand(cmd, copilotAgentSlug) {
			t.Errorf("not recognised as posthook's command: %s", cmd)
		}
	}
}

func TestWSLBridgeCommandLeavesOutWhatIsNotKnown(t *testing.T) {
	b := WSLBridge{Binary: "/usr/local/bin/posthook"}
	if got, want := b.Command(), "wsl.exe -e /usr/local/bin/posthook ingest --agent github-copilot"; got != want {
		t.Errorf("Command() = %q, want %q", got, want)
	}
	if got, want := b.PowerShell(), "wsl.exe -e '/usr/local/bin/posthook' ingest --agent github-copilot"; got != want {
		t.Errorf("PowerShell() = %q, want %q", got, want)
	}
}

func TestWSLBridgeQuotesNamesAShellWouldSplit(t *testing.T) {
	b := WSLBridge{Distro: "Ubuntu-22.04", User: "o'neil", Binary: "/home/o'neil/my tools/posthook"}
	if got, want := b.PowerShell(), "wsl.exe -d 'Ubuntu-22.04' -u 'o''neil' -e '/home/o''neil/my tools/posthook' ingest --agent github-copilot"; got != want {
		t.Errorf("PowerShell() = %q\n want %q", got, want)
	}
	if !IsPosthookCommand(b.PowerShell(), copilotAgentSlug) {
		t.Error("a quoted binary path should still be recognised as posthook's command")
	}
}

// The plain command, run by a real sh, hands wsl.exe exactly the words meant:
// a path with a space or a quote stays one argument.
func TestWSLBridgeCommandSurvivesSh(t *testing.T) {
	linuxPathsOnly(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	dir := t.TempDir()
	// A stand-in wsl.exe that prints each argument on its own line.
	fake := filepath.Join(dir, "wsl.exe")
	mustWrite(t, fake, "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n")
	if err := os.Chmod(fake, 0o755); err != nil {
		t.Fatal(err)
	}
	b := WSLBridge{Distro: "Ubuntu-22.04", User: "o'neil", Binary: "/home/o'neil/my tools/posthook"}
	cmd := exec.Command(sh, "-c", b.Command())
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh: %v", err)
	}
	got := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	want := []string{"-d", "Ubuntu-22.04", "-u", "o'neil", "-e", "/home/o'neil/my tools/posthook", "ingest", "--agent", "github-copilot"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("wsl.exe received %q\n want %q", got, want)
	}
}

func TestInstallCopilotWSLBridge(t *testing.T) {
	isolate(t)
	winHome := t.TempDir()
	res, err := InstallCopilotWSLBridge(winHome, testBridge)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(winHome, ".copilot", "hooks", "posthook-wsl.json")
	if !res.Changed || res.Path != path {
		t.Fatalf("result = %+v, want a write to %s", res, path)
	}
	got := readJSON(t, path)
	if v, _ := got["version"].(float64); v != 1 {
		t.Errorf("version = %v, want 1", got["version"])
	}
	hooks, _ := got["hooks"].(map[string]any)
	// The camelCase names JetBrains documents, and never preToolUse, where a
	// failing hook denies the tool call.
	if len(hooks) != 2 || hooks["postToolUse"] == nil || hooks["userPromptSubmitted"] == nil {
		t.Fatalf("registered events = %v, want postToolUse and userPromptSubmitted", hooks)
	}
	for _, hookType := range copilotBridgeHookTypes {
		entries := copilotEntries(t, got, hookType)
		if len(entries) != 1 {
			t.Fatalf("%s: %d entries, want 1", hookType, len(entries))
		}
		e := entries[0]
		if e["type"] != "command" || e["command"] != testBridge.Command() || e["powershell"] != testBridge.PowerShell() {
			t.Errorf("%s: entry = %v", hookType, e)
		}
		if _, has := e["bash"]; has {
			t.Errorf("%s: the Windows user's file needs no bash line: %v", hookType, e)
		}
		if ts, _ := e["timeoutSec"].(float64); ts != copilotHookTimeoutSec {
			t.Errorf("%s: timeoutSec = %v", hookType, e["timeoutSec"])
		}
	}

	if line, ok := CopilotHookPowerShell(path); !ok || line != testBridge.PowerShell() {
		t.Errorf("CopilotHookPowerShell = %q, %v", line, ok)
	}

	again, err := InstallCopilotWSLBridge(winHome, testBridge)
	if err != nil {
		t.Fatal(err)
	}
	if again.Changed {
		t.Error("second install should be a no-op")
	}

	// posthook moved, or the distribution was renamed: the entry is replaced,
	// not added to.
	moved := WSLBridge{Distro: "Work", User: "me", Binary: "/usr/local/bin/posthook"}
	if _, err := InstallCopilotWSLBridge(winHome, moved); err != nil {
		t.Fatal(err)
	}
	got = readJSON(t, path)
	for _, hookType := range copilotBridgeHookTypes {
		entries := copilotEntries(t, got, hookType)
		if len(entries) != 1 || entries[0]["powershell"] != moved.PowerShell() {
			t.Errorf("%s after a move: %v", hookType, entries)
		}
	}

	un, err := UninstallCopilotWSLBridge(winHome)
	if err != nil {
		t.Fatal(err)
	}
	if !un.Changed {
		t.Error("uninstall should report a change")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the file posthook created should be gone: %v", err)
	}
	if _, ok := CopilotHookPowerShell(path); ok {
		t.Error("no hook should be found once it is removed")
	}
}

func TestInstallCopilotWSLBridgeNeedsABinary(t *testing.T) {
	isolate(t)
	if _, err := InstallCopilotWSLBridge(t.TempDir(), WSLBridge{Distro: "Ubuntu"}); err == nil {
		t.Error("expected an error with no binary path to forward to")
	}
}

func TestUninstallCopilotWSLBridgeKeepsWhatTheUserAdded(t *testing.T) {
	isolate(t)
	winHome := t.TempDir()
	path := CopilotWSLBridgePath(winHome)
	mustWrite(t, path, `{"version":1,"hooks":{"postToolUse":[{"type":"command","powershell":"Write-Output mine"}]}}`)
	if _, err := InstallCopilotWSLBridge(winHome, testBridge); err != nil {
		t.Fatal(err)
	}
	if n := len(copilotEntries(t, readJSON(t, path), "postToolUse")); n != 2 {
		t.Fatalf("postToolUse entries after install = %d, want the user's and ours", n)
	}
	if _, err := UninstallCopilotWSLBridge(winHome); err != nil {
		t.Fatal(err)
	}
	got := readJSON(t, path)
	entries := copilotEntries(t, got, "postToolUse")
	if len(entries) != 1 || entries[0]["powershell"] != "Write-Output mine" {
		t.Errorf("postToolUse after uninstall = %v, want only the user's entry", entries)
	}
	if hooks, _ := got["hooks"].(map[string]any); hooks["userPromptSubmitted"] != nil {
		t.Errorf("the event only posthook used should be gone: %v", hooks)
	}
}

// `posthook wsl-hooks` creates .copilot on a Windows side that has no Copilot
// CLI. Removing the hook has to take the empty directories with it, or the
// next `posthook init` finds Copilot there from posthook's own leftover.
func TestUninstallCopilotWSLBridgeLeavesNoEmptyDirectories(t *testing.T) {
	isolate(t)
	winHome := t.TempDir()
	copilotDir := filepath.Join(winHome, ".copilot")
	if _, err := InstallCopilotWSLBridge(winHome, testBridge); err != nil {
		t.Fatal(err)
	}
	if _, err := UninstallCopilotWSLBridge(winHome); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(copilotDir); !os.IsNotExist(err) {
		t.Errorf(".copilot, which only posthook wrote into, is still there: %v", err)
	}
	if DetectCopilotOnWindows(winHome) {
		t.Error("Copilot is detected from what an uninstall left behind")
	}

	// Copilot CLI's own files, and someone else's hook file, stay where
	// they are.
	otherHook := filepath.Join(copilotDir, "hooks", "lint.json")
	mustWrite(t, otherHook, `{"version":1}`)
	if _, err := InstallCopilotWSLBridge(winHome, testBridge); err != nil {
		t.Fatal(err)
	}
	if _, err := UninstallCopilotWSLBridge(winHome); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(otherHook); err != nil {
		t.Errorf("another hook file went with posthook's: %v", err)
	}
	if err := os.Remove(otherHook); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(copilotDir, "config.json")
	mustWrite(t, config, `{}`)
	if _, err := InstallCopilotWSLBridge(winHome, testBridge); err != nil {
		t.Fatal(err)
	}
	if _, err := UninstallCopilotWSLBridge(winHome); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(config); err != nil {
		t.Errorf("Copilot CLI's own file went with the hook: %v", err)
	}
	if _, err := os.Stat(filepath.Join(copilotDir, "hooks")); !os.IsNotExist(err) {
		t.Errorf("the empty hooks directory is still there: %v", err)
	}
}

func TestDetectCopilotOnWindows(t *testing.T) {
	winHome := t.TempDir()
	if DetectCopilotOnWindows(winHome) {
		t.Error("an empty profile has no Copilot")
	}
	if err := os.MkdirAll(filepath.Join(winHome, "AppData", "Local", "github-copilot"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !DetectCopilotOnWindows(winHome) {
		t.Error("the JetBrains plugin's directory should count")
	}
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, ".copilot"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !DetectCopilotOnWindows(other) {
		t.Error("Copilot CLI's directory should count")
	}

	// VS Code alone: it is Copilot Chat's own directory that counts, in the
	// stable build or Insiders, not the editor being installed.
	for _, product := range []string{"Code", "Code - Insiders"} {
		vscode := t.TempDir()
		userDir := filepath.Join(vscode, "AppData", "Roaming", product, "User")
		if err := os.MkdirAll(filepath.Join(userDir, "globalStorage"), 0o755); err != nil {
			t.Fatal(err)
		}
		if DetectCopilotOnWindows(vscode) {
			t.Errorf("%s with no Copilot Chat should not count", product)
		}
		if err := os.MkdirAll(filepath.Join(userDir, "globalStorage", "github.copilot-chat"), 0o755); err != nil {
			t.Fatal(err)
		}
		if !DetectCopilotOnWindows(vscode) {
			t.Errorf("Copilot Chat's directory in %s should count", product)
		}
	}
}

// --- A repository's .github/hooks --------------------------------------------

func TestInstallCopilotRepoHooks(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	mustWrite(t, exclude, "# a line of the user's\n*.swp\n")

	res, err := InstallCopilotRepoHooks(repo, testBridge)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo, ".github", "hooks", "posthook.json")
	if !res.Changed || res.Path != path {
		t.Fatalf("result = %+v, want a write to %s", res, path)
	}
	got := readJSON(t, path)
	for _, hookType := range copilotBridgeHookTypes {
		entries := copilotEntries(t, got, hookType)
		if len(entries) != 1 {
			t.Fatalf("%s: %d entries, want 1", hookType, len(entries))
		}
		e := entries[0]
		// Copilot inside the distribution reads this file too and already
		// reports through ~/.copilot/hooks, so its side must do nothing.
		if e["bash"] != ":" {
			t.Errorf("%s: bash = %v, want a no-op", hookType, e["bash"])
		}
		if _, has := e["command"]; has {
			t.Errorf("%s: a command line would be copied to bash: %v", hookType, e)
		}
		// The repository's file says that it is one, so one tool call that
		// reaches posthook through both hook files is told from two calls.
		if e["powershell"] != testBridge.PowerShell()+" --via repo" {
			t.Errorf("%s: powershell = %v", hookType, e["powershell"])
		}
	}

	// The file is this machine's: git must not offer it for commit.
	if status := git(t, repo, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Errorf("git status shows the hook file:\n%s", status)
	}

	again, err := InstallCopilotRepoHooks(repo, testBridge)
	if err != nil {
		t.Fatal(err)
	}
	if again.Changed {
		t.Error("second install should be a no-op")
	}
	if n := strings.Count(readFile(t, exclude), copilotExcludeLine); n != 1 {
		t.Errorf("exclude line written %d times, want once", n)
	}

	un, err := UninstallCopilotRepoHooks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !un.Changed {
		t.Error("uninstall should report a change")
	}
	if _, err := os.Stat(filepath.Join(repo, ".github")); !os.IsNotExist(err) {
		t.Errorf("the directories posthook created should be gone: %v", err)
	}
	if got, want := readFile(t, exclude), "# a line of the user's\n*.swp\n"; got != want {
		t.Errorf("exclude after uninstall = %q, want it as the user had it: %q", got, want)
	}
}

func TestUninstallCopilotRepoHooksKeepsOtherHookFiles(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	theirs := filepath.Join(repo, ".github", "hooks", "team.json")
	mustWrite(t, theirs, `{"version":1,"hooks":{}}`)
	if _, err := InstallCopilotRepoHooks(repo, testBridge); err != nil {
		t.Fatal(err)
	}
	if _, err := UninstallCopilotRepoHooks(repo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Errorf("another hook file in the directory was disturbed: %v", err)
	}
	if _, err := os.Stat(CopilotRepoHooksPath(repo)); !os.IsNotExist(err) {
		t.Errorf("posthook's file should be gone: %v", err)
	}
}

// A hook file that was in the repository before posthook, not committed, is
// the user's: posthook merges into it and hides it for as long as its own
// entries are there. Once they are out, git has to show the file again.
func TestUninstallCopilotRepoHooksStopsHidingAFileThatWasThere(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	path := CopilotRepoHooksPath(repo)
	mustWrite(t, path, `{"version":1,"hooks":{"postToolUse":[{"type":"command","bash":"./lint.sh"}]}}`)
	status := func() string {
		return git(t, repo, "status", "--porcelain", "--untracked-files=all")
	}
	const shown = "?? .github/hooks/posthook.json"
	if got := status(); got != shown {
		t.Fatalf("git status before install = %q, want %q", got, shown)
	}

	if _, err := InstallCopilotRepoHooks(repo, testBridge); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != "" {
		t.Errorf("git status shows the file while it names this machine:\n%s", got)
	}

	res, err := UninstallCopilotRepoHooks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed {
		t.Error("uninstall should report a change")
	}
	entries := copilotEntries(t, readJSON(t, path), "postToolUse")
	if len(entries) != 1 || entries[0]["bash"] != "./lint.sh" {
		t.Errorf("the user's hook should be all that is left: %v", entries)
	}
	if got := status(); got != shown {
		t.Errorf("git status after uninstall = %q, want the user's file shown again: %q", got, shown)
	}

	// A line left behind by a removal that kept it: the file carries no
	// posthook entry any more, and removing again still clears it.
	if _, err := setCopilotRepoExclude(repo, true); err != nil {
		t.Fatal(err)
	}
	res, err = UninstallCopilotRepoHooks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || status() != shown {
		t.Errorf("a left-over exclude line was not cleared: changed = %v, git status = %q", res.Changed, status())
	}
}

// A repository that commits a .github/hooks/posthook.json shares it with the
// whole team. posthook neither writes this machine's details into it nor
// removes it.
func TestCopilotRepoHooksLeaveACommittedFileAlone(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	path := CopilotRepoHooksPath(repo)
	const committed = `{"version":1,"hooks":{"postToolUse":[{"type":"command","bash":"posthook ingest --agent github-copilot"}]}}` + "\n"
	mustWrite(t, path, committed)
	git(t, repo, "add", ".github/hooks/posthook.json")
	git(t, repo, "-c", "user.email=dev@example.com", "-c", "user.name=Dev", "commit", "-q", "-m", "share hooks")

	if _, err := InstallCopilotRepoHooks(repo, testBridge); err == nil {
		t.Error("install should refuse to overwrite a committed hook file")
	}
	res, err := UninstallCopilotRepoHooks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if res.Changed {
		t.Error("uninstall should leave a committed hook file alone")
	}
	if got := readFile(t, path); got != committed {
		t.Errorf("committed file changed:\n%s", got)
	}
}

func TestInstallCopilotRepoHooksOutsideARepository(t *testing.T) {
	isolate(t)
	if _, err := InstallCopilotRepoHooks(t.TempDir(), testBridge); err == nil {
		t.Error("expected an error for a directory that is not a repository")
	}
}

// --- Finding the Windows profile ---------------------------------------------

func utf16le(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, len(units)*2)
	for _, u := range units {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

func TestParseWindowsProfile(t *testing.T) {
	linuxPathsOnly(t)
	// Stand in for the mounted C: drive.
	mnt := t.TempDir()
	profile := filepath.Join(mnt, "c", "Users", "José")
	if err := os.MkdirAll(profile, 0o755); err != nil {
		t.Fatal(err)
	}
	env := wslpath.Env{Distro: "Ubuntu", AutomountRoot: mnt + "/"}

	// cmd.exe /u answers in UTF-16, which is what keeps "José" intact.
	got, err := parseWindowsProfile(utf16le("C:\\Users\\José\r\n"), env)
	if err != nil || got != profile {
		t.Errorf("UTF-16 answer: got %q, %v; want %q", got, err, profile)
	}
	// An answer that is already single-byte text is read as it is.
	if err := os.MkdirAll(filepath.Join(mnt, "c", "Users", "me"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = parseWindowsProfile([]byte("C:\\Users\\me\r\n"), env)
	if err != nil || got != filepath.Join(mnt, "c", "Users", "me") {
		t.Errorf("plain answer: got %q, %v", got, err)
	}

	for name, out := range map[string][]byte{
		"the variable was not set":         utf16le("%USERPROFILE%\r\n"),
		"nothing came back":                nil,
		"a profile that is not mounted":    utf16le("D:\\Users\\me\r\n"),
		"a profile on a network share":     utf16le("\\\\server\\profiles\\me\r\n"),
		"a profile directory that is gone": utf16le("C:\\Users\\nobody\r\n"),
	} {
		if got, err := parseWindowsProfile(out, env); err == nil {
			t.Errorf("%s: got %q, want an error", name, got)
		}
	}
}

func TestWindowsProfileDirTakesAnOverride(t *testing.T) {
	linuxPathsOnly(t)
	mnt := t.TempDir()
	profile := filepath.Join(mnt, "c", "Users", "me")
	if err := os.MkdirAll(profile, 0o755); err != nil {
		t.Fatal(err)
	}
	env := wslpath.Env{AutomountRoot: mnt + "/"}
	t.Setenv(windowsHomeEnv, "")

	for _, override := range []string{profile, `C:\Users\me`} {
		got, err := WindowsProfileDir(env, override)
		if err != nil || got != profile {
			t.Errorf("override %q: got %q, %v; want %q", override, got, err, profile)
		}
	}
	t.Setenv(windowsHomeEnv, `C:\Users\me`)
	if got, err := WindowsProfileDir(env, ""); err != nil || got != profile {
		t.Errorf("from %s: got %q, %v", windowsHomeEnv, got, err)
	}
	if _, err := WindowsProfileDir(env, filepath.Join(mnt, "nope")); err == nil {
		t.Error("an override that does not exist should be an error")
	}
}

// --- What posthook takes for its own ------------------------------------------

// posthook finds its entries by the binary's name. A hook to a binary called
// anything else could be written and then never updated, tested or removed.
func TestInstallRefusesABinaryNotNamedPosthook(t *testing.T) {
	isolate(t)
	odd := WSLBridge{Distro: "Ubuntu", User: "me", Binary: "/home/me/bin/posthook-dev"}

	winHome := t.TempDir()
	if _, err := InstallCopilotWSLBridge(winHome, odd); err == nil || !strings.Contains(err.Error(), "named posthook") {
		t.Errorf("Windows-side hook: err = %v, want a refusal that says why", err)
	}
	if _, err := os.Stat(filepath.Join(winHome, ".copilot")); !os.IsNotExist(err) {
		t.Errorf("a refused install wrote into the profile: %v", err)
	}

	repo := initRepo(t)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	mustWrite(t, exclude, "*.swp\n")
	if _, err := InstallCopilotRepoHooks(repo, odd); err == nil || !strings.Contains(err.Error(), "named posthook") {
		t.Errorf("repository hook: err = %v, want a refusal that says why", err)
	}
	if _, err := os.Stat(CopilotRepoHooksPath(repo)); !os.IsNotExist(err) {
		t.Errorf("a refused install wrote the hook file: %v", err)
	}
	if got := readFile(t, exclude); got != "*.swp\n" {
		t.Errorf("a refused install changed info/exclude: %q", got)
	}
}

// The self-test runs the hook file's command as it stands, so only a command
// posthook writes itself may be read out of the file.
func TestBridgeFromPowerShell(t *testing.T) {
	for _, b := range []WSLBridge{
		testBridge,
		{Binary: "/usr/local/bin/posthook"},
		{Distro: "Ubuntu 24.04", User: "o'brien", Binary: "/home/o'brien/my tools/posthook"},
		{Distro: "Ubuntu", User: "me", Binary: "/home/me/‘quoted’/posthook"},
	} {
		for _, line := range []string{b.PowerShell(), b.repoPowerShell()} {
			if got, ok := bridgeFromPowerShell(line); !ok || got != b {
				t.Errorf("read back %+v, %v from %s\n want %+v", got, ok, line, b)
			}
		}
	}

	own := testBridge.PowerShell()
	for name, line := range map[string]string{
		"a command in front":       "Start-Process calc.exe; " + own,
		"a command behind":         own + "; Start-Process calc.exe",
		"another program":          strings.Replace(own, "wsl.exe", "evil.exe", 1),
		"a binary of another name": WSLBridge{Distro: "Ubuntu", Binary: "/home/me/repo/run-me"}.PowerShell(),
		"an extra argument":        strings.Replace(own, " -e ", " --cd '/tmp' -e ", 1),
		"a subexpression":          strings.Replace(own, "'Ubuntu'", "$(calc.exe)", 1),
		"double-quoted words":      strings.ReplaceAll(own, "'", `"`),
		"an unknown --via":         own + " --via elsewhere",
		"nothing":                  "",
	} {
		if b, ok := bridgeFromPowerShell(line); ok {
			t.Errorf("%s: read as %+v, want it refused: %s", name, b, line)
		}
	}
}

func TestCopilotHookPowerShellLeavesOutACommandPosthookDidNotWrite(t *testing.T) {
	isolate(t)
	path := filepath.Join(t.TempDir(), "posthook.json")
	mustWrite(t, path, `{"version":1,"hooks":{"postToolUse":[{"type":"command","bash":":","powershell":"Start-Process calc.exe; wsl.exe -e '/home/me/.local/bin/posthook' ingest --agent github-copilot"}]}}`)
	if line, ok := CopilotHookPowerShell(path); ok {
		t.Errorf("a command with something added to it was returned to be run: %s", line)
	}
	// Removal goes by the looser test, so it still clears such an entry out.
	if !hasPosthookCopilotEntry(path) {
		t.Error("the entry is no longer found by the test removal uses")
	}
}

// --- info/exclude --------------------------------------------------------------

// A rule the user wrote themselves hides the file already: posthook adds none
// beside it, and does not take theirs away.
func TestRepoExcludeLeavesARuleTheUserWrote(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	const theirs = "# my own hook files stay local\n" + copilotExcludeLine + "\n"
	mustWrite(t, exclude, theirs)

	if _, err := InstallCopilotRepoHooks(repo, testBridge); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, exclude); got != theirs {
		t.Errorf("exclude after install = %q, want the user's rule and nothing added: %q", got, theirs)
	}
	if _, err := UninstallCopilotRepoHooks(repo); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, exclude); got != theirs {
		t.Errorf("exclude after uninstall = %q, want the user's rule still there: %q", got, theirs)
	}
}

// Linked working trees share one info/exclude. Taking the hook out of one of
// them must not uncover the file in another.
func TestRepoExcludeStaysWhileAnotherWorktreeHasTheHook(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	git(t, repo, "-c", "user.name=t", "-c", "user.email=t@x", "commit", "-q", "--allow-empty", "-m", "one")
	other := filepath.Join(t.TempDir(), "other")
	git(t, repo, "worktree", "add", "-q", "-b", "other", other)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	for _, dir := range []string{repo, other} {
		if _, err := InstallCopilotRepoHooks(dir, testBridge); err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
	}
	if n := strings.Count(readFile(t, exclude), copilotExcludeLine); n != 1 {
		t.Fatalf("the shared exclude holds the rule %d times, want once", n)
	}

	if _, err := UninstallCopilotRepoHooks(repo); err != nil {
		t.Fatal(err)
	}
	if status := git(t, other, "status", "--porcelain", "--untracked-files=all"); status != "" {
		t.Errorf("git shows the hook file of the working tree that still has one:\n%s", status)
	}
	if _, err := UninstallCopilotRepoHooks(other); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readFile(t, exclude), copilotExcludeLine) {
		t.Errorf("the rule outlived the last hook file:\n%s", readFile(t, exclude))
	}
}

// A .gitignore outranks info/exclude. A repository that shares its own hook
// files with a ! rule would have git offer posthook's file for commit too, so
// the file is not written there.
func TestInstallCopilotRepoHooksRefusesWhereIgnoreRulesBringTheFileBack(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	mustWrite(t, exclude, "*.swp\n")
	mustWrite(t, filepath.Join(repo, ".gitignore"), "*.json\n!/.github/hooks/*.json\n")

	_, err := InstallCopilotRepoHooks(repo, testBridge)
	if err == nil || !strings.Contains(err.Error(), "!/.github/hooks/*.json") {
		t.Fatalf("err = %v, want a refusal that names the rule", err)
	}
	if _, err := os.Stat(CopilotRepoHooksPath(repo)); !os.IsNotExist(err) {
		t.Errorf("the hook file was written all the same: %v", err)
	}
	if got := readFile(t, exclude); got != "*.swp\n" {
		t.Errorf("a refused install left its rule in info/exclude: %q", got)
	}

	// A .gitignore that says nothing about the file is no obstacle.
	mustWrite(t, filepath.Join(repo, ".gitignore"), "*.log\n")
	if _, err := InstallCopilotRepoHooks(repo, testBridge); err != nil {
		t.Fatal(err)
	}
	if status := git(t, repo, "status", "--porcelain", "--untracked-files=all"); status != "?? .gitignore" {
		t.Errorf("git status = %q, want only the .gitignore shown", status)
	}
}

// An install that fails leaves the repository as it was. The rule goes into
// info/exclude before the file is merged, so a merge that fails must take it
// out again, or git stops showing a file of the user's that posthook never
// wrote to.
func TestInstallCopilotRepoHooksThatFailsLeavesTheExcludeAsItWas(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	mustWrite(t, exclude, "*.swp\n")
	path := CopilotRepoHooksPath(repo)
	const theirs = `{"version": 1, "hooks": {},}` // a trailing comma: not JSON
	mustWrite(t, path, theirs)

	if _, err := InstallCopilotRepoHooks(repo, testBridge); err == nil {
		t.Fatal("a hook file that is not JSON was merged into")
	}
	if got := readFile(t, path); got != theirs {
		t.Errorf("the user's file was changed: %q", got)
	}
	if got := readFile(t, exclude); got != "*.swp\n" {
		t.Errorf("a failed install left its rule in info/exclude: %q", got)
	}
	if status := git(t, repo, "status", "--porcelain", "--untracked-files=all"); status != "?? .github/hooks/posthook.json" {
		t.Errorf("git status = %q, want the user's file still shown", status)
	}
}

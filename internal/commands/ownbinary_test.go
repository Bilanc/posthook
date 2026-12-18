package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestOldBinariesFindsOnlyWhatPosthookMovedAside(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"posthook.exe",
		"posthook.exe.posthook-old-1a2b3c4d", // install.ps1: eight hex digits
		"posthook.exe.posthook-old-4321",     // posthook uninstall: its process id
		"POSTHOOK.EXE.POSTHOOK-OLD-0F0F0F0F", // Windows does not care about case
		// Somebody's own copies. A date or a number after ".old-" is what a
		// person calls a backup, so none of these is posthook's.
		"posthook.exe.old-20261218",
		"posthook.exe.old-1a2b3c4d",
		"posthook.exe.old-4321",
		"posthook.exe.old-manual",
		"posthook.exe.older",
		"posthook.exe.bak",
		// The mark, but not what posthook puts after it.
		"posthook.exe.posthook-old-manual",
		"posthook.exe.posthook-old-backup-2026",
		"posthook.exe.posthook-old-1a2b3c4",   // seven hex digits
		"posthook.exe.posthook-old-1a2b3c4d5", // nine
		"posthook.exe.posthook-old-",
		"other.exe.posthook-old-1a2b3c4d",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A folder with the same kind of name is not a binary.
	if err := os.Mkdir(filepath.Join(dir, "posthook.exe.posthook-old-5a5a5a5a"), 0o755); err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, path := range oldBinaries(filepath.Join(dir, "posthook.exe")) {
		got = append(got, filepath.Base(path))
	}
	sort.Strings(got)
	want := []string{"POSTHOOK.EXE.POSTHOOK-OLD-0F0F0F0F", "posthook.exe.posthook-old-1a2b3c4d", "posthook.exe.posthook-old-4321"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("oldBinaries = %v, want %v", got, want)
	}

	if got := oldBinaries(filepath.Join(dir, "missing", "posthook.exe")); len(got) != 0 {
		t.Errorf("in a folder that is not there: %v, want nothing", got)
	}
}

func TestAfterExitScript(t *testing.T) {
	one := `C:\Users\me\.local\bin\posthook.exe.posthook-old-4321`
	got, env, err := afterExitScript(`C:\Windows\System32\ping.exe`, []string{one})
	if err != nil {
		t.Fatal(err)
	}
	want := `for /l %i in (1,1,30) do (C:\Windows\System32\ping.exe -n 2 127.0.0.1 >nul & ` +
		`del /f /q "!POSTHOOK_REMOVE_0!" >nul 2>nul & if not exist "!POSTHOOK_REMOVE_0!" exit)`
	if got != want {
		t.Errorf("one file:\n got %s\nwant %s", got, want)
	}
	if wantEnv := []string{"POSTHOOK_REMOVE_0=" + one}; !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("one file: environment %q, want %q", env, wantEnv)
	}
	// cmd.exe pairs up % signs to find variables, so the loop variable has
	// to stay the only one.
	if n := strings.Count(got, "%"); n != 1 {
		t.Errorf("the command has %d %% signs, want 1: %s", n, got)
	}

	two := `C:\Users\me\.local\bin\posthook.exe.posthook-old-1a2b3c4d`
	got, env, err = afterExitScript("ping", []string{one, two})
	if err != nil {
		t.Fatal(err)
	}
	want = `for /l %i in (1,1,30) do (ping -n 2 127.0.0.1 >nul & ` +
		`del /f /q "!POSTHOOK_REMOVE_0!" "!POSTHOOK_REMOVE_1!" >nul 2>nul & ` +
		`if not exist "!POSTHOOK_REMOVE_0!" if not exist "!POSTHOOK_REMOVE_1!" exit)`
	if got != want {
		t.Errorf("two files:\n got %s\nwant %s", got, want)
	}
	if wantEnv := []string{"POSTHOOK_REMOVE_0=" + one, "POSTHOOK_REMOVE_1=" + two}; !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("two files: environment %q, want %q", env, wantEnv)
	}

	// A path is never written into the command, so nothing in it can be read
	// as part of one: a network folder, and every character that is allowed
	// in a folder's name and means something to cmd.exe.
	odd := `\\fileserver\tools\R&D 100% (new) ^x!\posthook.exe.posthook-old-4321`
	got, env, err = afterExitScript("ping", []string{odd})
	if err != nil {
		t.Fatalf("a path with characters cmd.exe gives a meaning to: %v", err)
	}
	if strings.Contains(got, "fileserver") || strings.Contains(got, "R&D") || strings.Count(got, "%") != 1 {
		t.Errorf("the path is in the command: %s", got)
	}
	if wantEnv := []string{"POSTHOOK_REMOVE_0=" + odd}; !reflect.DeepEqual(env, wantEnv) {
		t.Errorf("environment %q, want %q", env, wantEnv)
	}

	// What is not the name of one file is refused. That includes a wildcard,
	// which del would follow to files nobody listed.
	for _, bad := range []string{"", "*", `C:\bin\a*b`, `C:\bin\posthook.exe.posthook-old-*`, `C:\bin\posthook.exe.posthook-old-?`, `C:\bin\"posthook.exe"`, "C:\\bin\\a\nb", "C:\\bin\\a\x00b"} {
		if _, _, err := afterExitScript("ping", []string{bad}); err == nil {
			t.Errorf("afterExitScript accepted %q", bad)
		}
	}
	if _, _, err := afterExitScript("ping", nil); err == nil {
		t.Error("afterExitScript accepted no files at all")
	}

	// More files than one command line should carry: the first ones go now.
	var many []string
	for i := 0; i < 100; i++ {
		many = append(many, fmt.Sprintf(`C:\bin\posthook.exe.posthook-old-%d`, 1000+i))
	}
	got, env, err = afterExitScript("ping", many)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 2000 || len(env) != removeAtOnce || !strings.Contains(got, `"!POSTHOOK_REMOVE_15!"`) || strings.Contains(got, "POSTHOOK_REMOVE_16") {
		t.Errorf("100 files gave a command of %d characters for %d files: %s", len(got), len(env), got)
	}
	if env[0] != `POSTHOOK_REMOVE_0=C:\bin\posthook.exe.posthook-old-1000` || env[removeAtOnce-1] != `POSTHOOK_REMOVE_15=C:\bin\posthook.exe.posthook-old-1015` {
		t.Errorf("100 files: the first %d are not the ones handed over: %q", removeAtOnce, env)
	}
}

func TestInstallDirForUpdate(t *testing.T) {
	home := t.TempDir()
	defaultDir := filepath.Join(home, ".local", "bin")
	custom := filepath.Join(home, "tools", "posthook")
	for _, dir := range []string{defaultDir, custom} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Not under home, so that nothing here counts as a developer's build.
	tempDir := filepath.Join(string(filepath.Separator), "scratch", "tmp")

	for _, c := range []struct {
		name, exe, override, want string
	}{
		{"in the default folder the installer is left to its default",
			filepath.Join(defaultDir, "posthook.exe"), "", ""},
		{"the default folder spelled another way is still the default",
			filepath.Join(home, ".local", "bin", "..", "bin", "posthook.exe"), "", ""},
		{"in a folder the user chose the update goes there",
			filepath.Join(custom, "posthook.exe"), "", custom},
		{"a folder the user names now wins",
			filepath.Join(custom, "posthook.exe"), filepath.Join(home, "elsewhere"), ""},
		{"a build in the temporary folder is not an install",
			filepath.Join(tempDir, "go-run-1", "posthook.exe"), "", ""},
		{"nor is one in the go build cache",
			filepath.Join(home, "go-build123", "b001", "exe", "posthook.exe"), "", ""},
	} {
		if got := installDirForUpdate(c.exe, c.override, defaultDir, tempDir); got != c.want {
			t.Errorf("%s: installDirForUpdate(%q, %q) = %q, want %q", c.name, c.exe, c.override, got, c.want)
		}
	}
}

func TestClosingNotes(t *testing.T) {
	posix := closingNotes("darwin", "/Users/me/.local/bin/posthook", false)
	if len(posix) != 3 {
		t.Fatalf("macOS: %d notes, want 3: %q", len(posix), posix)
	}
	if !strings.Contains(posix[0], "hash -r") || !strings.Contains(posix[2], "shell rc") {
		t.Errorf("macOS notes: %q", posix)
	}

	win := closingNotes("windows", filepath.Join("C:", "Users", "me", ".local", "bin", "posthook.exe"), false)
	if len(win) != 2 {
		t.Fatalf("Windows: %d notes, want 2: %q", len(win), win)
	}
	all := strings.Join(win, "\n")
	// No git shadow on Windows, so no cached git path, and no shell rc.
	for _, absent := range []string{"hash -r", "shell rc"} {
		if strings.Contains(all, absent) {
			t.Errorf("Windows notes mention %q: %q", absent, win)
		}
	}
	if !strings.Contains(win[1], "user PATH") || !strings.Contains(win[1], filepath.Join(".local", "bin")) {
		t.Errorf("Windows PATH note: %q", win[1])
	}
	if strings.Contains(win[1], "posthook.exe") {
		t.Errorf("the PATH note names the binary, not its folder: %q", win[1])
	}

	if kept := closingNotes("windows", "", true); len(kept) != 3 || !strings.Contains(kept[2], "config.json") {
		t.Errorf("Windows, data kept, binary left in place: %q", kept)
	}
	if kept := closingNotes("linux", "/home/me/.local/bin/posthook", true); len(kept) != 4 {
		t.Errorf("Linux, data kept: %d notes, want 4", len(kept))
	}
}

func TestInstallCommandFor(t *testing.T) {
	if got, want := installCommandFor("windows"), "irm https://raw.githubusercontent.com/Bilanc/posthook/main/install.ps1 | iex"; got != want {
		t.Errorf("windows: %q, want %q", got, want)
	}
	for _, goos := range []string{"darwin", "linux"} {
		if got, want := installCommandFor(goos), "curl -fsSL https://raw.githubusercontent.com/Bilanc/posthook/main/install.sh | sh"; got != want {
			t.Errorf("%s: %q, want %q", goos, got, want)
		}
	}
}

func TestPowerShellInstallArgs(t *testing.T) {
	args := powerShellInstallArgs("https://example.com/install.ps1")
	want := []string{"-NoLogo", "-NoProfile", "-Command",
		"$ErrorActionPreference = 'Stop'; $LASTEXITCODE = 1; irm 'https://example.com/install.ps1' | iex; exit $LASTEXITCODE"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args:\n got %q\nwant %q", args, want)
	}
	// Nothing turns the execution policy off: the installer does not need it.
	for _, arg := range args {
		if strings.Contains(strings.ToLower(arg), "executionpolicy") {
			t.Errorf("the arguments set an execution policy: %q", args)
		}
	}
	// A quote in the address cannot end the string it is written in.
	script := powerShellInstallArgs("https://example.com/it's.ps1")[3]
	if !strings.Contains(script, "irm 'https://example.com/it''s.ps1' | iex") {
		t.Errorf("a quote in the address is not doubled: %s", script)
	}
}

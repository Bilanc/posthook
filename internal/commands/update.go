package commands

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bilanc/posthook/internal/paths"
	"github.com/spf13/cobra"
)

// installScriptURL is the canonical OSS installer. Re-running it is exactly what
// `curl -fsSL … | sh` does on a fresh machine: it downloads the latest release
// (sha256 verified), installs the binary to ~/.local/bin, refreshes the dash
// bundle, and re-runs the idempotent `posthook init`. Cloud sync config already
// lives in ~/.posthook/config.json, so a plain re-run leaves team sync intact.
//
// windowsInstallScriptURL is the same installer for Windows, a PowerShell
// script. Both are variables so that a test can build a posthook that fetches
// its installer from a server of the test's own (go build -ldflags -X).
var (
	installScriptURL        = "https://raw.githubusercontent.com/Bilanc/posthook/main/install.sh"
	windowsInstallScriptURL = "https://raw.githubusercontent.com/Bilanc/posthook/main/install.ps1"
)

// installCommand is the line that installs posthook on this system, for the
// messages that tell the user to run the installer again.
func installCommand() string { return installCommandFor(runtime.GOOS) }

func installCommandFor(goos string) string {
	if goos == "windows" {
		return "irm " + windowsInstallScriptURL + " | iex"
	}
	return "curl -fsSL " + installScriptURL + " | sh"
}

func newUpdateCmd() *cobra.Command {
	var pinVersion string
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update posthook to the latest release (re-runs the installer)",
		Long: `Update posthook in place by re-running the official installer — the same
thing as installing again (install.sh, or install.ps1 on Windows).

It downloads the latest release for this OS/arch (sha256 verified), replaces the
binary in ~/.local/bin, refreshes the dashboard bundle, and re-runs the
idempotent ` + "`posthook init`" + `. Your local database and cloud sync config in
~/.posthook are left untouched.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpdate(pinVersion)
		},
	}
	cmd.Flags().StringVar(&pinVersion, "version", "", "Install a specific release version instead of the latest (e.g. 0.2.0)")
	return cmd
}

func runUpdate(pinVersion string) error {
	if runtime.GOOS == "windows" {
		return runUpdateWindows(pinVersion)
	}
	// Mirror install.sh's downloader preference: curl, then wget.
	var dl string
	switch {
	case commandExists("curl"):
		dl = "curl -fsSL " + installScriptURL
	case commandExists("wget"):
		dl = "wget -qO- " + installScriptURL
	default:
		return fmt.Errorf("need curl or wget to download the installer")
	}

	fmt.Printf("Updating posthook from %s\n", installScriptURL)

	sh := exec.Command("sh", "-c", dl+" | sh")
	sh.Stdin = os.Stdin
	sh.Stdout = os.Stdout
	sh.Stderr = os.Stderr
	sh.Env = os.Environ()
	if pinVersion != "" {
		// install.sh strips a leading "v", so accept either form.
		sh.Env = append(sh.Env, "POSTHOOK_VERSION="+pinVersion)
	}
	if err := sh.Run(); err != nil {
		return fmt.Errorf("update failed: %w", err)
	}
	return nil
}

// runUpdateWindows runs install.ps1 in PowerShell, the way the install line
// in the README does.
func runUpdateWindows(pinVersion string) error {
	shell := findPowerShell()
	if shell == "" {
		return errors.New("need PowerShell to run the installer, and neither powershell.exe nor pwsh.exe was found")
	}
	fmt.Printf("Updating posthook from %s\n", windowsInstallScriptURL)

	ps := exec.Command(shell, powerShellInstallArgs(windowsInstallScriptURL)...)
	ps.Stdin = os.Stdin
	ps.Stdout = os.Stdout
	ps.Stderr = os.Stderr
	ps.Env = os.Environ()
	if pinVersion != "" {
		ps.Env = append(ps.Env, "POSTHOOK_VERSION="+pinVersion)
	}
	exe, exeErr := os.Executable()
	if exeErr == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		// The installer only knows the folder a user chose from
		// POSTHOOK_INSTALL_DIR, and a later terminal no longer has that. An
		// update is of the posthook that is running, wherever it is.
		if dir := installDirForUpdate(exe, os.Getenv("POSTHOOK_INSTALL_DIR"), defaultInstallDir(), os.TempDir()); dir != "" {
			fmt.Printf("Installing into %s, where this posthook runs from\n", dir)
			ps.Env = append(ps.Env, "POSTHOOK_INSTALL_DIR="+dir)
		}
	}
	err := ps.Run()
	// The installer cannot write over this process's own binary, which is
	// running, so it moved it aside. It goes once this process has ended.
	if exeErr == nil {
		sweepOldBinaries(exe)
	}
	if err != nil {
		return fmt.Errorf("update failed: %w", err)
	}
	return nil
}

// defaultInstallDir is where the installers put posthook when nobody names
// another folder.
func defaultInstallDir() string {
	return filepath.Join(paths.Home(), ".local", "bin")
}

// installDirForUpdate is the folder to name to the installer so that it
// replaces the posthook at exe, the one that is running, or "" when the
// installer's own choice is the right one already: the user names a folder
// now (override), exe is in the default folder, or exe is a developer's
// build and not an install at all.
func installDirForUpdate(exe, override, defaultDir, tempDir string) string {
	if override != "" || scratchBuild(exe, tempDir) {
		return ""
	}
	dir := filepath.Dir(exe)
	if sameFolder(dir, defaultDir) {
		return ""
	}
	return dir
}

// sameFolder reports whether a and b are one folder, however each is
// spelled: Windows has a short and a long form of a name, and does not care
// about the case of letters.
func sameFolder(a, b string) bool {
	if ia, err := os.Stat(a); err == nil {
		if ib, err := os.Stat(b); err == nil {
			return os.SameFile(ia, ib)
		}
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// findPowerShell is the PowerShell to run the installer in: the Windows
// PowerShell that is part of Windows, by its own path so that PATH does not
// decide, and failing that whichever PowerShell is on PATH.
func findPowerShell() string {
	if root := os.Getenv("SystemRoot"); root != "" {
		builtIn := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if _, err := os.Stat(builtIn); err == nil {
			return builtIn
		}
	}
	for _, name := range []string{"powershell.exe", "pwsh.exe"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

// powerShellInstallArgs are the arguments that make PowerShell fetch the
// installer at url, run it, and end with its result as the exit code.
// install.ps1 leaves 0 or 1 in $LASTEXITCODE and never calls exit itself.
// The 1 put there first, and 'Stop', are for a script that could not be
// fetched at all: without them that would end with 0.
func powerShellInstallArgs(url string) []string {
	quoted := "'" + strings.ReplaceAll(url, "'", "''") + "'"
	return []string{"-NoLogo", "-NoProfile", "-Command",
		"$ErrorActionPreference = 'Stop'; $LASTEXITCODE = 1; irm " + quoted + " | iex; exit $LASTEXITCODE"}
}

func commandExists(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

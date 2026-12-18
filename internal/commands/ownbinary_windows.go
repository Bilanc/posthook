//go:build windows

package commands

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// removeOwnBinary removes the posthook binary this process is running from.
// Windows will not delete a program while it runs, so the file is moved
// aside, which frees its name at once, and deleted a moment after this
// process has ended (afterExit is true).
func removeOwnBinary(path string) (afterExit bool, err error) {
	base := filepath.Base(path)
	if !plainFileName(base) {
		return false, fmt.Errorf("%s cannot be removed while it runs; delete it by hand", path)
	}
	patterns := []string{base + oldBinaryMark + "*"}
	aside := fmt.Sprintf("%s%s%d", path, oldBinaryMark, os.Getpid())
	if err := os.Rename(path, aside); err != nil {
		// Still under its own name, so that is deleted too.
		patterns = append(patterns, base)
	}
	return true, removeAfterExit(filepath.Dir(path), patterns)
}

// sweepOldBinaries deletes the binaries that install.ps1 moved aside from
// path. After `posthook update` one of them is this very process, which only
// goes once it has ended.
func sweepOldBinaries(path string) {
	left := false
	for _, old := range oldBinaries(path) {
		if os.Remove(old) != nil {
			left = true
		}
	}
	if left && plainFileName(filepath.Base(path)) {
		_ = removeAfterExit(filepath.Dir(path), []string{filepath.Base(path) + oldBinaryMark + "*"})
	}
}

// removeAfterExit starts a hidden cmd.exe in dir that outlives this process
// and deletes the files matching patterns there (see afterExitScript).
func removeAfterExit(dir string, patterns []string) error {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	// By full path where that needs no quoting, so that a PATH without
	// System32 does not turn the delay into nothing.
	ping := filepath.Join(system, "ping.exe")
	if strings.ContainsAny(ping, " %&^()\"") {
		ping = "ping"
	}
	script, err := afterExitScript(ping, patterns)
	if err != nil {
		return err
	}
	shell := filepath.Join(system, "cmd.exe")
	cmd := exec.Command(shell)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{
		// The line as cmd.exe is to read it. /s makes it take everything
		// between the first quote and the last as the command.
		CmdLine:       `"` + shell + `" /d /s /q /c "` + script + `"`,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

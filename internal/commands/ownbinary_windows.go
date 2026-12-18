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
	aside := fmt.Sprintf("%s%s%d", path, oldBinaryMark, os.Getpid())
	names := []string{filepath.Base(aside)}
	if err := os.Rename(path, aside); err != nil {
		// Still under its own name, so that is what has to go.
		names = []string{base}
	}
	// And any binary an update moved aside earlier that something was still
	// running from then.
	for _, old := range oldBinaries(path) {
		if name := filepath.Base(old); !strings.EqualFold(name, names[0]) {
			names = append(names, name)
		}
	}
	return true, removeAfterExit(filepath.Dir(path), names)
}

// sweepOldBinaries deletes the binaries that install.ps1 moved aside from
// path. After `posthook update` one of them is this very process, which only
// goes once it has ended.
func sweepOldBinaries(path string) {
	var left []string
	for _, old := range oldBinaries(path) {
		if os.Remove(old) != nil {
			left = append(left, filepath.Base(old))
		}
	}
	if len(left) > 0 {
		_ = removeAfterExit(filepath.Dir(path), left)
	}
}

// removeAfterExit starts a hidden cmd.exe in dir that outlives this process
// and deletes the files called names there (see afterExitScript).
func removeAfterExit(dir string, names []string) error {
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
	script, err := afterExitScript(ping, names)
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

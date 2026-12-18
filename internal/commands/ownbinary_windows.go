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
	aside := fmt.Sprintf("%s%s%d", path, oldBinaryMark, os.Getpid())
	paths := []string{aside}
	if err := os.Rename(path, aside); err != nil {
		// Still under its own name, so that is what has to go.
		paths = []string{path}
	}
	// And any binary an update moved aside earlier that something was still
	// running from then.
	for _, old := range oldBinaries(path) {
		if !strings.EqualFold(old, paths[0]) {
			paths = append(paths, old)
		}
	}
	return true, removeAfterExit(paths)
}

// sweepOldBinaries deletes the binaries that install.ps1 moved aside from
// path. After `posthook update` one of them is this very process, which only
// goes once it has ended.
func sweepOldBinaries(path string) {
	var left []string
	for _, old := range oldBinaries(path) {
		if os.Remove(old) != nil {
			left = append(left, old)
		}
	}
	if len(left) > 0 {
		_ = removeAfterExit(left)
	}
}

// removeAfterExit starts a hidden cmd.exe that outlives this process and
// deletes the files at paths (see afterExitScript).
func removeAfterExit(paths []string) error {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	// By full path where that needs no quoting, so that a PATH without
	// System32 does not turn the delay into nothing.
	ping := filepath.Join(system, "ping.exe")
	if strings.ContainsAny(ping, " %&^()!\"") {
		ping = "ping"
	}
	full := make([]string, 0, len(paths))
	for _, path := range paths {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		full = append(full, abs)
	}
	script, env, err := afterExitScript(ping, full)
	if err != nil {
		return err
	}
	shell := filepath.Join(system, "cmd.exe")
	cmd := exec.Command(shell)
	// Not the folder the files are in. cmd.exe does not take a network
	// folder (\\server\share\...) as its working directory: it falls back
	// to the Windows folder, and a file named without its folder is then
	// not found. Every file is named by its full path, so the system
	// folder, which is always there, will do.
	cmd.Dir = system
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		// The line as cmd.exe is to read it. /s makes it take everything
		// between the first quote and the last as the command, and /v:on
		// makes it replace !NAME! with a variable's value when it carries
		// the command out.
		CmdLine:       `"` + shell + `" /d /v:on /s /q /c "` + script + `"`,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

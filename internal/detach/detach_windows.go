//go:build windows

package detach

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// Set makes cmd start with a hidden console and in a process group of its
// own, so closing the console that started it, or a Ctrl+C there, does not
// reach it. The console is hidden rather than absent because a process with
// no console gets a visible window for every console program it runs, and the
// worker runs git all the time.
func Set(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
}

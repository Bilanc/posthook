//go:build !windows

package detach

import (
	"os/exec"
	"syscall"
)

// Set makes cmd start in a session of its own, with no controlling
// terminal, so the shell's job control and hangup do not reach it.
func Set(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

//go:build !windows

package commands

import (
	"io"
	"os"
)

// openTerminal opens the controlling terminal, so a prompt still works when
// stdin and stdout are pipes. It fails when there is no terminal.
func openTerminal() (io.ReadWriteCloser, error) {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, err // not a nil *os.File inside a non-nil interface
	}
	return f, nil
}

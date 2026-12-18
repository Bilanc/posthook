package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// oldBinaryMark is what a posthook binary that was moved aside has after its
// name: posthook.exe.old-1a2b3c4d. Windows does not let a running program be
// overwritten or deleted, but it can be renamed, so the Windows installer
// (install.ps1) moves the old binary aside to put a new one in its place, and
// `posthook uninstall` moves its own binary aside to free the name at once.
// What was moved aside is deleted when nothing is running from it any more.
const oldBinaryMark = ".old-"

// oldBinaryTag is what posthook puts after the mark: eight hex digits from
// install.ps1, or the process id of the `posthook uninstall` that moved its
// own binary. Only such names are posthook's to delete. A file somebody
// named posthook.exe.old-backup is theirs.
var oldBinaryTag = regexp.MustCompile(`^(?:[0-9a-f]{8}|[0-9]+)$`).MatchString

// oldBinaries lists the binaries that posthook moved aside from path, which
// is where the posthook binary is installed.
func oldBinaries(path string) []string {
	dir, base := filepath.Dir(path), filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	prefix := strings.ToLower(base + oldBinaryMark)
	var out []string
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if e.Type().IsRegular() && strings.HasPrefix(name, prefix) && oldBinaryTag(strings.TrimPrefix(name, prefix)) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// plainFileName reports whether name can be written into a cmd.exe command
// line as it is, with no quoting: letters, digits, dot, underscore and
// hyphen. posthook.exe and what is moved aside from it are.
var plainFileName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`).MatchString

// removeAttempts is how many times, a second apart, the files a process could
// not delete itself are tried again after it has ended.
const removeAttempts = 30

// removeAtOnce is how many files one such run is given. Each name is in the
// command twice and cmd.exe reads a line of about 8,000 characters at most;
// more than a few files moved aside at once does not happen, and what is
// left over goes on the next update or uninstall.
const removeAtOnce = 16

// afterExitScript is the cmd.exe command that deletes the files called names
// in its working directory: once a second until none is left, and
// removeAttempts times at most. ping is the delay, the one way to wait a
// second that works in a process with no console and no input. The loop
// variable is the only % in the line, and each name is a plain file name
// spelled out in full, so nothing in it is open to cmd's expansion or
// wildcards, or needs quoting, and nothing but those files is deleted.
func afterExitScript(ping string, names []string) (string, error) {
	if len(names) == 0 {
		return "", fmt.Errorf("nothing to remove")
	}
	if len(names) > removeAtOnce {
		names = names[:removeAtOnce]
	}
	var gone strings.Builder
	for _, name := range names {
		if !plainFileName(name) {
			return "", fmt.Errorf("%q cannot be removed this way: its name needs quoting", name)
		}
		gone.WriteString("if not exist " + name + " ")
	}
	return fmt.Sprintf("for /l %%i in (1,1,%d) do (%s -n 2 127.0.0.1 >nul & del /f /q %s >nul 2>nul & %sexit)",
		removeAttempts, ping, strings.Join(names, " "), gone.String()), nil
}

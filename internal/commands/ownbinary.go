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

// oldBinaries lists the binaries that were moved aside from path, which is
// where the posthook binary is installed.
func oldBinaries(path string) []string {
	dir, base := filepath.Dir(path), filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	prefix := strings.ToLower(base + oldBinaryMark)
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(strings.ToLower(e.Name()), prefix) {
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

// afterExitScript is the cmd.exe command that deletes the files matching
// patterns in its working directory: once a second until none is left, and
// removeAttempts times at most. ping is the delay, the one way to wait a
// second that works in a process with no console and no input. The loop
// variable is the only % in the line, and patterns are plain names with an
// optional * at the end, so nothing in it is open to cmd's expansion or
// needs quoting.
func afterExitScript(ping string, patterns []string) (string, error) {
	if len(patterns) == 0 {
		return "", fmt.Errorf("nothing to remove")
	}
	var gone strings.Builder
	for _, p := range patterns {
		if !plainFileName(strings.TrimSuffix(p, "*")) {
			return "", fmt.Errorf("%q cannot be removed this way: its name needs quoting", p)
		}
		gone.WriteString("if not exist " + p + " ")
	}
	return fmt.Sprintf("for /l %%i in (1,1,%d) do (%s -n 2 127.0.0.1 >nul & del /f /q %s >nul 2>nul & %sexit)",
		removeAttempts, ping, strings.Join(patterns, " "), gone.String()), nil
}

package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// oldBinaryMark is what a posthook binary that was moved aside has after its
// name: posthook.exe.posthook-old-1a2b3c4d. Windows does not let a running
// program be overwritten or deleted, but it can be renamed, so the Windows
// installer (install.ps1) moves the old binary aside to put a new one in its
// place, and `posthook uninstall` moves its own binary aside to free the name
// at once. What was moved aside is deleted when nothing is running from it
// any more.
//
// The mark carries posthook's own name so that a copy somebody made by hand
// is not taken for one. posthook.exe.old-20261218 is a name a person gives a
// backup; nobody gives one this mark.
const oldBinaryMark = ".posthook-old-"

// oldBinaryTag is what posthook puts after the mark: eight hex digits from
// install.ps1, or the process id of the `posthook uninstall` that moved its
// own binary. Only such names are posthook's to delete.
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

// removeAttempts is how many times, a second apart, the files a process could
// not delete itself are tried again after it has ended.
const removeAttempts = 30

// removeAtOnce is how many files one such run is given. Each file is in the
// command twice, by the name of its variable, and cmd.exe reads a line of
// about 8,000 characters at most; more than a few files moved aside at once
// does not happen, and what is left over goes on the next update or
// uninstall.
const removeAtOnce = 16

// removeVar names the environment variable that carries the i-th path to the
// cmd.exe that deletes it.
func removeVar(i int) string {
	return fmt.Sprintf("POSTHOOK_REMOVE_%d", i)
}

// afterExitScript is the cmd.exe command that deletes the files at paths:
// once a second until none is left, and removeAttempts times at most. ping is
// the delay, the one way to wait a second that works in a process with no
// console and no input.
//
// No path is written into the command. Each is handed over in an environment
// variable (env, to add to the environment cmd.exe is started with) and the
// command names the variable between exclamation marks, which cmd.exe run
// with /v:on replaces when it carries the command out and does not read
// again. So a path is data whatever is in it: a space, &, %, ^ or ! in a
// folder's name changes nothing, and a full path works from any working
// directory. The loop variable is the only % in the line.
//
// del takes * and ? as wildcards wherever they come from, so a path with
// one is refused: it would delete files nobody listed. Neither can be in the
// name of a real file, and nor can a quote.
func afterExitScript(ping string, paths []string) (script string, env []string, err error) {
	if len(paths) == 0 {
		return "", nil, fmt.Errorf("nothing to remove")
	}
	if len(paths) > removeAtOnce {
		paths = paths[:removeAtOnce]
	}
	var files, gone strings.Builder
	for i, path := range paths {
		if path == "" || strings.ContainsAny(path, "*?\"\x00\r\n") {
			return "", nil, fmt.Errorf("%q cannot be removed this way: it is not the name of one file", path)
		}
		ref := `"!` + removeVar(i) + `!"`
		env = append(env, removeVar(i)+"="+path)
		files.WriteString(" " + ref)
		gone.WriteString("if not exist " + ref + " ")
	}
	return fmt.Sprintf("for /l %%i in (1,1,%d) do (%s -n 2 127.0.0.1 >nul & del /f /q%s >nul 2>nul & %sexit)",
		removeAttempts, ping, files.String(), gone.String()), env, nil
}

package gitx

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// FindRepoRoot walks up from start looking for a .git entry. Returns the
// canonicalized repo root or empty string if none found. Handles both .git
// directories and .git files (worktrees/submodules). Canonicalizing via
// filepath.EvalSymlinks ensures /var/folders/... and /private/var/... on macOS
// resolve to the same physical identity — otherwise the same repo gets
// registered under two keys and ingest/blame fail to join.
func FindRepoRoot(start string) string {
	cur := start
	for i := 0; i < 64; i++ {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			if real, err := filepath.EvalSymlinks(cur); err == nil {
				return real
			}
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
	return ""
}

// Canonicalize resolves a path through symlinks. Returns the input on failure
// so callers can still compare strings.
func Canonicalize(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// RelPathInRepo returns abs relative to repoRoot, or empty string if abs is
// outside the repo. The path is written the way git writes it, with forward
// slashes on every system: it is stored, sent to the cloud, and compared with
// the names git gives for the files of a commit. With the backslashes Windows
// uses, src\a.go and git's src/a.go would never be the same file.
func RelPathInRepo(repoRoot, abs string) string {
	r, err := filepath.Rel(repoRoot, abs)
	if err != nil {
		return ""
	}
	if r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(r)
}

// BypassEnv returns the current environment with POSTHOOK_BYPASS=1 added.
// Used for any exec.Cmd that runs `git` so our shadow proxy (if installed)
// passes straight through — otherwise our ingest path would recurse through
// the proxy every time it queries git.
func BypassEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, "POSTHOOK_BYPASS=") {
			out = append(out, e)
		}
	}
	out = append(out, "POSTHOOK_BYPASS=1")
	return out
}

// localEnv are the variables that tell git which repository to work on, or
// where a part of it is, whatever directory git is run in: git's own list
// (`git rev-parse --local-env-vars`).
var localEnv = map[string]bool{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_CONFIG": true, "GIT_CONFIG_PARAMETERS": true,
	"GIT_CONFIG_COUNT": true, "GIT_OBJECT_DIRECTORY": true, "GIT_DIR": true, "GIT_WORK_TREE": true,
	"GIT_IMPLICIT_WORK_TREE": true, "GIT_GRAFT_FILE": true, "GIT_INDEX_FILE": true,
	"GIT_NO_REPLACE_OBJECTS": true, "GIT_REPLACE_REF_BASE": true, "GIT_PREFIX": true,
	"GIT_SHALLOW_FILE": true, "GIT_COMMON_DIR": true,
}

var own struct {
	sync.RWMutex
	dirs map[string]bool
}

// OwnRepository marks dir as a repository this process made for its own use:
// a scratch one, next to the repository it was asked to work on. From then
// on a git command this package runs in dir gets an environment without
// localEnv. It works on dir even when the caller's environment points git at
// another repository (GIT_DIR, GIT_COMMON_DIR and the rest, as a hook or the
// user sets them), and what is meant for dir does not land there. Commands
// run anywhere else keep those variables. The returned function takes the
// mark off again.
func OwnRepository(dir string) (forget func()) {
	dir = filepath.Clean(dir)
	own.Lock()
	if own.dirs == nil {
		own.dirs = map[string]bool{}
	}
	own.dirs[dir] = true
	own.Unlock()
	return func() {
		own.Lock()
		delete(own.dirs, dir)
		own.Unlock()
	}
}

// Env is the environment for a git command run in cwd: BypassEnv, and for a
// directory marked with OwnRepository, without localEnv.
func Env(cwd string) []string {
	env := BypassEnv()
	own.RLock()
	marked := own.dirs[filepath.Clean(cwd)]
	own.RUnlock()
	if !marked {
		return env
	}
	kept := env[:0]
	for _, e := range env {
		// Windows does not tell the names of variables apart by case.
		if name, _, _ := strings.Cut(e, "="); !localEnv[strings.ToUpper(name)] {
			kept = append(kept, e)
		}
	}
	return kept
}

// Run runs `git <args>` in cwd with POSTHOOK_BYPASS=1 and returns trimmed
// stdout or empty string on failure.
func Run(cwd string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = cwd
	cmd.Env = Env(cwd)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Output runs `git <args>` in cwd with POSTHOOK_BYPASS=1 and returns the raw,
// untrimmed stdout. Unlike Run, it preserves exact bytes (trailing newlines,
// leading whitespace) — required when parsing diff hunks or hashing blob
// content, where trimming would change line counts and content hashes.
func Output(cwd string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = cwd
	cmd.Env = Env(cwd)
	return cmd.Output()
}

// OutputWithInput is Output with stdin fed to git, for commands that read
// revisions or paths from standard input (`--stdin`), where a command line
// would limit how many can be named.
func OutputWithInput(cwd, stdin string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = cwd
	cmd.Env = Env(cwd)
	cmd.Stdin = strings.NewReader(stdin)
	return cmd.Output()
}

// IsAncestor reports whether ancestor is reachable from descendant. An error
// means git could not say (an object it does not have, not a repository).
func IsAncestor(cwd, ancestor, descendant string) (bool, error) {
	cmd := exec.Command("git", "merge-base", "--is-ancestor", ancestor, descendant)
	cmd.Dir = cwd
	cmd.Env = Env(cwd)
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// HasObject reports whether the repository at cwd has the object. An error
// means git could not say (not a repository, a lock, a permission problem).
func HasObject(cwd, sha string) (bool, error) {
	cmd := exec.Command("git", "cat-file", "-e", sha)
	cmd.Dir = cwd
	cmd.Env = Env(cwd)
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// Exec runs `git <args>` in cwd with POSTHOOK_BYPASS=1 and returns an error
// carrying git's combined output when it exits non-zero. For commands that
// print nothing on success (config --unset, update-ref -d), where Run's empty
// return can't tell success from failure.
func Exec(cwd string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = cwd
	cmd.Env = Env(cwd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		}
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

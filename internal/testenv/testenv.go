// Package testenv keeps a package's tests away from the posthook that may be
// installed on the machine running them.
//
// An installed posthook reaches into the git repositories a test creates.
// Its global init.templateDir gives every new repository a post-commit hook
// that calls the installed binary, and that binary records the test's
// repository in the developer's own ~/.posthook database. It also puts a
// `git` shadow first on PATH. Code under test that resolves ~/.posthook
// itself ends up in the same place.
//
// All of that is found through the home directory, so a package's tests run
// with a home of their own, and with nothing in the environment that points
// git or posthook anywhere else.
package testenv

import (
	"fmt"
	"os"
	"runtime"
	"testing"
)

// homeVars are the variables the home directory is read from. posthook asks
// os.UserHomeDir, which reads USERPROFILE on Windows and HOME everywhere
// else. git reads HOME on every system, Windows included. So on Windows a
// home is only moved when both are: with HOME alone, git follows and
// posthook stays where it was.
func homeVars() []string {
	if runtime.GOOS == "windows" {
		return []string{"HOME", "USERPROFILE"}
	}
	return []string{"HOME"}
}

// SetHome gives one test a home directory of its own, and puts the previous
// one back when the test ends. Use it wherever a test would write
// t.Setenv("HOME", dir): that line alone leaves posthook, on Windows, in the
// home the whole package shares, where one test finds what another left.
func SetHome(t testing.TB, home string) {
	t.Helper()
	for _, key := range homeVars() {
		t.Setenv(key, home)
	}
}

// UseHome moves the home directory for the rest of the process. It is for
// what cannot go through a test's t.Setenv: a TestMain, a store that is
// opened once for a whole package, a helper process.
func UseHome(home string) {
	for _, key := range homeVars() {
		os.Setenv(key, home)
	}
}

// HomeEnv is the environment that gives a child process home as its home
// directory, to append to its cmd.Env.
func HomeEnv(home string) []string {
	var env []string
	for _, key := range homeVars() {
		env = append(env, key+"="+home)
	}
	return env
}

// Run runs a package's tests under a throwaway home directory and returns
// their exit code. Call it from TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(testenv.Run(m.Run)) }
//
// A test that needs a particular home sets one with SetHome; this is what it
// gets back afterwards, and what every other test starts with.
func Run(tests func() int) int {
	home, err := os.MkdirTemp("", "posthook-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testenv: no home directory for the tests:", err)
		return 1
	}
	defer os.RemoveAll(home)

	UseHome(home)
	// git looks for its global configuration in these before, or as well
	// as, HOME. Unset, both follow HOME, including the one a test sets for
	// itself.
	os.Unsetenv("GIT_CONFIG_GLOBAL")
	os.Unsetenv("XDG_CONFIG_HOME")
	// The two agent directories posthook installs hooks into that can be
	// placed outside HOME. Unset, they are under it.
	os.Unsetenv("PI_CODING_AGENT_DIR")
	os.Unsetenv("COPILOT_HOME")
	// A `git` that is posthook's shadow passes straight through.
	os.Setenv("POSTHOOK_BYPASS", "1")
	// On Windows posthook puts its post-commit hook into a repository an
	// agent event comes from. In a test the binary that would be named in
	// that hook is the test binary. A test of this switches it on and names
	// a binary with POSTHOOK_BIN.
	os.Setenv("POSTHOOK_AUTO_TRACK", "0")

	return tests()
}

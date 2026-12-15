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
)

// Run runs a package's tests under a throwaway home directory and returns
// their exit code. Call it from TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(testenv.Run(m.Run)) }
//
// A test that needs a particular home still sets one with t.Setenv; this is
// what it gets back afterwards, and what every other test starts with.
func Run(tests func() int) int {
	home, err := os.MkdirTemp("", "posthook-test-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testenv: no home directory for the tests:", err)
		return 1
	}
	defer os.RemoveAll(home)

	os.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		// Where os.UserHomeDir looks on Windows.
		os.Setenv("USERPROFILE", home)
	}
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

	return tests()
}

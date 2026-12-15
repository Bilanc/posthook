package testenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// machine makes a home directory as an installed posthook leaves one: git's
// global configuration names a template whose post-commit hook every new
// repository is given. It returns the home.
func machine(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	hooks := filepath.Join(home, "template", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "post-commit"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	config := "[init]\n\ttemplatedir = " + filepath.ToSlash(filepath.Join(home, "template")) + "\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	return home
}

// newRepoGetsTheHook reports whether a repository created now is given the
// machine's post-commit hook.
func newRepoGetsTheHook(t *testing.T) bool {
	t.Helper()
	repo := t.TempDir()
	cmd := exec.Command("git", "init", "-q", repo)
	// Plain git, also where `git` is the shadow of an installed posthook.
	cmd.Env = append(os.Environ(), "POSTHOOK_BYPASS=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	_, err := os.Stat(filepath.Join(repo, ".git", "hooks", "post-commit"))
	return err == nil
}

// unset clears a variable for the test and has it put back afterwards.
func unset(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	os.Unsetenv(key)
}

func TestRunKeepsTheMachinesGitSetupOut(t *testing.T) {
	// The three ways git can be pointed at the machine's configuration. Set
	// through t.Setenv so that what Run changes is put back after the test.
	for name, point := range map[string]func(t *testing.T, home string){
		"the home directory": func(t *testing.T, home string) {},
		"GIT_CONFIG_GLOBAL": func(t *testing.T, home string) {
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
		},
		"XDG_CONFIG_HOME": func(t *testing.T, home string) {
			xdg := filepath.Join(home, "xdg", "git")
			if err := os.MkdirAll(xdg, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(home, ".gitconfig"), filepath.Join(xdg, "config")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := machine(t)
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			unset(t, "GIT_CONFIG_GLOBAL")
			unset(t, "XDG_CONFIG_HOME")
			unset(t, "POSTHOOK_BYPASS")
			point(t, home)

			if !newRepoGetsTheHook(t) {
				t.Fatal("the machine's template does not reach a new repository, so this test shows nothing")
			}

			var during string
			var hooked bool
			code := Run(func() int {
				during = os.Getenv("HOME")
				hooked = newRepoGetsTheHook(t)
				if got := os.Getenv("POSTHOOK_BYPASS"); got != "1" {
					t.Errorf("POSTHOOK_BYPASS = %q during the tests, want 1", got)
				}
				return 7
			})

			if code != 7 {
				t.Errorf("Run returned %d, want the tests' own exit code 7", code)
			}
			if hooked {
				t.Error("a repository created during the tests was given the machine's hook")
			}
			if during == "" || during == home {
				t.Errorf("HOME during the tests was %q, the machine's own is %q", during, home)
			}
			if _, err := os.Stat(during); !os.IsNotExist(err) {
				t.Errorf("the throwaway home %s is still there after the tests (stat: %v)", during, err)
			}
		})
	}
}

// posthook finds its own directory, and the agents' it installs hooks into,
// from these. During the tests none of them may still name the machine's.
func TestRunLeavesNothingPointingOutsideTheThrowawayHome(t *testing.T) {
	theirs := t.TempDir()
	t.Setenv("HOME", theirs)
	t.Setenv("USERPROFILE", theirs)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(theirs, "pi"))
	t.Setenv("COPILOT_HOME", filepath.Join(theirs, "copilot"))
	unset(t, "GIT_CONFIG_GLOBAL")
	unset(t, "XDG_CONFIG_HOME")
	unset(t, "POSTHOOK_BYPASS")

	Run(func() int {
		home, err := os.UserHomeDir()
		if err != nil || home == theirs {
			t.Errorf("the home directory during the tests is %q (%v), the machine's own is %q", home, err, theirs)
		}
		for _, key := range []string{"PI_CODING_AGENT_DIR", "COPILOT_HOME"} {
			if value, set := os.LookupEnv(key); set {
				t.Errorf("%s is still %q during the tests", key, value)
			}
		}
		return 0
	})
}

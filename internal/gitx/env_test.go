package gitx

import (
	"path/filepath"
	"strings"
	"testing"
)

// The variables that point git at a repository are kept for commands run in
// the repository the caller means, and kept away from one this process made
// for itself.
func TestEnvOfARepositoryOfOurOwn(t *testing.T) {
	theirs, ours := t.TempDir(), t.TempDir()
	t.Setenv("GIT_DIR", filepath.Join(theirs, ".git"))
	t.Setenv("GIT_COMMON_DIR", filepath.Join(theirs, ".git"))
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(theirs, ".git", "objects"))
	t.Setenv("GIT_AUTHOR_NAME", "somebody")

	has := func(env []string, name string) bool {
		for _, e := range env {
			if strings.HasPrefix(e, name+"=") {
				return true
			}
		}
		return false
	}
	pinned := []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY"}

	forget := OwnRepository(ours + string(filepath.Separator))
	for _, name := range pinned {
		if !has(Env(theirs), name) {
			t.Errorf("%s was taken from a command in the caller's repository", name)
		}
		if has(Env(ours), name) {
			t.Errorf("%s reaches a command in a repository of our own", name)
		}
	}
	for _, dir := range []string{theirs, ours} {
		if env := Env(dir); !has(env, "GIT_AUTHOR_NAME") || !has(env, "POSTHOOK_BYPASS") {
			t.Errorf("the environment for %s lost a variable that says nothing about the repository", dir)
		}
	}

	forget()
	for _, name := range pinned {
		if !has(Env(ours), name) {
			t.Errorf("%s is still kept from a directory that is no longer marked", name)
		}
	}
}

package gitx

import (
	"path/filepath"
	"testing"
)

// A file's path in its repository is compared with the names git gives, so
// it has git's forward slashes whatever the system's separator is. The paths
// here are built with the system's own separator, as an agent reports them.
func TestRelPathInRepoIsWrittenAsGitWritesIt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	for _, c := range []struct {
		name string
		abs  string
		want string
	}{
		{"a file at the root", filepath.Join(root, "a.go"), "a.go"},
		{"a file in a directory", filepath.Join(root, "src", "a.go"), "src/a.go"},
		{"a file two directories down", filepath.Join(root, "src", "deep", "a.go"), "src/deep/a.go"},
		{"the root itself", root, "."},
		{"a file outside the repository", filepath.Join(filepath.Dir(root), "elsewhere", "a.go"), ""},
		{"the directory above", filepath.Dir(root), ""},
		{"a sibling whose name starts with the root's", root + "-copy", ""},
	} {
		if got := RelPathInRepo(root, c.abs); got != c.want {
			t.Errorf("%s: RelPathInRepo(%q, %q) = %q, want %q", c.name, root, c.abs, got, c.want)
		}
	}
}

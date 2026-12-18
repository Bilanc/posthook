//go:build windows

package commands

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// removeAfterExit hands its files to a real cmd.exe. Whether that deletes
// them, and only them, can only be seen by letting it.
func TestRemoveAfterExit(t *testing.T) {
	t.Run("a plain folder", func(t *testing.T) {
		removesOnlyWhatItIsGiven(t, t.TempDir())
	})

	// Every character here is allowed in a folder's name and means something
	// to cmd.exe: the end of a command, a variable, a group, an escape.
	t.Run("a folder whose name cmd.exe would read as a command", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "R&D 100% (new) ^x!")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		removesOnlyWhatItIsGiven(t, dir)
	})

	// cmd.exe does not take a network folder as its working directory. This
	// machine's own disk, reached as a share, is such a folder.
	t.Run("a network folder", func(t *testing.T) {
		dir := asNetworkFolder(t.TempDir())
		if dir == "" {
			t.Skip("the temporary folder is not on a lettered drive")
		}
		if _, err := os.Stat(dir); err != nil {
			t.Skipf("this machine does not serve its disk as a share: %v", err)
		}
		removesOnlyWhatItIsGiven(t, dir)
	})
}

// asNetworkFolder spells a folder on a lettered drive the way another machine
// would reach it: C:\Temp\x as \\localhost\C$\Temp\x.
func asNetworkFolder(dir string) string {
	drive := filepath.VolumeName(dir)
	if len(drive) != 2 || drive[1] != ':' {
		return ""
	}
	return `\\localhost\` + drive[:1] + `$` + dir[len(drive):]
}

// removesOnlyWhatItIsGiven has removeAfterExit delete one file in dir and
// checks that it goes and that the file beside it stays.
func removesOnlyWhatItIsGiven(t *testing.T, dir string) {
	t.Helper()
	moved := filepath.Join(dir, "posthook.exe"+oldBinaryMark+"4321")
	theirs := filepath.Join(dir, "posthook.exe.old-20261218")
	for _, path := range []string{moved, theirs} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeAfterExit([]string{moved}); err != nil {
		t.Fatal(err)
	}
	// The first try comes after about a second.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(moved); errors.Is(err, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is still there 20 seconds later", moved)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Errorf("a file that was not handed over is gone: %v", err)
	}
}

package ingest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Looks go by a file's change time and not by its modification time, because
// new content can be put in place under an old modification time. These are
// the two ways that happens, on every system the change time is read on.
func TestChangedAtShowsAFilePutInPlaceUnderAnOldModificationTime(t *testing.T) {
	switch runtime.GOOS {
	case "darwin", "linux", "windows":
	default:
		t.Skip("the change time is not read on this system")
	}
	// A file system may keep times to the second only, and stamps a file from
	// a clock that can run a little behind the one time.Now reads.
	const coarse = 1100 * time.Millisecond
	dir := t.TempDir()
	hourAgo := time.Now().Add(-time.Hour)
	clock := func(at time.Time) string { return at.Format("15:04:05.000") }

	read := func(t *testing.T, path string) time.Time {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if modified := info.ModTime(); modified.After(hourAgo.Add(coarse)) {
			t.Fatalf("test setup: %s was modified at %s, want an hour ago", filepath.Base(path), clock(modified))
		}
		at, ok := changedAt(path, info)
		if !ok {
			t.Fatalf("the change time of %s is not known", filepath.Base(path))
		}
		return at
	}

	// The way of `cp -p`, `rsync -a` and unpacking an archive: write the
	// content, then set the modification time back.
	t.Run("written, then given an old modification time", func(t *testing.T) {
		path := filepath.Join(dir, "copied.txt")
		began := time.Now()
		writeFile(t, path, "new content\n")
		if err := os.Chtimes(path, hourAgo, hourAgo); err != nil {
			t.Fatal(err)
		}
		if at := read(t, path); at.Before(began.Add(-coarse)) {
			t.Errorf("changed at %s, want about %s: the old modification time hid the write", clock(at), clock(began))
		}
	})

	// The way of `mv`: the file was finished some time ago and is renamed to
	// the name now.
	t.Run("moved to the name with an old modification time", func(t *testing.T) {
		staged := filepath.Join(dir, "staged.txt")
		path := filepath.Join(dir, "moved.txt")
		writeFile(t, path, "old content\n")
		writeFile(t, staged, "new content\n")
		if err := os.Chtimes(staged, hourAgo, hourAgo); err != nil {
			t.Fatal(err)
		}
		// Long enough that the move is told apart from the writes above.
		time.Sleep(2 * coarse)
		moved := time.Now()
		if err := os.Rename(staged, path); err != nil {
			t.Fatal(err)
		}
		if at := read(t, path); at.Before(moved.Add(-coarse)) {
			t.Errorf("changed at %s, want about %s: the move does not show", clock(at), clock(moved))
		}
	})

	t.Run("a file that is not there", func(t *testing.T) {
		there := filepath.Join(dir, "there.txt")
		writeFile(t, there, "content\n")
		info, err := os.Lstat(there)
		if err != nil {
			t.Fatal(err)
		}
		// Elsewhere the answer is in info, whatever the path. On Windows the
		// file is asked, and a file that is gone has no answer.
		if _, ok := changedAt(filepath.Join(dir, "gone.txt"), info); ok && runtime.GOOS == "windows" {
			t.Error("a change time was given for a file that does not exist")
		}
	})
}

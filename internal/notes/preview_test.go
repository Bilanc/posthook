package notes

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bilanc/posthook/internal/paths"
)

// A dry run reads the notes from a preview: a repository of its own that
// holds them as a fetch would leave them. Making one moves no ref of the
// repository it is made for.

func refsOf(t *testing.T, dir string) string {
	t.Helper()
	return git(t, dir, "for-each-ref", "--format=%(refname) %(objectname)")
}

func TestPreviewHoldsWhatAFetchWouldLeaveAndMovesNoRef(t *testing.T) {
	alone(t)
	remote, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")

	// a tracks the remote's notes, as posthook sets a repository up, and
	// has a derived note nobody has seen. The remote gets a recorded one
	// for the same commit: the one a fetch would put in its place.
	mustFetch(t, a)
	EnsureRefspec(a, "origin")
	addNote(t, a, sha, derived(sha, 9, "from-a"))
	addNote(t, b, sha, recorded(sha, 3, "from-b"))
	mustPush(t, b)
	remoteTip := git(t, remote, "rev-parse", paths.NotesRef)

	before := refsOf(t, a)
	scratch, discard, err := Preview(a, "origin")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if got := showNote(t, scratch, sha); got != recorded(sha, 3, "from-b") {
		t.Errorf("the preview has %s, a fetch would leave the remote's recorded note", got)
	}
	if got := git(t, scratch, "rev-parse", TrackingRef); got != remoteTip {
		t.Errorf("the preview's tracking ref is %s, the remote's notes are at %s", got, remoteTip)
	}
	if got := Unpublished(scratch, []string{sha}); len(got) != 0 {
		t.Errorf("the preview calls %v unpublished", got)
	}
	discard()
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Error("the preview is still there after discard")
	}
	if after := refsOf(t, a); after != before {
		t.Errorf("the preview changed the refs of the repository:\n before:\n%s\n after:\n%s", before, after)
	}
	if got := showNote(t, a, sha); got != derived(sha, 9, "from-a") {
		t.Errorf("the preview replaced the local note: %s", got)
	}

	// And the fetch does leave what the preview showed.
	mustFetch(t, a)
	if got := showNote(t, a, sha); got != recorded(sha, 3, "from-b") {
		t.Errorf("after a fetch a has %s", got)
	}
}

func TestPreviewOfARemoteWithoutNotes(t *testing.T) {
	alone(t)
	_, a, _ := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")

	// Nothing anywhere: an empty preview, and no notes ref made here.
	scratch, discard, err := Preview(a, "origin")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if RefExists(scratch, paths.NotesRef) || RefExists(scratch, TrackingRef) {
		t.Error("the preview has notes that are nowhere")
	}
	discard()
	if RefExists(a, paths.NotesRef) || RefExists(a, TrackingRef) {
		t.Error("the preview made a notes ref")
	}

	// Notes here only: the preview has them, and they are unpublished.
	addNote(t, a, sha, derived(sha, 4, "from-a"))
	before := refsOf(t, a)
	scratch, discard, err = Preview(a, "origin")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	defer discard()
	if got := showNote(t, scratch, sha); got != derived(sha, 4, "from-a") {
		t.Errorf("the preview has %q", got)
	}
	if got := Unpublished(scratch, []string{sha}); len(got) != 1 || got[0] != sha {
		t.Errorf("the preview calls %v unpublished, want the commit with a note the remote lacks", got)
	}
	if after := refsOf(t, a); after != before {
		t.Errorf("the preview changed the refs of the repository:\n before:\n%s\n after:\n%s", before, after)
	}
}

// With GIT_DIR set git works on that repository wherever it is run, so the
// merge meant for the preview would be made in the real one. No preview
// then.
func TestPreviewRefusesWhenGitIsPinnedToARepository(t *testing.T) {
	alone(t)
	_, a, _ := setup(t)
	t.Setenv("GIT_DIR", filepath.Join(a, ".git"))
	if scratch, _, err := Preview(a, "origin"); err == nil {
		t.Errorf("a preview was made at %s with GIT_DIR set", scratch)
	}
}

func TestUnpublishedIsWhatThePushWouldBring(t *testing.T) {
	alone(t)
	_, a, b := setup(t)
	git(t, a, "commit", "-q", "--allow-empty", "-m", "two")
	first, second := git(t, a, "rev-parse", "HEAD~1"), git(t, a, "rev-parse", "HEAD")

	addNote(t, a, first, recorded(first, 3, "from-a"))
	mustPush(t, a)
	mustFetch(t, a)
	addNote(t, a, second, derived(second, 5, "from-a"))
	if got := Unpublished(a, []string{first, second}); len(got) != 1 || got[0] != second {
		t.Errorf("unpublished: %v, want only the note written after the push", got)
	}
	mustPush(t, a)
	mustFetch(t, a)
	if got := Unpublished(a, []string{first, second}); len(got) != 0 {
		t.Errorf("unpublished after the push: %v", got)
	}
	// A clone with no notes of its own has nothing to publish.
	if got := Unpublished(b, []string{first, second}); len(got) != 0 {
		t.Errorf("unpublished in a clone without notes: %v", got)
	}
}

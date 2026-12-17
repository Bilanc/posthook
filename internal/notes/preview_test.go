package notes

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bilanc/posthook/internal/gitx"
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
	scratch, published, discard, err := Preview(a, "origin")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if got := showNote(t, scratch, sha); got != recorded(sha, 3, "from-b") {
		t.Errorf("the preview has %s, a fetch would leave the remote's recorded note", got)
	}
	if got := git(t, scratch, "rev-parse", TrackingRef); got != remoteTip || published != remoteTip {
		t.Errorf("the preview's tracking ref is %s and it calls %s published, the remote's notes are at %s", got, published, remoteTip)
	}
	if got := Unpublished(scratch, []string{sha}, published); len(got) != 0 {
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
	scratch, published, discard, err := Preview(a, "origin")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if RefExists(scratch, paths.NotesRef) || RefExists(scratch, TrackingRef) || published != "" {
		t.Errorf("the preview has notes that are nowhere (published: %q)", published)
	}
	discard()
	if RefExists(a, paths.NotesRef) || RefExists(a, TrackingRef) {
		t.Error("the preview made a notes ref")
	}

	// Notes here only: the preview has them, and they are unpublished.
	addNote(t, a, sha, derived(sha, 4, "from-a"))
	before := refsOf(t, a)
	scratch, published, discard, err = Preview(a, "origin")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	defer discard()
	if got := showNote(t, scratch, sha); got != derived(sha, 4, "from-a") {
		t.Errorf("the preview has %q", got)
	}
	if got := Unpublished(scratch, []string{sha}, published); len(got) != 1 || got[0] != sha {
		t.Errorf("the preview calls %v unpublished, want the commit with a note the remote lacks", got)
	}
	if after := refsOf(t, a); after != before {
		t.Errorf("the preview changed the refs of the repository:\n before:\n%s\n after:\n%s", before, after)
	}
}

// A variable that points git at a repository points it at the one the
// preview is made for: set in a hook, or by the user. It must not reach the
// commands meant for the preview. With GIT_DIR they would make the merge in
// the real repository, on its notes refs. With GIT_COMMON_DIR they would
// read its configuration and write the merge into its object store.
func TestPreviewWhenGitIsPinnedToTheRepository(t *testing.T) {
	for _, pinned := range [][]string{{"GIT_DIR"}, {"GIT_COMMON_DIR"}, {"GIT_DIR", "GIT_COMMON_DIR"}} {
		t.Run(strings.Join(pinned, " and "), func(t *testing.T) {
			alone(t)
			_, a, b := setup(t)
			sha := git(t, a, "rev-parse", "HEAD")
			mustFetch(t, a)
			EnsureRefspec(a, "origin")
			addNote(t, a, sha, derived(sha, 9, "from-a"))
			addNote(t, b, sha, recorded(sha, 3, "from-b"))
			mustPush(t, b)
			before := refsOf(t, a)

			// Only around the calls under test: the helpers of this file run
			// git in other repositories too, and inherit the environment.
			for _, name := range pinned {
				t.Setenv(name, filepath.Join(a, ".git"))
			}
			scratch, published, discard, err := Preview(a, "origin")
			var unpublished []string
			merged, note := "", ""
			if err == nil {
				// The later reads, as a dry run makes them.
				unpublished = Unpublished(scratch, []string{sha}, published)
				merged = gitx.Run(scratch, "rev-parse", "--verify", "--quiet", paths.NotesRef)
				note = gitx.Run(scratch, "notes", "--ref="+paths.NotesRef, "show", sha)
			}
			for _, name := range pinned {
				os.Unsetenv(name)
			}
			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			defer discard()

			if note != recorded(sha, 3, "from-b") || len(unpublished) != 0 {
				t.Errorf("read from the preview: note %s, unpublished %v; want what a fetch would leave", note, unpublished)
			}
			if after := refsOf(t, a); after != before {
				t.Errorf("the preview changed the refs of the repository:\n before:\n%s\n after:\n%s", before, after)
			}
			if got := showNote(t, a, sha); got != derived(sha, 9, "from-a") {
				t.Errorf("the preview replaced the local note: %s", got)
			}
			// The merge was made in the preview, and stayed there.
			if merged == "" || merged == git(t, a, "rev-parse", paths.NotesRef) {
				t.Fatalf("the preview's notes ref is at %q, want a merge of its own", merged)
			}
			if have, _ := gitx.HasObject(a, merged); have {
				t.Error("the preview's merge was written into the repository's object store")
			}
		})
	}
}

// The tracking ref is one for all remotes. After a fetch from a remote
// without notes it still holds what the last remote had, and says nothing
// about this one: a fork that has no notes yet lacks every note here.
func TestUnpublishedIsAskedOfTheRemoteNotOfTheTrackingRef(t *testing.T) {
	alone(t)
	upstream, a, _ := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")
	fork := filepath.Join(filepath.Dir(upstream), "fork.git")
	git(t, filepath.Dir(upstream), "init", "-q", "--bare", "-b", "main", fork)
	git(t, a, "remote", "add", "fork", fork)
	git(t, a, "push", "-q", "fork", "HEAD:main")

	// The note is on the first remote, and the tracking ref has it.
	addNote(t, a, sha, derived(sha, 5, "from-a"))
	mustPush(t, a)
	mustFetch(t, a)
	if showNote(t, upstream, sha) == "" || git(t, a, "rev-parse", TrackingRef) != git(t, a, "rev-parse", paths.NotesRef) {
		t.Fatal("test setup: the note is not on the first remote and in the tracking ref")
	}

	there, err := Published(a, "origin")
	if err != nil || there == "" {
		t.Fatalf("published on the remote that has the note: %q, %v", there, err)
	}
	if got := Unpublished(a, []string{sha}, there); len(got) != 0 {
		t.Errorf("unpublished on the remote that has the note: %v", got)
	}

	// A fetch from the fork leaves the tracking ref as it was.
	if err := Fetch(a, "fork"); err != nil {
		t.Fatal(err)
	}
	before := refsOf(t, a)
	onFork, err := Published(a, "fork")
	if err != nil || onFork != "" {
		t.Fatalf("published on a remote without notes: %q, %v", onFork, err)
	}
	if got := Unpublished(a, []string{sha}, onFork); len(got) != 1 || got[0] != sha {
		t.Errorf("unpublished on a remote without notes: %v, want the commit", got)
	}
	// A dry run asks the same way.
	scratch, published, discard, err := Preview(a, "fork")
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	defer discard()
	if got := Unpublished(scratch, []string{sha}, published); published != "" || len(got) != 1 {
		t.Errorf("in a preview for a remote without notes: published %q, unpublished %v", published, got)
	}
	if after := refsOf(t, a); after != before {
		t.Errorf("asking moved a ref:\n before:\n%s\n after:\n%s", before, after)
	}

	// Pushed there, it is published there.
	if err := Push(a, "fork"); err != nil {
		t.Fatal(err)
	}
	if onFork, err = Published(a, "fork"); err != nil || onFork == "" {
		t.Fatalf("published on the fork after the push: %q, %v", onFork, err)
	}
	if got := Unpublished(a, []string{sha}, onFork); len(got) != 0 {
		t.Errorf("unpublished on the fork after the push: %v", got)
	}
}

func TestUnpublishedIsWhatThePushWouldBring(t *testing.T) {
	alone(t)
	_, a, b := setup(t)
	git(t, a, "commit", "-q", "--allow-empty", "-m", "two")
	first, second := git(t, a, "rev-parse", "HEAD~1"), git(t, a, "rev-parse", "HEAD")
	published := func(dir string) string {
		t.Helper()
		tip, err := Published(dir, "origin")
		if err != nil {
			t.Fatal(err)
		}
		return tip
	}

	addNote(t, a, first, recorded(first, 3, "from-a"))
	mustPush(t, a)
	addNote(t, a, second, derived(second, 5, "from-a"))
	if got := Unpublished(a, []string{first, second}, published(a)); len(got) != 1 || got[0] != second {
		t.Errorf("unpublished: %v, want only the note written after the push", got)
	}
	mustPush(t, a)
	if got := Unpublished(a, []string{first, second}, published(a)); len(got) != 0 {
		t.Errorf("unpublished after the push: %v", got)
	}
	// A clone with no notes of its own has nothing to publish.
	if got := Unpublished(b, []string{first, second}, published(b)); len(got) != 0 {
		t.Errorf("unpublished in a clone without notes: %v", got)
	}
}

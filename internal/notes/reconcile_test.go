package notes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/testenv"
)

// A note recorded for a commit has one writer. A derived note (`posthook
// notes carry`) can be written by any machine, and two machines can write
// different ones for the same commit. These tests check that every clone
// ends up reading the same note, whichever pushed first.

// alone gives the test a home of its own, so no machine-wide git
// configuration (a name, a template directory with hooks) reaches it.
func alone(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	testenv.SetHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("POSTHOOK_BYPASS", "1")
}

// recorded is a note as a commit's own machine writes it; derived is one
// worked out from other commits. Both credit lines 1..lines of f.txt.
func recorded(sha string, lines int, session string) string {
	return fmt.Sprintf(`{"v":2,"commit":%q,"files":{"f.txt":[{"lines":"1-%d","agent":"claude-code","session":%q,"ts":"2026-11-27T10:00:00Z"}]}}`, sha, lines, session)
}

func derived(sha string, lines int, session string) string {
	return fmt.Sprintf(`{"v":2,"commit":%q,"files":{"f.txt":[{"lines":"1-%d","agent":"claude-code","session":%q,"ts":"2026-11-27T10:00:00Z"}]},"carried":["1111111111111111111111111111111111111111"]}`, sha, lines, session)
}

func mustFetch(t *testing.T, dir string) {
	t.Helper()
	if err := Fetch(dir, "origin"); err != nil {
		t.Fatalf("fetch in %s: %v", filepath.Base(dir), err)
	}
}

func mustPush(t *testing.T, dir string) {
	t.Helper()
	if err := Push(dir, "origin"); err != nil {
		t.Fatalf("push from %s: %v", filepath.Base(dir), err)
	}
}

func TestADerivedNoteGivesWayToARecordedOne(t *testing.T) {
	alone(t)
	remote, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")

	addNote(t, a, sha, derived(sha, 9, "from-a"))
	addNote(t, b, sha, recorded(sha, 3, "from-b"))
	mustPush(t, b)

	mustFetch(t, a)
	if got := showNote(t, a, sha); got != recorded(sha, 3, "from-b") {
		t.Fatalf("a kept its derived note over the remote's recorded one: %s", got)
	}
	mustPush(t, a)
	if got := showNote(t, remote, sha); got != recorded(sha, 3, "from-b") {
		t.Fatalf("the remote lost the recorded note: %s", got)
	}
}

func TestARecordedNoteIsNeverReplaced(t *testing.T) {
	alone(t)
	remote, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")

	// The remote has a derived note that credits more; a has the commit's
	// own.
	addNote(t, b, sha, derived(sha, 9, "from-b"))
	mustPush(t, b)
	addNote(t, a, sha, recorded(sha, 3, "from-a"))
	mustFetch(t, a)
	if got := showNote(t, a, sha); got != recorded(sha, 3, "from-a") {
		t.Fatalf("a's recorded note was replaced: %s", got)
	}

	// It goes up, and the machine that derived one takes it.
	mustPush(t, a)
	if got := showNote(t, remote, sha); got != recorded(sha, 3, "from-a") {
		t.Fatalf("the remote does not have the recorded note: %s", got)
	}
	mustFetch(t, b)
	if got := showNote(t, b, sha); got != recorded(sha, 3, "from-a") {
		t.Fatalf("b kept its derived note: %s", got)
	}
}

// Two machines derive different notes for one commit: one had all of the
// original commits, the other some. Whoever pushes first, both end up with
// the one that credits more.
func TestTwoDerivedNotesConvergeOnTheOneThatCreditsMore(t *testing.T) {
	for _, order := range []string{"the fuller one first", "the fuller one last"} {
		t.Run(order, func(t *testing.T) {
			alone(t)
			remote, a, b := setup(t)
			sha := git(t, a, "rev-parse", "HEAD")
			fuller, partial := derived(sha, 9, "full"), derived(sha, 4, "partial")
			addNote(t, a, sha, fuller)
			addNote(t, b, sha, partial)

			first, second := a, b
			if order == "the fuller one last" {
				first, second = b, a
			}
			mustPush(t, first)
			mustPush(t, second)
			mustFetch(t, first)
			for name, dir := range map[string]string{"a": a, "b": b, "the remote": remote} {
				if got := showNote(t, dir, sha); got != fuller {
					t.Errorf("%s has %s", name, got)
				}
			}
		})
	}
}

// Two derived notes that credit as much as each other: the one that is
// already on the remote stays, so nobody's notes are rewritten for nothing.
func TestOfTwoDerivedNotesOfTheSameSizeThePublishedOneStays(t *testing.T) {
	alone(t)
	remote, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")
	published, mine := derived(sha, 5, "from-a"), derived(sha, 5, "from-b")
	addNote(t, a, sha, published)
	addNote(t, b, sha, mine)

	mustPush(t, a)
	mustFetch(t, b)
	if got := showNote(t, b, sha); got != published {
		t.Fatalf("b kept its own note over the published one: %s", got)
	}
	mustPush(t, b)
	mustFetch(t, a)
	for name, dir := range map[string]string{"a": a, "b": b, "the remote": remote} {
		if got := showNote(t, dir, sha); got != published {
			t.Errorf("%s has %s", name, got)
		}
	}
}

// Notes only one side has moved need no reconciling: a clone that is behind
// takes what the remote says, and a clone that is ahead keeps what it has.
func TestACloneThatIsOnlyBehindOrOnlyAheadIsLeftToTheMerge(t *testing.T) {
	alone(t)
	remote, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")
	addNote(t, a, sha, recorded(sha, 3, "first"))
	mustPush(t, a)
	mustFetch(t, b)

	// a writes the note again (posthook does when a commit is attributed
	// again) and has not pushed: ahead of the remote, and it keeps its own.
	addNote(t, a, sha, recorded(sha, 4, "second"))
	mustFetch(t, a)
	if got := showNote(t, a, sha); got != recorded(sha, 4, "second") {
		t.Fatalf("a clone ahead of the remote lost its note: %s", got)
	}
	// Pushed, b is behind and takes it.
	mustPush(t, a)
	mustFetch(t, b)
	if got := showNote(t, b, sha); got != recorded(sha, 4, "second") {
		t.Fatalf("a clone behind the remote did not take its note: %s", got)
	}
	if got := showNote(t, remote, sha); got != recorded(sha, 4, "second") {
		t.Fatalf("the remote has %s", got)
	}
}

// Reconciling one commit's notes leaves every other note where it was, on
// both sides, and the push that follows is still a fast-forward.
func TestReconcilingLeavesOtherNotesAlone(t *testing.T) {
	alone(t)
	_, a, b := setup(t)
	one := git(t, a, "rev-parse", "HEAD")
	git(t, a, "commit", "-q", "--allow-empty", "-m", "two")
	git(t, a, "commit", "-q", "--allow-empty", "-m", "three")
	two, three := git(t, a, "rev-parse", "HEAD~1"), git(t, a, "rev-parse", "HEAD")
	git(t, a, "push", "-q", "origin", "HEAD:main")
	git(t, b, "pull", "-q", "origin", "main")

	addNote(t, a, one, derived(one, 2, "from-a"))
	addNote(t, a, two, recorded(two, 2, "only-a"))
	addNote(t, b, one, recorded(one, 7, "from-b"))
	addNote(t, b, three, recorded(three, 1, "only-b"))
	mustPush(t, b)
	mustPush(t, a)
	mustFetch(t, b)

	for name, dir := range map[string]string{"a": a, "b": b} {
		if got := showNote(t, dir, one); got != recorded(one, 7, "from-b") {
			t.Errorf("%s: the contested commit has %s", name, got)
		}
		if got := showNote(t, dir, two); got != recorded(two, 2, "only-a") {
			t.Errorf("%s: a's own note reads %s", name, got)
		}
		if got := showNote(t, dir, three); got != recorded(three, 1, "only-b") {
			t.Errorf("%s: b's own note reads %s", name, got)
		}
	}
}

// A CI runner has no user.name and user.email. Writing a note and merging
// notes both commit to the notes ref, and both have to work there.
func TestNotesAreCommittedWhereGitHasNoIdentity(t *testing.T) {
	alone(t)
	remote, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")
	git(t, a, "commit", "-q", "--allow-empty", "-m", "two")
	other := git(t, a, "rev-parse", "HEAD")
	git(t, a, "push", "-q", "origin", "HEAD:main")
	addNote(t, a, other, recorded(other, 2, "from-a"))
	mustPush(t, a)

	// b is the runner: git may not make a name up, and none is configured.
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	git(t, b, "config", "user.useConfigOnly", "true")
	git(t, b, "fetch", "-q", "origin", "main")
	plain := exec.Command("git", "notes", "--ref="+paths.NotesRef, "add", "-m", "x", sha)
	plain.Dir = b
	plain.Env = append(os.Environ(), "POSTHOOK_BYPASS=1")
	if err := plain.Run(); err == nil {
		t.Fatal("test setup: git committed a note without an identity")
	}

	if err := Add(b, sha, []byte(derived(sha, 3, "ci"))); err != nil {
		t.Fatalf("add a note without an identity: %v", err)
	}
	if err := Add(b, sha, []byte(derived(sha, 8, "ci-again"))); err == nil {
		t.Fatal("Add replaced a note that was there")
	}
	// The remote has a note b does not: a real merge, which commits.
	mustPush(t, b)
	if got := showNote(t, remote, sha); got != derived(sha, 3, "ci") {
		t.Fatalf("the remote has %q for the runner's commit", got)
	}
	if got := showNote(t, remote, other); got != recorded(other, 2, "from-a") {
		t.Fatalf("the remote has %q for a's commit", got)
	}
	if who := git(t, b, "log", "-1", "--format=%an <%ae>", paths.NotesRef); !strings.HasPrefix(who, "posthook ") {
		t.Errorf("the merge was committed as %q", who)
	}
}

// The commits of a branch that was merged and deleted are on no branch, but
// the host keeps them under a ref of its own and hands them out by name.
func TestFetchCommitsBringsTheCommitsOfADeletedBranch(t *testing.T) {
	alone(t)
	remote, a, _ := setup(t)
	git(t, a, "checkout", "-q", "-b", "feature")
	git(t, a, "commit", "-q", "--allow-empty", "-m", "on the branch")
	kept := git(t, a, "rev-parse", "HEAD")
	git(t, a, "push", "-q", "origin", "HEAD:refs/merge-requests/1/head")
	git(t, a, "commit", "-q", "--allow-empty", "-m", "never pushed")
	never := git(t, a, "rev-parse", "HEAD")

	// A clone over the wire has only what the branches reach.
	late := filepath.Join(t.TempDir(), "late")
	git(t, filepath.Dir(late), "clone", "-q", "file://"+remote, late)
	has := func(sha string) bool {
		cmd := exec.Command("git", "cat-file", "-e", sha+"^{commit}")
		cmd.Dir = late
		return cmd.Run() == nil
	}
	if has(kept) {
		t.Fatal("test setup: the clone already has the branch's commit")
	}

	// One the remote has, one it never had, and something that is no name.
	if got := FetchCommits(late, "origin", []string{never, kept, "not-a-commit"}); got != 1 {
		t.Errorf("FetchCommits says the clone has %d of the commits, want 1", got)
	}
	if !has(kept) {
		t.Error("the commit the remote keeps was not fetched")
	}
	if has(never) {
		t.Error("a commit the remote never had turned up")
	}
	if got := FetchCommits(late, "origin", nil); got != 0 {
		t.Errorf("FetchCommits of nothing says %d", got)
	}
}

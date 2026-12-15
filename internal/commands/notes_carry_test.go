package commands

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/bilanc/posthook/internal/notes"
	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/store"
)

// These tests run `posthook notes carry` the way a CI job does: in a clone
// of its own, made after the host merged a branch and deleted it, with no
// posthook database. The note it writes and pushes then has to be what a
// teammate's fresh clone and the author's own checkout read.

// keepMergeRequest keeps a pushed branch's commits on the host after the
// branch is gone, as GitLab does under refs/merge-requests and GitHub under
// refs/pull.
func (h *gitHost) keepMergeRequest(branch string, number string) {
	h.t.Helper()
	h.git("fetch", "-q", "origin")
	h.git("push", "-q", "origin", "refs/remotes/origin/"+branch+":refs/merge-requests/"+number+"/head")
}

// ciClone is the checkout a CI job gets: everything on the branches, none of
// the commits of a deleted branch, no notes, nobody's name configured.
func ciClone(t *testing.T, remote string, args ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ci")
	blameGit(t, filepath.Dir(dir), append(append([]string{"clone", "-q"}, args...), "file://"+remote, dir)...)
	// git must not make an identity up from the machine's user: a container
	// has none to make one from.
	blameGit(t, dir, "config", "user.useConfigOnly", "true")
	return dir
}

func carryIn(t *testing.T, dir string, opts carryOptions) []carriedCommit {
	t.Helper()
	if opts.remote == "" {
		opts.remote = "origin"
	}
	done, err := runNotesCarry(dir, opts)
	if err != nil {
		t.Fatalf("notes carry: %v", err)
	}
	return done
}

func hasObject(dir, sha string) bool {
	cmd := exec.Command("git", "cat-file", "-e", sha+"^{commit}")
	cmd.Dir = dir
	return cmd.Run() == nil
}

// teammateClone is a clone made on another machine after everything
// happened: its own home, an empty database, main and the notes.
func teammateClone(t *testing.T, remote string) string {
	t.Helper()
	_ = store.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	if err := os.MkdirAll(filepath.Join(home, ".posthook"), 0o755); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(home, "clone")
	blameGit(t, home, "clone", "-q", "file://"+remote, clone)
	if err := notes.Fetch(clone, "origin"); err != nil {
		t.Fatal(err)
	}
	return clone
}

// derivedNote reports whether the commit's note is one carry wrote.
func derivedNote(t *testing.T, dir, sha string) bool {
	t.Helper()
	note := readNote(t, dir, sha)
	return note.Derived()
}

func carriedShas(done []carriedCommit) []string {
	var out []string
	for _, c := range done {
		out = append(out, c.sha)
	}
	return out
}

func TestNotesCarryAfterASquashMerge(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "ci-squash")
	host := newGitHost(t, home, remote)

	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentWrite(t, "ci-s1", repo, "Model/Helper.php", helperFile)
	original := commitRecorded(t, repo, "Add Helper")
	blameWrite(t, filepath.Join(repo, "Model/Helper.php"), strings.Replace(helperFile, "return 2;", "return 2; // by hand", 1))
	commitRecorded(t, repo, "Fix two()")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	if err := notes.Push(repo, "origin"); err != nil {
		t.Fatal(err)
	}
	attributedBefore := attributedLines(t, original)

	host.keepMergeRequest("feature", "1")
	before := host.commitOnMain("README.md", "# ci-squash\n\nmoved on\n", "main moves")
	squash := host.squashMerge("feature")

	// The CI job of the merge.
	ci := ciClone(t, remote)
	if hasObject(ci, original) {
		t.Fatal("test setup: the CI clone has the commits of the deleted branch")
	}
	done := carryIn(t, ci, carryOptions{commits: before + ".." + squash})
	if len(done) != 1 || done[0].sha != squash || done[0].lines != 13 {
		t.Fatalf("carried %+v, want the squash commit with 13 lines", done)
	}
	note := readNote(t, remote, squash)
	if note.Commit != squash || len(note.Carried) != 1 || note.Carried[0] != original {
		t.Errorf("the pushed note is for %s and carries %v, want %s carrying [%s]", note.Commit, note.Carried, squash, original)
	}
	// The original's note is untouched.
	if n := readNote(t, remote, original); n.Derived() {
		t.Error("the original commit's note was replaced by a derived one")
	}

	// Again: nothing left to do, nothing changes on the remote.
	tip := blameGit(t, remote, "rev-parse", paths.NotesRef)
	if again := carryIn(t, ciClone(t, remote), carryOptions{}); len(again) != 0 {
		t.Errorf("a second run carried %+v", again)
	}
	if now := blameGit(t, remote, "rev-parse", paths.NotesRef); now != tip {
		t.Error("a second run moved the notes ref")
	}

	// The author pulls. The note arrives with the notes the pull fetches,
	// and nothing about the commit is recorded.
	pullMain(t, repo)
	if err := notes.Fetch(repo, "origin"); err != nil {
		t.Fatal(err)
	}
	if !derivedNote(t, repo, squash) {
		t.Error("the author's notes do not have the derived note after a fetch")
	}
	wantAILines(t, "the author's blame on main", aiLines(t, repo, "Model/Helper.php"), "ci-s1", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 14)
	if n := recordedCommits(t, squash); n != 0 {
		t.Errorf("the squash commit was recorded %d time(s)", n)
	}
	if after := attributedLines(t, original); after != attributedBefore || after == 0 {
		t.Errorf("the branch commit is attributed %d lines, %d before the merge", after, attributedBefore)
	}

	// A teammate who cloned after the branch was deleted has no commit to
	// derive anything from, and reads the note.
	mate := teammateClone(t, remote)
	if hasObject(mate, original) {
		t.Fatal("test setup: the teammate's clone has the commits of the deleted branch")
	}
	wantAILines(t, "a teammate's blame on main", aiLines(t, mate, "Model/Helper.php"), "ci-s1", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 14)
}

func TestNotesCarryAfterARebaseMergeAndACherryPick(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "ci-rebase")
	host := newGitHost(t, home, remote)
	blameWrite(t, filepath.Join(repo, "list.txt"), "one\ntwo\nthree\n")
	blameGit(t, repo, "add", "-A")
	blameGit(t, repo, "commit", "-q", "-m", "add list")
	blameGit(t, repo, "push", "-q", "origin", "main")

	// A branch of two commits by two sessions, to be rebased onto main.
	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentEdit(t, "ci-r1", repo, "list.txt", "three\n", "three\nfour, by the agent\nfive, by the agent\n")
	first := commitRecorded(t, repo, "four and five")
	agentEdit(t, "ci-r2", repo, "list.txt", "five, by the agent\n", "five, by the agent\nsix, by the agent\n")
	blameWrite(t, filepath.Join(repo, "list.txt"), "one\ntwo\nthree\nfour, by the agent\nfive, by the agent\nsix, by the agent\nseven, by hand\n")
	second := commitRecorded(t, repo, "six and seven")
	blameGit(t, repo, "push", "-q", "origin", "feature")

	// A long-lived branch, one commit of which is cherry-picked.
	blameGit(t, repo, "checkout", "-q", "-b", "develop", "main")
	agentWrite(t, "ci-p1", repo, "fix.txt", "fix one\nfix two\nfix three\n")
	blameWrite(t, filepath.Join(repo, "fix.txt"), "fix one\nfix two\nfix three\nand one by hand\n")
	fix := commitRecorded(t, repo, "the fix")
	blameGit(t, repo, "push", "-q", "origin", "develop")
	if err := notes.Push(repo, "origin"); err != nil {
		t.Fatal(err)
	}

	host.keepMergeRequest("feature", "7")
	host.commitOnMain("list.txt", "zero, on main\none\ntwo\nthree\n", "main moves")
	made := host.pick(first, second, fix)
	host.git("push", "-q", "origin", "--delete", "feature")

	// No --commits: the newest commits of HEAD that have no note.
	done := carryIn(t, ciClone(t, remote), carryOptions{})
	got, want := carriedShas(done), append([]string(nil), made...)
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("carried %v, want the three commits the host made %v", got, want)
	}

	mate := teammateClone(t, remote)
	lines := aiLines(t, mate, "list.txt")
	for line, session := range map[int]string{5: "ci-r1", 6: "ci-r1", 7: "ci-r2"} {
		if lines[line] != session {
			t.Errorf("list.txt line %d is credited to %q, want %q (all: %v)", line, lines[line], session, lines)
		}
	}
	if len(lines) != 3 {
		t.Errorf("list.txt agent lines %v, want 5, 6 and 7", lines)
	}
	wantAILines(t, "the cherry-picked file", aiLines(t, mate, "fix.txt"), "ci-p1", 1, 2, 3)
}

func TestNotesCarryAfterASquashOfABranchThatMergedMain(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "ci-merged")
	host := newGitHost(t, home, remote)
	blameWrite(t, filepath.Join(repo, "list.txt"), "one\ntwo\nthree\nfour\nfive\n")
	blameGit(t, repo, "add", "-A")
	blameGit(t, repo, "commit", "-q", "-m", "add list")
	blameGit(t, repo, "push", "-q", "origin", "main")

	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentEdit(t, "ci-m1", repo, "list.txt", "two\n", "two\nagent, before the merge\n")
	commitRecorded(t, repo, "agent, first")
	host.commitOnMain("list.txt", "zero, on main\none\ntwo\nthree\nfour\nfive\nsix, on main\n", "main moves")
	blameGit(t, repo, "fetch", "-q", "origin")
	blameGit(t, repo, "merge", "-q", "--no-edit", "origin/main")
	agentEdit(t, "ci-m2", repo, "list.txt", "four\n", "four\nagent, after the merge\nand again\n")
	commitRecorded(t, repo, "agent, second")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	if err := notes.Push(repo, "origin"); err != nil {
		t.Fatal(err)
	}

	host.keepMergeRequest("feature", "3")
	squash := host.squashMerge("feature")

	done := carryIn(t, ciClone(t, remote), carryOptions{})
	if len(done) != 1 || done[0].sha != squash || done[0].lines != 3 || done[0].from != 2 {
		t.Fatalf("carried %+v, want the squash commit with 3 lines from 2 commits", done)
	}
	// zero / one / two / AGENT / three / four / AGENT / AGENT / five / six
	got := aiLines(t, teammateClone(t, remote), "list.txt")
	want := map[int]string{4: "ci-m1", 7: "ci-m2", 8: "ci-m2"}
	if len(got) != len(want) {
		t.Fatalf("agent lines on main: %v, want %v", got, want)
	}
	for line, session := range want {
		if got[line] != session {
			t.Errorf("line %d is credited to %q, want %q (all: %v)", line, got[line], session, got)
		}
	}
}

func TestNotesCarryWritesOnlyWhatItIsAskedTo(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "ci-flags")
	host := newGitHost(t, home, remote)
	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentWrite(t, "ci-f1", repo, "f.txt", "one\ntwo\nthree\n")
	commitRecorded(t, repo, "add f")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	if err := notes.Push(repo, "origin"); err != nil {
		t.Fatal(err)
	}
	host.keepMergeRequest("feature", "1")
	squash := host.squashMerge("feature")
	tip := blameGit(t, remote, "rev-parse", paths.NotesRef)

	// --dry-run says what it would do and writes nothing anywhere.
	ci := ciClone(t, remote)
	if done := carryIn(t, ci, carryOptions{dryRun: true}); len(done) != 1 || done[0].sha != squash {
		t.Fatalf("a dry run reported %+v, want the squash commit", done)
	}
	if hasNote(ci, squash) || hasNote(remote, squash) {
		t.Fatal("a dry run wrote a note")
	}

	// --no-push writes here and leaves the remote alone.
	if done := carryIn(t, ci, carryOptions{noPush: true}); len(done) != 1 {
		t.Fatalf("carried %+v, want the squash commit", done)
	}
	if !hasNote(ci, squash) {
		t.Error("--no-push did not write the note locally")
	}
	if hasNote(remote, squash) || blameGit(t, remote, "rev-parse", paths.NotesRef) != tip {
		t.Error("--no-push pushed")
	}

	// A range whose left side is the all-zero name CI gives a first push.
	other := ciClone(t, remote)
	if done := carryIn(t, other, carryOptions{commits: strings.Repeat("0", 40) + ".." + squash}); len(done) != 1 || done[0].sha != squash {
		t.Fatalf("carried %+v for a range that starts at the zero commit, want the squash commit", done)
	}
	if !derivedNote(t, remote, squash) {
		t.Error("the note was not pushed")
	}

	// Not a range this clone has: an error, not silence.
	if _, err := runNotesCarry(other, carryOptions{remote: "origin", commits: "no-such-branch..HEAD"}); err == nil {
		t.Error("a range that names nothing was accepted")
	}
}

// Without the original commits there is nothing to derive from. The job
// does not fail, and it does not guess.
func TestNotesCarryWithoutTheOriginals(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "ci-gone")
	host := newGitHost(t, home, remote)
	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentWrite(t, "ci-g1", repo, "f.txt", "one\ntwo\nthree\n")
	original := commitRecorded(t, repo, "add f")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	if err := notes.Push(repo, "origin"); err != nil {
		t.Fatal(err)
	}
	host.keepMergeRequest("feature", "9")
	squash := host.squashMerge("feature")

	// A shallow clone cut at the squash commit: the commit looks as if it
	// added the whole tree, and is left alone though the originals can be
	// had.
	if done := carryIn(t, ciClone(t, remote, "--depth", "1"), carryOptions{}); len(done) != 0 {
		t.Fatalf("carried %+v in a clone cut at the commit itself", done)
	}
	// It is the missing history that stops it: a full clone would do it.
	if done := carryIn(t, ciClone(t, remote), carryOptions{dryRun: true}); len(done) != 1 || done[0].sha != squash {
		t.Fatalf("a full clone would carry %+v, want the squash commit", done)
	}

	// The host drops the branch's commits for good.
	blameGit(t, remote, "update-ref", "-d", "refs/merge-requests/9/head")
	blameGit(t, remote, "gc", "-q", "--prune=now")
	ci := ciClone(t, remote)
	if done := carryIn(t, ci, carryOptions{}); len(done) != 0 {
		t.Fatalf("carried %+v from commits that cannot be fetched", done)
	}
	if hasObject(ci, original) {
		t.Fatal("test setup: the host still handed the original commit out")
	}
	if hasNote(remote, squash) {
		t.Error("a note was written without the original commit")
	}
}

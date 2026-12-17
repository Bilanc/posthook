package commands

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/bilanc/posthook/internal/notes"
	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/store"
	"github.com/bilanc/posthook/internal/testenv"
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
	testenv.SetHome(t, home)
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

	// --dry-run says what it would do and writes nothing anywhere: the CI
	// clone has no notes ref before it, and none after.
	ci := ciClone(t, remote)
	refs := allRefs(t, ci)
	if done := carryIn(t, ci, carryOptions{dryRun: true}); len(done) != 1 || done[0].sha != squash {
		t.Fatalf("a dry run reported %+v, want the squash commit", done)
	}
	if hasNote(ci, squash) || hasNote(remote, squash) {
		t.Fatal("a dry run wrote a note")
	}
	if after := allRefs(t, ci); after != refs || notes.RefExists(ci, paths.NotesRef) || notes.RefExists(ci, notes.TrackingRef) {
		t.Errorf("a dry run changed the refs of the clone:\n before:\n%s\n after:\n%s", refs, after)
	}
	if blameGit(t, remote, "rev-parse", paths.NotesRef) != tip {
		t.Error("a dry run pushed")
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

// A squash commit that gives a file a new name and adds to it becomes the
// original of a later commit: the same change picked onto a release branch,
// after the host has dropped the commits of the merged branch. The note
// carry wrote for the squash commit is then all there is to derive from. The
// squash commit has to be read as git shows it whole, adding the new lines
// to the file: asked about the new name alone, git shows it adding every
// line of the file, and the pick no longer looks like it.
func TestNotesCarryAfterAPickOfASquashThatRenamesAFile(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "ci-rename")
	host := newGitHost(t, home, remote)

	// A file nobody's agent wrote, on main and on a release branch.
	byHand := "<?php\n\nclass Price\n{\n    public function net(): int\n    {\n        return 100;\n    }\n\n" +
		"    public function tax(): int\n    {\n        return 20;\n    }\n}\n"
	blameWrite(t, filepath.Join(repo, "Model/Price.php"), byHand)
	blameGit(t, repo, "add", "-A")
	blameGit(t, repo, "commit", "-q", "-m", "Add Price")
	blameGit(t, repo, "push", "-q", "origin", "main", "main:refs/heads/release")

	// On a branch the file is renamed by hand, then the agent adds to it.
	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	blameGit(t, repo, "mv", "Model/Price.php", "Model/Amount.php")
	commitRecorded(t, repo, "Rename Price to Amount")
	agentEdit(t, "ci-ren", repo, "Model/Amount.php", "        return 20;\n    }\n",
		"        return 20;\n    }\n\n    public function gross(): int\n    {\n        return $this->net() + $this->tax();\n    }\n")
	original := commitRecorded(t, repo, "Add gross()")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	if err := notes.Push(repo, "origin"); err != nil {
		t.Fatal(err)
	}
	wantAILines(t, "blame on the branch", aiLines(t, repo, "Model/Amount.php"), "ci-ren", 14, 15, 16, 17, 18)

	// The merge request is squashed into main, and the job carries the note.
	host.keepMergeRequest("feature", "1")
	host.commitOnMain("README.md", "# ci-rename\n\nmoved on\n", "main moves")
	squash := host.squashMerge("feature")
	if status := host.git("show", "--format=", "-M", "--name-status", squash); !strings.HasPrefix(status, "R") {
		t.Fatalf("test setup: git does not show the squash commit as renaming the file: %q", status)
	}
	if done := carryIn(t, ciClone(t, remote), carryOptions{}); len(done) != 1 || done[0].sha != squash || done[0].lines != 5 {
		t.Fatalf("carried %+v on main, want the squash commit with 5 lines", done)
	}

	// The host drops the branch's commits. Later the squash commit is
	// picked onto the release branch.
	blameGit(t, remote, "update-ref", "-d", "refs/merge-requests/1/head")
	blameGit(t, remote, "gc", "-q", "--prune=now")
	host.git("fetch", "-q", "origin")
	host.git("checkout", "-q", "-b", "release", "origin/release")
	before := host.git("rev-parse", "HEAD")
	host.git("cherry-pick", squash)
	picked := host.git("rev-parse", "HEAD")
	host.git("push", "-q", "origin", "release")

	// The job of that push looks at the commits pushed, so the file's old
	// name is no part of what it asks git about.
	ci := ciClone(t, remote, "--branch", "release")
	done := carryIn(t, ci, carryOptions{commits: before + ".." + picked})
	if hasObject(ci, original) {
		t.Fatal("test setup: the host still handed the branch's commit out")
	}
	if len(done) != 1 || done[0].sha != picked || done[0].lines != 5 {
		t.Fatalf("carried %+v on the release branch, want the picked commit with 5 lines", done)
	}
	if note := readNote(t, remote, picked); len(note.Carried) != 1 || note.Carried[0] != squash {
		t.Errorf("the pushed note carries %v, want the squash commit [%s]", note.Carried, squash)
	}

	mate := teammateClone(t, remote)
	wantAILines(t, "a teammate's blame on main", aiLines(t, mate, "Model/Amount.php"), "ci-ren", 14, 15, 16, 17, 18)
	blameGit(t, mate, "checkout", "-q", "release")
	wantAILines(t, "a teammate's blame on the release branch", aiLines(t, mate, "Model/Amount.php"), "ci-ren", 14, 15, 16, 17, 18)
}

// captureStdout returns what fn printed to standard output.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = write
	printed := make(chan string)
	go func() {
		out, _ := io.ReadAll(read)
		printed <- string(out)
	}()
	func() {
		defer func() {
			os.Stdout = stdout
			write.Close()
		}()
		fn()
	}()
	out := <-printed
	read.Close()
	return out
}

// allRefs lists every ref of the repository and what it points at.
func allRefs(t *testing.T, dir string) string {
	t.Helper()
	return blameGit(t, dir, "for-each-ref", "--format=%(refname) %(objectname)")
}

// squashOfAnAgentBranch sets up what the tests below start from: a branch
// with an agent's commit, its note on the remote, and the squash commit the
// host made of it. The host keeps the branch's commits.
func squashOfAnAgentBranch(t *testing.T, name string) (remote, squash string) {
	t.Helper()
	home := blameHome(t)
	repo, remote := blameRepo(t, home, name)
	host := newGitHost(t, home, remote)
	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentWrite(t, name+"-s1", repo, "f.txt", "one\ntwo\nthree\n")
	commitRecorded(t, repo, "add f")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	if err := notes.Push(repo, "origin"); err != nil {
		t.Fatal(err)
	}
	host.keepMergeRequest("feature", "1")
	return remote, host.squashMerge("feature")
}

// A dry run in a clone that has notes of its own, and whose notes the
// remote has moved past, moves neither notes ref. The case that matters
// most: the clone holds a derived note nobody has seen, the remote a
// recorded one for the same commit. A fetch replaces the local note with
// the remote's; a preview must not.
func TestNotesCarryDryRunMovesNoRef(t *testing.T) {
	remote, squash := squashOfAnAgentBranch(t, "ci-dry")

	// A developer's clone: the notes fetched and tracked, as posthook sets a
	// repository up, and a note carried here that was never pushed.
	dev := ciClone(t, remote)
	if err := notes.Fetch(dev, "origin"); err != nil {
		t.Fatal(err)
	}
	notes.EnsureRefspec(dev, "origin")
	if done := carryIn(t, dev, carryOptions{noPush: true}); len(done) != 1 || !derivedNote(t, dev, squash) {
		t.Fatalf("test setup: carried %+v, want a derived note for the squash commit here", done)
	}
	// Meanwhile the remote gets a note for the same commit, a recorded one.
	other := ciClone(t, remote)
	if err := notes.Fetch(other, "origin"); err != nil {
		t.Fatal(err)
	}
	recorded := `{"v":2,"commit":"` + squash + `","files":{"f.txt":[{"lines":"1-3","agent":"claude-code","session":"recorded","ts":"2026-11-27T10:00:00Z"}]}}`
	if err := notes.Add(other, squash, []byte(recorded)); err != nil {
		t.Fatal(err)
	}
	if err := notes.Push(other, "origin"); err != nil {
		t.Fatal(err)
	}
	remoteTip := blameGit(t, remote, "rev-parse", paths.NotesRef)
	if blameGit(t, dev, "rev-parse", notes.TrackingRef) == remoteTip {
		t.Fatal("test setup: the clone already has the remote's new notes")
	}

	refs := allRefs(t, dev)
	if done := carryIn(t, dev, carryOptions{dryRun: true}); len(done) != 0 {
		t.Errorf("a dry run reported %+v for a commit that has a note here and on the remote", done)
	}
	if after := allRefs(t, dev); after != refs {
		t.Errorf("a dry run changed the refs of the clone:\n before:\n%s\n after:\n%s", refs, after)
	}
	if !derivedNote(t, dev, squash) {
		t.Error("a dry run replaced the local note")
	}
	if blameGit(t, remote, "rev-parse", paths.NotesRef) != remoteTip {
		t.Error("a dry run pushed")
	}

	// The same with git pinned to the clone from outside, as a hook or a
	// wrapper script pins it. The variables are meant for the clone: the
	// preview's own repository must not be carried back to it by them, for
	// its refs or for what its merge writes.
	objects := blameGit(t, dev, "count-objects", "-v")
	for _, pinned := range [][]string{{"GIT_DIR"}, {"GIT_COMMON_DIR"}, {"GIT_DIR", "GIT_COMMON_DIR"}} {
		for _, name := range pinned {
			t.Setenv(name, filepath.Join(dev, ".git"))
		}
		done, err := runNotesCarry(dev, carryOptions{remote: "origin", dryRun: true})
		for _, name := range pinned {
			os.Unsetenv(name)
		}
		if err != nil || len(done) != 0 {
			t.Errorf("a dry run with %v set: carried %+v, error %v", pinned, done, err)
		}
		if after := allRefs(t, dev); after != refs {
			t.Errorf("a dry run with %v set changed the refs of the clone:\n before:\n%s\n after:\n%s", pinned, refs, after)
		}
		if !derivedNote(t, dev, squash) {
			t.Errorf("a dry run with %v set replaced the local note", pinned)
		}
		// What it needed from the remote the first dry run downloaded.
		if after := blameGit(t, dev, "count-objects", "-v"); after != objects {
			t.Errorf("a dry run with %v set wrote into the clone's object store:\n before:\n%s\n after:\n%s", pinned, objects, after)
		}
	}

	// The real run is what brings the remote's note in.
	if done := carryIn(t, dev, carryOptions{}); len(done) != 0 {
		t.Errorf("carried %+v for a commit that has a note", done)
	}
	if derivedNote(t, dev, squash) || readNote(t, dev, squash).Files["f.txt"][0].Session != "recorded" {
		t.Error("the real run did not take the remote's recorded note")
	}
}

// A note that was written here and never reached the remote is pushed by
// the next run, without being written again: after --no-push, and after a
// push the remote turned down.
func TestNotesCarryPushesWhatAnEarlierRunLeftHere(t *testing.T) {
	t.Run("after --no-push", func(t *testing.T) {
		remote, squash := squashOfAnAgentBranch(t, "ci-later")
		ci := ciClone(t, remote)
		if done := carryIn(t, ci, carryOptions{noPush: true}); len(done) != 1 {
			t.Fatalf("carried %+v, want the squash commit", done)
		}
		written := blameGit(t, ci, "notes", "--ref="+paths.NotesRef, "list", squash)
		// Again with --no-push: still nothing to do, still nothing pushed.
		if done := carryIn(t, ci, carryOptions{noPush: true}); len(done) != 0 || hasNote(remote, squash) {
			t.Fatalf("a second --no-push run carried %+v, or pushed", done)
		}
		// A dry run says the note would be published, and publishes nothing.
		if done := carryIn(t, ci, carryOptions{dryRun: true}); len(done) != 0 || hasNote(remote, squash) {
			t.Fatalf("a dry run carried %+v, or pushed", done)
		}

		if done := carryIn(t, ci, carryOptions{}); len(done) != 0 {
			t.Errorf("the next run derived %+v again", done)
		}
		if !hasNote(remote, squash) || !derivedNote(t, remote, squash) {
			t.Fatal("the note written with --no-push was not pushed by the next run")
		}
		if got := blameGit(t, remote, "notes", "--ref="+paths.NotesRef, "list", squash); got != written {
			t.Errorf("the note on the remote is %s, the one written here was %s", got, written)
		}
		// And once it is there, a run has nothing left to push.
		tip := blameGit(t, remote, "rev-parse", paths.NotesRef)
		if done := carryIn(t, ci, carryOptions{}); len(done) != 0 || blameGit(t, remote, "rev-parse", paths.NotesRef) != tip {
			t.Errorf("a run after the push carried %+v or moved the remote's notes", done)
		}
	})

	t.Run("after a push that was turned down", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the remote turns the push down with a shell hook")
		}
		remote, squash := squashOfAnAgentBranch(t, "ci-denied")
		hook := filepath.Join(remote, "hooks", "pre-receive")
		if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
			t.Fatal(err)
		}
		deny := "#!/bin/sh\nwhile read old new ref; do\n\tif [ \"$ref\" = \"" + paths.NotesRef + "\" ]; then echo 'notes are closed' >&2; exit 1; fi\ndone\n"
		if err := os.WriteFile(hook, []byte(deny), 0o755); err != nil {
			t.Fatal(err)
		}
		ci := ciClone(t, remote)
		done, err := runNotesCarry(ci, carryOptions{remote: "origin"})
		if err == nil {
			t.Fatal("test setup: the remote took the push")
		}
		if len(done) != 1 || !hasNote(ci, squash) || hasNote(remote, squash) {
			t.Fatalf("after the push was turned down: carried %+v, note here %v, note on the remote %v",
				done, hasNote(ci, squash), hasNote(remote, squash))
		}

		// The remote takes pushes again, and the job is run again.
		if err := os.Remove(hook); err != nil {
			t.Fatal(err)
		}
		if done := carryIn(t, ci, carryOptions{}); len(done) != 0 {
			t.Errorf("the next run derived %+v again", done)
		}
		if !hasNote(remote, squash) || !derivedNote(t, remote, squash) {
			t.Fatal("the note was not pushed by the run after the one whose push failed")
		}
	})
}

// Whether a note is published is asked of the remote the run is for. A clone
// keeps one tracking ref for the notes of all its remotes, and a fetch from
// a remote without notes leaves it as it was: after a run for the first
// remote it says the note is published, and for a fork that has no notes yet
// that is not so.
func TestNotesCarryToARemoteThatHasNoNotesYet(t *testing.T) {
	remote, squash := squashOfAnAgentBranch(t, "ci-fork")
	ci := ciClone(t, remote)
	if done := carryIn(t, ci, carryOptions{}); len(done) != 1 || !hasNote(remote, squash) {
		t.Fatalf("test setup: carried %+v, want the squash commit's note on the first remote", done)
	}
	// The next fetch from the first remote brings the note into the
	// tracking ref.
	if err := notes.Fetch(ci, "origin"); err != nil {
		t.Fatal(err)
	}
	if blameGit(t, ci, "rev-parse", notes.TrackingRef) != blameGit(t, ci, "rev-parse", paths.NotesRef) {
		t.Fatal("test setup: the tracking ref does not hold the note")
	}

	// A second remote with the same commits and no notes.
	fork := filepath.Join(t.TempDir(), "fork.git")
	blameGit(t, filepath.Dir(fork), "init", "-q", "--bare", "--initial-branch=main", fork)
	blameGit(t, ci, "remote", "add", "fork", "file://"+fork)
	blameGit(t, ci, "push", "-q", "fork", "HEAD:refs/heads/main")

	// A dry run says the note would go there, and sends nothing.
	refs := allRefs(t, ci)
	out := captureStdout(t, func() {
		if done := carryIn(t, ci, carryOptions{remote: "fork", dryRun: true}); len(done) != 0 {
			t.Errorf("a dry run derived %+v again", done)
		}
	})
	if !strings.Contains(out, "would publish "+shortSha(squash)) || !strings.Contains(out, "not on fork yet") {
		t.Errorf("a dry run for the fork printed %q, want the note announced as waiting", out)
	}
	if after := allRefs(t, ci); after != refs || hasNote(fork, squash) {
		t.Errorf("a dry run changed a ref here or pushed:\n before:\n%s\n after:\n%s", refs, after)
	}

	// The run for the fork pushes the note there, without deriving again.
	written := blameGit(t, ci, "notes", "--ref="+paths.NotesRef, "list", squash)
	if done := carryIn(t, ci, carryOptions{remote: "fork"}); len(done) != 0 {
		t.Errorf("the run for the fork derived %+v again", done)
	}
	if !hasNote(fork, squash) {
		t.Fatal("the note was not pushed to the remote that had no notes")
	}
	if got := blameGit(t, fork, "notes", "--ref="+paths.NotesRef, "list", squash); got != written {
		t.Errorf("the note on the fork is %s, the one here is %s", got, written)
	}

	// Once it is on both, a run for either has nothing to push.
	for _, name := range []string{"fork", "origin"} {
		url := blameGit(t, ci, "remote", "get-url", name)
		tip := blameGit(t, strings.TrimPrefix(url, "file://"), "rev-parse", paths.NotesRef)
		out := captureStdout(t, func() {
			if done := carryIn(t, ci, carryOptions{remote: name}); len(done) != 0 {
				t.Errorf("a run for %s derived %+v again", name, done)
			}
		})
		if strings.Contains(out, "publish") || blameGit(t, strings.TrimPrefix(url, "file://"), "rev-parse", paths.NotesRef) != tip {
			t.Errorf("a run for %s, which has the note, printed %q or moved its notes", name, out)
		}
	}
}

// --no-fetch keeps the run off the remote from start to end: nothing is
// fetched and nothing is pushed, so it works where the remote cannot be
// reached. The next run without it publishes what was written.
func TestNotesCarryNoFetchStaysOffTheRemote(t *testing.T) {
	remote, squash := squashOfAnAgentBranch(t, "ci-offline")

	// A clone that has what there is to derive from: the notes, and the
	// commits of the branch.
	clone := ciClone(t, remote)
	if err := notes.Fetch(clone, "origin"); err != nil {
		t.Fatal(err)
	}
	blameGit(t, clone, "fetch", "-q", "origin", "refs/merge-requests/1/head")
	// The remote moves on, so a fetch would show: somebody pushes a note.
	other := ciClone(t, remote)
	if err := notes.Fetch(other, "origin"); err != nil {
		t.Fatal(err)
	}
	earlier := blameGit(t, other, "rev-parse", "HEAD~1")
	if err := notes.Add(other, earlier, []byte(`{"v":2,"commit":"`+earlier+`","files":{"README.md":[{"lines":"1","agent":"claude-code","ts":"2026-11-27T10:00:00Z"}]}}`)); err != nil {
		t.Fatal(err)
	}
	if err := notes.Push(other, "origin"); err != nil {
		t.Fatal(err)
	}
	remoteTip := blameGit(t, remote, "rev-parse", paths.NotesRef)
	tracking := blameGit(t, clone, "rev-parse", notes.TrackingRef)
	if tracking == remoteTip {
		t.Fatal("test setup: the clone already has the remote's new notes")
	}

	// Nowhere to go: a run that contacted the remote would fail.
	url := blameGit(t, clone, "remote", "get-url", "origin")
	blameGit(t, clone, "remote", "set-url", "origin", "file://"+filepath.Join(t.TempDir(), "gone.git"))
	if _, err := runNotesCarry(clone, carryOptions{remote: "origin"}); err == nil {
		t.Fatal("test setup: a run that fetches reached a remote that is not there")
	}
	if hasNote(clone, squash) {
		t.Fatal("test setup: the run that could not fetch wrote a note")
	}
	done, err := runNotesCarry(clone, carryOptions{remote: "origin", noFetch: true})
	if err != nil {
		t.Fatalf("--no-fetch contacted the remote: %v", err)
	}
	if len(done) != 1 || done[0].sha != squash || !derivedNote(t, clone, squash) {
		t.Fatalf("--no-fetch carried %+v, want the squash commit, written here", done)
	}
	blameGit(t, clone, "remote", "set-url", "origin", url)
	if got := blameGit(t, clone, "rev-parse", notes.TrackingRef); got != tracking {
		t.Error("--no-fetch moved the tracking ref")
	}
	if hasNote(remote, squash) || blameGit(t, remote, "rev-parse", paths.NotesRef) != remoteTip {
		t.Error("--no-fetch pushed")
	}

	// Back in reach, without the flag: the note goes out.
	if done := carryIn(t, clone, carryOptions{}); len(done) != 0 {
		t.Errorf("the next run derived %+v again", done)
	}
	if !hasNote(remote, squash) || !derivedNote(t, remote, squash) {
		t.Error("the note written with --no-fetch was not pushed by the next run")
	}
}

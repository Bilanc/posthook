package commands

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bilanc/posthook/internal/ingest"
	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/spool"
	"github.com/bilanc/posthook/internal/store"
	"github.com/bilanc/posthook/internal/testenv"
)

// These tests follow attribution across the commits a git host makes. An
// agent edits on a branch, the commits are recorded and get their notes as
// usual, and then the branch reaches main the way a merge request does: as a
// squash commit, as rebased commits, as a cherry-pick. Those commits are
// made by a second clone with plain git and pulled; nothing records them.
// `posthook blame` on main has to credit the agent's lines all the same.

// agentEdit has a Claude Code session replace oldString with newString in a
// file, and leaves the file as the edit would.
func agentEdit(t *testing.T, session, repo, rel, oldString, newString string) {
	t.Helper()
	path := filepath.Join(repo, rel)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Git for Windows checks files out with CRLF unless told otherwise. An
	// agent editing such a file writes its line endings, so the edit does too.
	if strings.Contains(string(before), "\r\n") {
		oldString = strings.ReplaceAll(oldString, "\n", "\r\n")
		newString = strings.ReplaceAll(newString, "\n", "\r\n")
	}
	if !strings.Contains(string(before), oldString) {
		t.Fatalf("test setup: %s does not hold %q", rel, oldString)
	}
	blameWrite(t, path, strings.Replace(string(before), oldString, newString, 1))
	raw, err := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse", "session_id": session, "tool_name": "Edit",
		"tool_input":    map[string]any{"file_path": path, "old_string": oldString, "new_string": newString},
		"tool_response": map[string]any{"filePath": path, "originalFile": string(before)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ingest.ProcessAgentEnvelope(spool.Envelope{
		Agent: "claude-code", Cwd: repo, ReceivedAt: time.Now().UTC().Format(time.RFC3339Nano), Payload: raw,
	}); err != nil {
		t.Fatal(err)
	}
}

// gitHost is a second clone of the remote that plays the git host: it makes
// commits with plain git under another name, which nothing records.
type gitHost struct {
	t   *testing.T
	dir string
}

func newGitHost(t *testing.T, home, remote string) *gitHost {
	t.Helper()
	h := &gitHost{t: t, dir: filepath.Join(home, "host-"+filepath.Base(remote))}
	blameGit(t, home, "clone", "-q", remote, h.dir)
	blameGit(t, h.dir, "config", "user.email", "host@example.com")
	blameGit(t, h.dir, "config", "user.name", "Host")
	return h
}

func (h *gitHost) git(args ...string) string {
	h.t.Helper()
	return blameGit(h.t, h.dir, args...)
}

// squashMerge merges a pushed branch into main as one commit and deletes the
// branch, as "squash and merge" with "delete source branch" does.
func (h *gitHost) squashMerge(branch string) string {
	h.t.Helper()
	h.git("fetch", "-q", "origin")
	h.git("checkout", "-q", "main")
	h.git("merge", "-q", "--ff-only", "origin/main")
	h.git("merge", "-q", "--squash", "origin/"+branch)
	h.git("commit", "-q", "-m", "Squash "+branch)
	h.git("push", "-q", "origin", "main")
	h.git("push", "-q", "origin", "--delete", branch)
	return h.git("rev-parse", "HEAD")
}

// pick puts each commit on main again, under a new name: a cherry-pick, or
// the commits of "rebase and merge".
func (h *gitHost) pick(commits ...string) []string {
	h.t.Helper()
	h.git("fetch", "-q", "origin")
	h.git("checkout", "-q", "main")
	h.git("merge", "-q", "--ff-only", "origin/main")
	var made []string
	for _, c := range commits {
		h.git("cherry-pick", c)
		made = append(made, h.git("rev-parse", "HEAD"))
	}
	h.git("push", "-q", "origin", "main")
	return made
}

// commitOnMain makes a hand-written change on main.
func (h *gitHost) commitOnMain(rel, content, message string) string {
	h.t.Helper()
	h.git("fetch", "-q", "origin")
	h.git("checkout", "-q", "main")
	h.git("merge", "-q", "--ff-only", "origin/main")
	blameWrite(h.t, filepath.Join(h.dir, rel), content)
	h.git("add", "-A")
	h.git("commit", "-q", "-m", message)
	h.git("push", "-q", "origin", "main")
	return h.git("rev-parse", "HEAD")
}

// pullMain brings main up to date in the developer's checkout with plain
// git: the commits arrive, nothing is recorded.
func pullMain(t *testing.T, repo string) {
	t.Helper()
	blameGit(t, repo, "checkout", "-q", "main")
	blameGit(t, repo, "pull", "-q", "--ff-only", "origin", "main")
}

func recordedCommits(t *testing.T, sha string) int {
	t.Helper()
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM commits WHERE sha = ?`, sha).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func attributedLines(t *testing.T, sha string) int {
	t.Helper()
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`
		SELECT COALESCE(SUM(cs.lines_attributed), 0)
		FROM commit_sessions cs JOIN commits c ON c.id = cs.commit_id
		WHERE c.sha = ?`, sha).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func hasNote(dir, sha string) bool {
	cmd := exec.Command("git", "notes", "--ref="+paths.NotesRef, "show", sha)
	cmd.Dir = dir
	return cmd.Run() == nil
}

const helperFile = "<?php\n\nclass Helper\n{\n    public function one(): int\n    {\n        return 1;\n    }\n\n    public function two(): int\n    {\n        return 2;\n    }\n}\n"

func TestBlameFollowsASquashMerge(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "carry-squash")
	host := newGitHost(t, home, remote)

	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentWrite(t, "squash-s1", repo, "Model/Helper.php", helperFile)
	original := commitRecorded(t, repo, "Add Helper")
	// The engineer changes one of the agent's lines in a second commit.
	blameWrite(t, filepath.Join(repo, "Model/Helper.php"), strings.Replace(helperFile, "return 2;", "return 2; // by hand", 1))
	commitRecorded(t, repo, "Fix two()")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	wantAILines(t, "blame on the branch", aiLines(t, repo, "Model/Helper.php"), "squash-s1", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 14)
	before := attributedLines(t, original)

	// main moves on, then the host squashes the branch onto it.
	host.commitOnMain("README.md", "# carry-squash\n\nmoved on\n", "main moves")
	squash := host.squashMerge("feature")
	pullMain(t, repo)
	if hasNote(repo, squash) {
		t.Fatal("test setup: the squash commit has a note")
	}

	wantAILines(t, "blame on main after the squash merge", aiLines(t, repo, "Model/Helper.php"), "squash-s1", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 14)

	// Looking is all blame does. The squash commit is not recorded, so the
	// branch commit it replaced keeps its attribution in the store, and
	// nothing is written to the notes.
	if n := recordedCommits(t, squash); n != 0 {
		t.Errorf("the squash commit was recorded %d time(s)", n)
	}
	if after := attributedLines(t, original); after != before || after == 0 {
		t.Errorf("the branch commit is attributed %d lines after blame, %d before", after, before)
	}
	if hasNote(repo, squash) {
		t.Error("blame wrote a note for the squash commit")
	}
}

func TestBlameFollowsARebaseMerge(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "carry-rebase")
	host := newGitHost(t, home, remote)
	blameWrite(t, filepath.Join(repo, "list.txt"), "one\ntwo\nthree\n")
	blameGit(t, repo, "add", "-A")
	blameGit(t, repo, "commit", "-q", "-m", "add list")
	blameGit(t, repo, "push", "-q", "origin", "main")

	// Two commits on the branch, by two sessions, both in list.txt.
	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentEdit(t, "rebase-s1", repo, "list.txt", "three\n", "three\nfour, by the agent\nfive, by the agent\n")
	first := commitRecorded(t, repo, "four and five")
	agentEdit(t, "rebase-s2", repo, "list.txt", "five, by the agent\n", "five, by the agent\nsix, by the agent\n")
	blameWrite(t, filepath.Join(repo, "list.txt"), "one\ntwo\nthree\nfour, by the agent\nfive, by the agent\nsix, by the agent\nseven, by hand\n")
	second := commitRecorded(t, repo, "six and seven")
	blameGit(t, repo, "push", "-q", "origin", "feature")

	// main gets a new first line, then the host rebases the branch onto it:
	// both commits again, under new names.
	host.commitOnMain("list.txt", "zero, on main\none\ntwo\nthree\n", "main moves")
	rebased := host.pick(first, second)
	if rebased[0] == first || rebased[1] == second {
		t.Fatal("test setup: the rebase kept the commits")
	}
	host.git("push", "-q", "origin", "--delete", "feature")
	pullMain(t, repo)

	got := aiLines(t, repo, "list.txt")
	want := map[int]string{5: "rebase-s1", 6: "rebase-s1", 7: "rebase-s2"}
	if len(got) != len(want) {
		t.Fatalf("agent lines on main after the rebase merge: %v, want %v", got, want)
	}
	for line, session := range want {
		if got[line] != session {
			t.Errorf("line %d is credited to %q, want %q (all: %v)", line, got[line], session, got)
		}
	}
	for _, sha := range rebased {
		if n := recordedCommits(t, sha); n != 0 {
			t.Errorf("rebased commit %s was recorded", sha[:7])
		}
	}
}

func TestBlameFollowsACherryPick(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "carry-pick")
	host := newGitHost(t, home, remote)

	// A long-lived branch that is never merged as such.
	blameGit(t, repo, "checkout", "-q", "-b", "develop")
	blameWrite(t, filepath.Join(repo, "notes.txt"), "by hand on develop\n")
	commitRecorded(t, repo, "hand work")
	agentWrite(t, "pick-s1", repo, "fix.txt", "fix one\nfix two\nfix three\n")
	blameWrite(t, filepath.Join(repo, "fix.txt"), "fix one\nfix two\nfix three\nand one by hand\n")
	fix := commitRecorded(t, repo, "the fix")
	blameGit(t, repo, "push", "-q", "origin", "develop")

	picked := host.pick(fix)[0]
	pullMain(t, repo)
	wantAILines(t, "blame on main after the cherry-pick", aiLines(t, repo, "fix.txt"), "pick-s1", 1, 2, 3)
	if n := recordedCommits(t, picked); n != 0 {
		t.Errorf("the cherry-pick was recorded %d time(s)", n)
	}
	// The original is still on its branch and reads as before.
	blameGit(t, repo, "checkout", "-q", "develop")
	wantAILines(t, "blame on the branch it was picked from", aiLines(t, repo, "fix.txt"), "pick-s1", 1, 2, 3)
}

func TestBlameFollowsASquashOfABranchThatMergedMain(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "carry-merged")
	host := newGitHost(t, home, remote)
	blameWrite(t, filepath.Join(repo, "list.txt"), "one\ntwo\nthree\nfour\nfive\n")
	blameGit(t, repo, "add", "-A")
	blameGit(t, repo, "commit", "-q", "-m", "add list")
	blameGit(t, repo, "push", "-q", "origin", "main")

	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentEdit(t, "merged-s1", repo, "list.txt", "two\n", "two\nagent, before the merge\n")
	commitRecorded(t, repo, "agent, first")

	// main changes the same file at both ends; the branch merges it in.
	host.commitOnMain("list.txt", "zero, on main\none\ntwo\nthree\nfour\nfive\nsix, on main\n", "main moves")
	blameGit(t, repo, "fetch", "-q", "origin")
	blameGit(t, repo, "merge", "-q", "--no-edit", "origin/main")
	agentEdit(t, "merged-s2", repo, "list.txt", "four\n", "four\nagent, after the merge\nand again\n")
	commitRecorded(t, repo, "agent, second")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	onBranch := aiLines(t, repo, "list.txt")

	host.squashMerge("feature")
	pullMain(t, repo)
	// zero / one / two / AGENT / three / four / AGENT / AGENT / five / six
	got := aiLines(t, repo, "list.txt")
	want := map[int]string{4: "merged-s1", 7: "merged-s2", 8: "merged-s2"}
	if len(got) != len(want) {
		t.Fatalf("agent lines on main: %v, want %v", got, want)
	}
	for line, session := range want {
		if got[line] != session {
			t.Errorf("line %d is credited to %q, want %q (all: %v)", line, got[line], session, got)
		}
	}
	// The same lines as on the branch before it was merged.
	if len(onBranch) != len(got) {
		t.Errorf("the branch showed %v, main shows %v", onBranch, got)
	}
}

// A teammate has only what a clone gives: main and the notes. With the
// branch still on the remote the original commits can be fetched and blame
// follows them; once it is deleted there is nothing to derive from, and the
// lines read as before, until a note for the new commit arrives.
func TestBlameOnATeammatesCloneAfterASquashMerge(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "carry-mate")
	host := newGitHost(t, home, remote)
	blameGit(t, repo, "checkout", "-q", "-b", "feature")
	agentWrite(t, "mate-s1", repo, "f.txt", "one\ntwo\nthree\n")
	commitRecorded(t, repo, "add f")
	blameGit(t, repo, "push", "-q", "origin", "feature")
	blameGit(t, repo, "push", "-q", "origin", paths.NotesRef+":"+paths.NotesRef)
	// Squashed, the branch left in place for now.
	host.git("fetch", "-q", "origin")
	host.git("merge", "-q", "--squash", "origin/feature")
	host.git("commit", "-q", "-m", "Squash feature")
	host.git("push", "-q", "origin", "main")

	_ = store.Close()
	mate := t.TempDir()
	testenv.SetHome(t, mate)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(mate, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(mate, ".gitconfig"))
	if err := os.MkdirAll(filepath.Join(mate, ".posthook"), 0o755); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(mate, "clone")
	blameGit(t, mate, "clone", "-q", "file://"+remote, clone)
	blameGit(t, clone, "fetch", "-q", "origin", "+"+paths.NotesRef+"*:"+paths.NotesRef+"-remote*")
	wantAILines(t, "teammate, branch still on the remote", aiLines(t, clone, "f.txt"), "mate-s1", 1, 2, 3)

	// A second clone, made after the branch was deleted.
	host.git("push", "-q", "origin", "--delete", "feature")
	late := filepath.Join(mate, "late")
	blameGit(t, mate, "clone", "-q", "file://"+remote, late)
	blameGit(t, late, "fetch", "-q", "origin", "+"+paths.NotesRef+"*:"+paths.NotesRef+"-remote*")
	if got := aiLines(t, late, "f.txt"); len(got) != 0 {
		t.Errorf("lines %v are credited in a clone that has neither the branch commits nor a note for the squash", got)
	}
}

// A commit recorded on this machine is settled by its record, but only for
// the sessions this machine knows. A teammate's commit cherry-picked here is
// recorded with nothing, because the edits are on the teammate's machine,
// and its lines still follow the teammate's note.
func TestBlameOfATeammatesCommitPickedHere(t *testing.T) {
	home := blameHome(t)
	repo, remote := blameRepo(t, home, "carry-foreign")
	blameGit(t, repo, "checkout", "-q", "-b", "develop")
	agentWrite(t, "foreign-s1", repo, "f.txt", "one\ntwo\nthree\n")
	fix := commitRecorded(t, repo, "add f")
	blameGit(t, repo, "push", "-q", "origin", "develop")
	blameGit(t, repo, "push", "-q", "origin", paths.NotesRef+":"+paths.NotesRef)

	// The teammate's machine, with posthook installed before any of this.
	_ = store.Close()
	mate := t.TempDir()
	testenv.SetHome(t, mate)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(mate, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(mate, ".gitconfig"))
	if err := os.MkdirAll(filepath.Join(mate, ".posthook"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open(); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(mate, "clone")
	blameGit(t, mate, "clone", "-q", "file://"+remote, clone)
	blameGit(t, clone, "config", "user.email", "mate@example.com")
	blameGit(t, clone, "config", "user.name", "Mate")
	blameGit(t, clone, "fetch", "-q", "origin", "+"+paths.NotesRef+"*:"+paths.NotesRef+"-remote*")
	time.Sleep(1100 * time.Millisecond) // the pick is made a full second after the database
	blameGit(t, clone, "cherry-pick", fix)
	picked := blameGit(t, clone, "rev-parse", "HEAD")
	if err := ingest.GitCommit(clone, picked); err != nil {
		t.Fatal(err)
	}
	if n := recordedCommits(t, picked); n != 1 {
		t.Fatalf("test setup: the pick is recorded %d time(s)", n)
	}
	wantAILines(t, "a teammate's commit, picked and recorded here", aiLines(t, clone, "f.txt"), "foreign-s1", 1, 2, 3)
}

// The other side of that rule: for a session that is on this machine, the
// record stands, also when it credits nothing and a note says otherwise.
func TestBlameKeepsTheRecordForItsOwnSessions(t *testing.T) {
	home := blameHome(t)
	if _, err := store.Open(); err != nil {
		t.Fatal(err)
	}
	repo, _ := blameRepo(t, home, "carry-own")
	agentWrite(t, "own-s1", repo, "f.txt", "one\ntwo\n")
	blameWrite(t, filepath.Join(repo, "f.txt"), "all\nby hand\n")
	sha := commitRecorded(t, repo, "add f by hand")
	// A note left over from before the commit was attributed again.
	stale := `{"v":2,"commit":"` + sha + `","files":{"f.txt":[{"lines":"1-2","agent":"claude-code","session":"own-s1","ts":"2026-11-27T10:00:00Z"}]}}`
	cmd := exec.Command("git", "notes", "--ref="+paths.NotesRef, "add", "-f", "-F", "-", sha)
	cmd.Dir = repo
	cmd.Stdin = strings.NewReader(stale)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git notes add: %v: %s", err, out)
	}
	if got := aiLines(t, repo, "f.txt"); len(got) != 0 {
		t.Errorf("lines %v are shown as the agent's; the record of the commit credits none", got)
	}
}

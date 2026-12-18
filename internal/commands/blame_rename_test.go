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
)

// These tests are about a commit that renames a file. git records such a
// commit as a rename when the two files are alike enough, and counts as added
// only the lines the new file has that the old one did not. The agent's lines
// among those have to be credited under the new name, and never more lines
// than the commit is recorded as adding to the file.

// renamedFrom and renamedTo are the two names of the file, in a directory so
// that git prints the rename in its short form ("Model/{Price.php =>
// Amount.php}") where it prints one.
const (
	renamedFrom = "Model/Price.php"
	renamedTo   = "Model/Amount.php"
)

// renamedBody is the file as it is committed by hand before the rename: 14
// lines. renamedAdded are the five lines the agent puts at its end.
var (
	renamedBody  = "<?php\n\nnamespace Model;\n\nclass Price\n{\n    private int $cents;\n\n    public function cents(): int\n    {\n        return $this->cents;\n    }\n}\n// end of file\n"
	renamedAdded = "\nfunction zero(): Price\n{\n    return new Price(0);\n}\n"
)

// agentReplace has a Claude Code session replace oldString with newString in
// a file, as an Edit reports it, and leaves the file as the edit would.
func agentReplace(t *testing.T, session, repo, rel, oldString, newString string) {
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

// renameRepo makes a repository whose file was committed by hand under its
// first name, and renames it in the working tree and the index.
func renameRepo(t *testing.T, name string) string {
	t.Helper()
	home := blameHome(t)
	// posthook was installed before any of this (see
	// TestBlameOfACommitMadeBeforeItsEditWasHandled).
	if _, err := store.Open(); err != nil {
		t.Fatal(err)
	}
	repo, _ := blameRepo(t, home, name)
	blameWrite(t, filepath.Join(repo, renamedFrom), renamedBody)
	commitRecorded(t, repo, "add the price by hand")
	blameGit(t, repo, "mv", renamedFrom, renamedTo)
	return repo
}

// recordedFiles returns what a commit is recorded as adding to each of its
// files, and the lines of each file that are credited to an agent session.
func recordedFiles(t *testing.T, sha string) (added, credited map[string]int) {
	t.Helper()
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	added, credited = map[string]int{}, map[string]int{}
	for query, into := range map[string]map[string]int{
		`SELECT f.file_path, f.lines_added FROM commit_files f
		 JOIN commits c ON c.id = f.commit_id WHERE c.sha = ?`: added,
		`SELECT f.file_path, SUM(f.lines_attributed) FROM commit_session_files f
		 JOIN commits c ON c.id = f.commit_id WHERE c.sha = ? GROUP BY f.file_path`: credited,
	} {
		rows, err := db.Query(query, sha)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var file string
			var n int
			if err := rows.Scan(&file, &n); err != nil {
				t.Fatal(err)
			}
			into[file] = n
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return added, credited
}

// wantRecorded checks that a commit is recorded as adding `added` lines to
// the renamed file, under its new name and no other, with `credited` of them
// an agent's, and that no file is credited more lines than it was added.
func wantRecorded(t *testing.T, sha string, added, credited int) {
	t.Helper()
	gotAdded, gotCredited := recordedFiles(t, sha)
	for file := range gotAdded {
		if file != renamedTo {
			t.Errorf("the commit is recorded with a file %q, want only %s", file, renamedTo)
		}
	}
	if got, ok := gotAdded[renamedTo]; !ok || got != added {
		t.Errorf("recorded as adding %d lines to %s (on record: %v), want %d", got, renamedTo, ok, added)
	}
	if got := gotCredited[renamedTo]; got != credited {
		t.Errorf("%d lines of %s are credited to the agent, want %d", got, renamedTo, credited)
	}
	for file, n := range gotCredited {
		if n > gotAdded[file] {
			t.Errorf("%s: %d lines credited to the agent, more than the %d the commit added to it", file, n, gotAdded[file])
		}
	}
}

// noteRanges returns the line ranges a commit's note credits in a file.
func noteRanges(t *testing.T, repo, sha, file string) string {
	t.Helper()
	var ranges []string
	for _, e := range readNote(t, repo, sha).Files[file] {
		ranges = append(ranges, e.Lines)
	}
	return strings.Join(ranges, ",")
}

// noteExists reports whether a commit has a note of posthook's.
func noteExists(dir, sha string) bool {
	cmd := exec.Command("git", "notes", "--ref="+paths.NotesRef, "show", sha)
	cmd.Dir = dir
	return cmd.Run() == nil
}

func TestBlameOfAFileRenamedAndEditedInOneCommit(t *testing.T) {
	repo := renameRepo(t, "rename-edit")
	agentReplace(t, "rename-s1", repo, renamedTo, "// end of file\n", "// end of file\n"+renamedAdded)
	sha := commitRecorded(t, repo, "rename the price and add zero")

	wantRecorded(t, sha, 5, 5)
	wantAILines(t, "blame of the new name", aiLines(t, repo, renamedTo), "rename-s1", 15, 16, 17, 18, 19)
	if got := noteRanges(t, repo, sha, renamedTo); got != "15-19" {
		t.Errorf("the note credits lines %q of %s, want 15-19", got, renamedTo)
	}
}

// An agent that writes the whole file under its new name has written every
// line of it as far as its edit says. The commit still adds only the lines
// the old file did not have: the rest were moved, not written.
func TestBlameOfAFileRenamedAndWrittenWholeInOneCommit(t *testing.T) {
	repo := renameRepo(t, "rename-write")
	agentWrite(t, "rename-s2", repo, renamedTo, renamedBody+renamedAdded)
	sha := commitRecorded(t, repo, "rename the price and add zero")

	wantRecorded(t, sha, 5, 5)
	wantAILines(t, "blame of the new name", aiLines(t, repo, renamedTo), "rename-s2", 15, 16, 17, 18, 19)
	if got := noteRanges(t, repo, sha, renamedTo); got != "15-19" {
		t.Errorf("the note credits lines %q of %s, want 15-19", got, renamedTo)
	}
}

// The commit is amended. Its replacement renames the file too, and takes the
// credit over: the same five lines, not the whole file it carries.
func TestBlameOfAnAmendedRename(t *testing.T) {
	repo := renameRepo(t, "rename-amend")
	agentWrite(t, "rename-s8", repo, renamedTo, renamedBody+renamedAdded)
	original := commitRecorded(t, repo, "rename the price and add zero")
	blameGit(t, repo, "commit", "-q", "--amend", "-m", "rename the price to amount, add zero")
	sha := blameGit(t, repo, "rev-parse", "HEAD")
	if err := ingest.GitCommit(repo, sha); err != nil {
		t.Fatal(err)
	}

	wantRecorded(t, sha, 5, 5)
	wantRecorded(t, original, 5, 0)
	wantAILines(t, "blame of the new name", aiLines(t, repo, renamedTo), "rename-s8", 15, 16, 17, 18, 19)
}

// The commit is recorded before the worker has handled the write behind it
// (see TestBlameOfACommitMadeBeforeItsEditWasHandled). Credited afterwards,
// it is held to the lines it added all the same.
func TestBlameOfARenameMadeBeforeItsWriteWasHandled(t *testing.T) {
	repo := renameRepo(t, "rename-early-commit")
	path := filepath.Join(repo, renamedTo)
	content := renamedBody + renamedAdded
	blameWrite(t, path, content)
	fired := time.Now()
	sha := commitRecorded(t, repo, "rename the price and add zero")
	wantRecorded(t, sha, 5, 0)

	time.Sleep(1100 * time.Millisecond)
	raw, err := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse", "session_id": "rename-s9", "tool_name": "Write",
		"tool_input":    map[string]any{"file_path": path, "content": content},
		"tool_response": map[string]any{"type": "create", "filePath": path, "structuredPatch": []any{}, "originalFile": nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ingest.ProcessAgentEnvelope(spool.Envelope{
		Agent: "claude-code", Cwd: repo, ReceivedAt: fired.UTC().Format(time.RFC3339Nano), Payload: raw,
	}); err != nil {
		t.Fatal(err)
	}
	wantRecorded(t, sha, 5, 5)
	wantAILines(t, "blame once the write is handled", aiLines(t, repo, renamedTo), "rename-s9", 15, 16, 17, 18, 19)
}

// The agent's edit lands in the middle of the renamed file, between lines
// that were moved, and one moved line is changed by hand.
func TestBlameOfAFileRenamedAndEditedInTheMiddle(t *testing.T) {
	repo := renameRepo(t, "rename-middle")
	agentReplace(t, "rename-s3", repo, renamedTo,
		"    private int $cents;\n", "    private int $cents;\n    private string $currency = 'EUR';\n")
	path := filepath.Join(repo, renamedTo)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blameWrite(t, path, strings.Replace(string(content), "class Price\n", "final class Amount\n", 1))
	sha := commitRecorded(t, repo, "rename the price and give it a currency")

	// Line 5 is the engineer's, line 8 the agent's.
	wantRecorded(t, sha, 2, 1)
	wantAILines(t, "blame of the new name", aiLines(t, repo, renamedTo), "rename-s3", 8)
}

func TestARenameWithNoEditCreditsNothingNew(t *testing.T) {
	home := blameHome(t)
	if _, err := store.Open(); err != nil {
		t.Fatal(err)
	}
	repo, _ := blameRepo(t, home, "rename-only")
	agentWrite(t, "rename-s4", repo, renamedFrom, renamedBody)
	first := commitRecorded(t, repo, "add the price")
	if _, credited := recordedFiles(t, first); credited[renamedFrom] != 14 {
		t.Fatalf("test setup: the commit that adds the file credits %d lines of it, want 14", credited[renamedFrom])
	}

	blameGit(t, repo, "mv", renamedFrom, renamedTo)
	sha := commitRecorded(t, repo, "rename the price")

	wantRecorded(t, sha, 0, 0)
	if _, credited := recordedFiles(t, sha); len(credited) != 0 {
		t.Errorf("a commit that only renames a file is credited lines: %v", credited)
	}
	if noteExists(repo, sha) {
		t.Errorf("a commit that only renames a file has a note: %+v", readNote(t, repo, sha))
	}
	// The lines stay credited where they were added, once.
	if _, credited := recordedFiles(t, first); credited[renamedFrom] != 14 || len(credited) != 1 {
		t.Errorf("after the rename, the commit that added the file is credited %v, want 14 lines of %s", credited, renamedFrom)
	}
}

// The agent moves the file itself, by writing it again under the new name,
// and the old one is deleted. Every line of the new file is one its Write
// wrote, and the commit adds none of them.
func TestAFileWrittenAgainUnderANewNameCreditsNothingNew(t *testing.T) {
	home := blameHome(t)
	if _, err := store.Open(); err != nil {
		t.Fatal(err)
	}
	repo, _ := blameRepo(t, home, "rename-rewrite")
	blameWrite(t, filepath.Join(repo, renamedFrom), renamedBody)
	commitRecorded(t, repo, "add the price by hand")

	agentWrite(t, "rename-s5", repo, renamedTo, renamedBody)
	blameGit(t, repo, "rm", "-q", renamedFrom)
	sha := commitRecorded(t, repo, "move the price")

	wantRecorded(t, sha, 0, 0)
	if got := aiLines(t, repo, renamedTo); len(got) != 0 {
		t.Errorf("lines %v are shown as the agent's; they were written by hand and moved", got)
	}
}

// With diff.renames off git reports the same commit as one file deleted and
// another added. What is recorded must not depend on that setting.
func TestBlameOfARenamedFileWithRenameDetectionOff(t *testing.T) {
	repo := renameRepo(t, "rename-config")
	blameGit(t, repo, "config", "diff.renames", "false")
	agentReplace(t, "rename-s6", repo, renamedTo, "// end of file\n", "// end of file\n"+renamedAdded)
	sha := commitRecorded(t, repo, "rename the price and add zero")

	wantRecorded(t, sha, 5, 5)
	wantAILines(t, "blame of the new name", aiLines(t, repo, renamedTo), "rename-s6", 15, 16, 17, 18, 19)
	if got := noteRanges(t, repo, sha, renamedTo); got != "15-19" {
		t.Errorf("the note credits lines %q of %s, want 15-19", got, renamedTo)
	}
}

// A file name git would print in quotes, with its bytes escaped (a letter
// outside ASCII), is recorded as it is, renamed or not.
func TestBlameOfFilesWithNamesGitQuotes(t *testing.T) {
	home := blameHome(t)
	if _, err := store.Open(); err != nil {
		t.Fatal(err)
	}
	repo, _ := blameRepo(t, home, "rename-names")
	const from, to, fresh = "docs/prix unitaire.txt", "docs/prix à l'unité.txt", "docs/résumé.txt"
	blameWrite(t, filepath.Join(repo, from), renamedBody)
	commitRecorded(t, repo, "add the price by hand")
	blameGit(t, repo, "mv", from, to)
	agentReplace(t, "rename-s7", repo, to, "// end of file\n", "// end of file\n"+renamedAdded)
	agentWrite(t, "rename-s7", repo, fresh, "un\ndeux\ntrois\n")
	sha := commitRecorded(t, repo, "rename the price, add zero and a summary")

	added, credited := recordedFiles(t, sha)
	if len(added) != 2 || added[to] != 5 || added[fresh] != 3 {
		t.Errorf("recorded files %v, want %q with 5 lines added and %q with 3", added, to, fresh)
	}
	if len(credited) != 2 || credited[to] != 5 || credited[fresh] != 3 {
		t.Errorf("credited %v, want 5 lines of %q and 3 of %q", credited, to, fresh)
	}
	wantAILines(t, "blame of the renamed file", aiLines(t, repo, to), "rename-s7", 15, 16, 17, 18, 19)
	wantAILines(t, "blame of the new file", aiLines(t, repo, fresh), "rename-s7", 1, 2, 3)
}

// renameCarries returns the commits a recorded commit is taken to be a
// rewrite of, by sha.
func renameCarries(t *testing.T, repo, sha string) []string {
	t.Helper()
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	var id, repoID, committedAt string
	if err := db.QueryRow(`SELECT id, repo_id, committed_at FROM commits WHERE sha = ?`, sha).Scan(&id, &repoID, &committedAt); err != nil {
		t.Fatal(err)
	}
	var shas []string
	for _, carried := range db.CarriedCommits(id, sha, repoID, committedAt, root) {
		var carriedSHA string
		if err := db.QueryRow(`SELECT sha FROM commits WHERE id = ?`, carried).Scan(&carriedSHA); err != nil {
			t.Fatal(err)
		}
		shas = append(shas, carriedSHA)
	}
	return shas
}

// Two worktrees rename the same file to the same name, and an agent adds
// lines of its own in each. Neither commit is a rewrite of the other: the
// lines they have in common were moved by both, not added.
func TestTheSameRenameInTwoWorktreesIsNotARewrite(t *testing.T) {
	home := blameHome(t)
	if _, err := store.Open(); err != nil {
		t.Fatal(err)
	}
	repo, _ := blameRepo(t, home, "rename-twice")
	blameWrite(t, filepath.Join(repo, renamedFrom), renamedBody)
	commitRecorded(t, repo, "add the price by hand")
	first, second := filepath.Join(home, "rename-twice-first"), filepath.Join(home, "rename-twice-second")
	blameGit(t, repo, "worktree", "add", "-q", "-b", "first", first)
	blameGit(t, repo, "worktree", "add", "-q", "-b", "second", second)

	blameGit(t, first, "mv", renamedFrom, renamedTo)
	agentReplace(t, "rename-s10", first, renamedTo, "// end of file\n", "// end of file\n"+renamedAdded)
	one := commitRecorded(t, first, "rename the price and add zero")

	blameGit(t, second, "mv", renamedFrom, renamedTo)
	agentReplace(t, "rename-s11", second, renamedTo, "// end of file\n",
		"// end of file\n\nfunction hundred(): Price\n{\n    return new Price(100);\n}\n")
	two := commitRecorded(t, second, "rename the price and add hundred")

	if carried := renameCarries(t, second, two); len(carried) != 0 {
		t.Errorf("the second worktree's commit is taken for a rewrite of %v; it shares only moved lines with it", carried)
	}
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	var recordedWith string
	if err := db.QueryRow(`SELECT r.root_path FROM repositories r JOIN commits c ON c.repo_id = r.id WHERE c.sha = ?`, two).Scan(&recordedWith); err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(second); recordedWith != want {
		t.Errorf("the second worktree's commit is recorded with %s, want the worktree it was made in", filepath.Base(recordedWith))
	}
	wantRecorded(t, one, 5, 5)
	wantRecorded(t, two, 5, 5)
	wantAILines(t, "blame in the first worktree", aiLines(t, first, renamedTo), "rename-s10", 15, 16, 17, 18, 19)
	wantAILines(t, "blame in the second worktree", aiLines(t, second, renamedTo), "rename-s11", 15, 16, 17, 18, 19)
}

// A commit that renames a file and adds to it is cherry-picked onto a branch
// where the file has its new name already. The copy adds the same lines in
// place, and is a rewrite of the original: the rest of what the original put
// under the new name was moved there, not added.
func TestACherryPickOfARenameOntoTheNewNameCarriesIt(t *testing.T) {
	repo := renameRepo(t, "rename-pick")
	blameGit(t, repo, "checkout", "-q", "-b", "topic")
	agentReplace(t, "rename-s12", repo, renamedTo, "// end of file\n", "// end of file\n"+renamedAdded)
	original := commitRecorded(t, repo, "rename the price and add zero")

	blameGit(t, repo, "checkout", "-q", "main")
	blameGit(t, repo, "mv", renamedFrom, renamedTo)
	commitRecorded(t, repo, "rename the price by hand")
	blameGit(t, repo, "cherry-pick", original)
	picked := blameGit(t, repo, "rev-parse", "HEAD")
	if err := ingest.GitCommit(repo, picked); err != nil {
		t.Fatal(err)
	}

	if carried := renameCarries(t, repo, picked); len(carried) != 1 || carried[0] != original {
		t.Errorf("the cherry-pick carries %v, want the commit it copies", carried)
	}
	wantRecorded(t, picked, 5, 5)
	wantRecorded(t, original, 5, 5)
	wantAILines(t, "blame of the cherry-pick", aiLines(t, repo, renamedTo), "rename-s12", 15, 16, 17, 18, 19)
}

// diff.interHunkContext has git join changes that lie close together into one
// hunk, with the unchanged lines between them. What a renamed file is
// credited must not depend on that setting. Here the engineer's line 5 and
// the agent's line 8 are two lines apart.
func TestBlameOfARenamedFileWithNearbyChangesJoined(t *testing.T) {
	repo := renameRepo(t, "rename-joined")
	blameGit(t, repo, "config", "diff.interHunkContext", "3")
	agentReplace(t, "rename-s13", repo, renamedTo,
		"    private int $cents;\n", "    private int $cents;\n    private string $currency = 'EUR';\n")
	path := filepath.Join(repo, renamedTo)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blameWrite(t, path, strings.Replace(string(content), "class Price\n", "final class Amount\n", 1))
	sha := commitRecorded(t, repo, "rename the price and give it a currency")

	wantRecorded(t, sha, 2, 1)
	wantAILines(t, "blame of the new name", aiLines(t, repo, renamedTo), "rename-s13", 8)
}

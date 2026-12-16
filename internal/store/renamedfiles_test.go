package store

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// gitAt runs git in dir as the test's committer and returns what it prints.
func gitAt(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// numbered returns n lines, "<word> 1" to "<word> n".
func numbered(word string, n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		b.WriteString(word + " " + strconv.Itoa(i) + "\n")
	}
	return b.String()
}

// positionCommit records a commit and one edit of a session that wrote lines
// first to last of file before it, in a database that matches by position
// (newTestDB has no schema version, so nothing is matched by content).
func positionCommit(t *testing.T, db *DB, root, sha, file string, recordedAdds, first, last int) {
	t.Helper()
	mustExec(t, db, `INSERT INTO repositories (id, name, root_path) VALUES ('repo1', 'r', ?)`, root)
	mustExec(t, db, `INSERT INTO sessions (id, agent_slug, model_slug, repo_id, started_at)
		VALUES ('sess1', 'claude-code', 'claude-x', 'repo1', '2024-01-01T10:00:00Z')`)
	mustExec(t, db, `INSERT INTO commits (id, repo_id, sha, committed_at, lines_added)
		VALUES ('commit1', 'repo1', ?, '2024-01-01T11:00:00Z', ?)`, sha, recordedAdds)
	mustExec(t, db, `INSERT INTO commit_files (commit_id, file_path, lines_added) VALUES ('commit1', ?, ?)`, file, recordedAdds)
	mustExec(t, db, `INSERT INTO events (id, session_id, ts, event_type, agent_slug, repo_id, rel_file_path, payload)
		VALUES ('e1', 'sess1', '2024-01-01T10:10:00Z', 'PostToolUse', 'claude-code', 'repo1', ?, '{"tool_name":"Write"}')`, file)
	mustExec(t, db, `INSERT INTO event_line_ranges (id, event_id, file_path, rel_file_path, blob_sha_after, start_line, end_line, new_text_lines)
		VALUES ('lr-e1', 'e1', ?, ?, 'sha', ?, ?, ?)`, file, file, first, last, last-first+1)
}

// A commit that renames a file is recorded as adding only the lines the file
// did not have under its old name. Matched by position, an edit that wrote
// the whole file must be credited with those lines and no others.
func TestPositionMatchOfARenamedFileCreditsOnlyWhatTheCommitAdds(t *testing.T) {
	root := t.TempDir()
	initGitRepo(t, root, "old.txt", numbered("moved", 14))
	gitAt(t, root, "mv", "old.txt", "new.txt")
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte(numbered("moved", 14)+numbered("added", 5)), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, root, "commit", "-q", "-am", "rename and add")
	sha := gitAt(t, root, "rev-parse", "HEAD")

	db := newTestDB(t)
	// The agent wrote all 19 lines of the file under its new name; the
	// commit is recorded as adding 5.
	positionCommit(t, db, root, sha, "new.txt", 5, 1, 19)
	if _, err := db.RefreshCommitAttributions("commit1"); err != nil {
		t.Fatalf("RefreshCommitAttributions: %v", err)
	}

	var lines int
	var confidence string
	mustQueryRow(t, db, `SELECT lines_attributed, confidence FROM commit_sessions WHERE commit_id = 'commit1'`, nil, &lines, &confidence)
	if lines != 5 || confidence != "line_range_committed_intersect" {
		t.Errorf("credited %d lines (%s), want the 5 the commit added, matched against its diff", lines, confidence)
	}
	rows := db.CommitLines("commit1", "new.txt")
	if len(rows) != 1 || FormatLineNumbers(rows[0].Numbers) != "15-19" {
		t.Errorf("lines on record %+v, want 15-19", rows)
	}
}

// Should a file ever read as adding more lines than are on record for it
// without git naming a file it was renamed from, the credit is capped at the
// recorded number, as it is when git cannot be asked at all.
func TestPositionMatchNeverCreditsMoreThanTheRecordedAdditions(t *testing.T) {
	root := t.TempDir()
	sha := initGitRepo(t, root, "f.txt", numbered("line", 6))

	db := newTestDB(t)
	// The commit adds 6 lines to a new file; it is on record as adding 2.
	positionCommit(t, db, root, sha, "f.txt", 2, 1, 6)
	if _, err := db.RefreshCommitAttributions("commit1"); err != nil {
		t.Fatalf("RefreshCommitAttributions: %v", err)
	}

	var lines int
	var confidence string
	mustQueryRow(t, db, `SELECT lines_attributed, confidence FROM commit_sessions WHERE commit_id = 'commit1'`, nil, &lines, &confidence)
	if lines != 2 || confidence != "fallback_capped" {
		t.Errorf("credited %d lines (%s), want 2, capped at the recorded additions", lines, confidence)
	}
}

// renamedFiles reads a renamed file against its old name, and has no answer
// for a file the commit did not rename.
func TestRenamedFilesAdds(t *testing.T) {
	root := t.TempDir()
	initGitRepo(t, root, "old name.txt", numbered("moved", 14))
	gitAt(t, root, "mv", "old name.txt", "nouveau né.txt")
	content := numbered("moved", 14)
	content = strings.Replace(content, "moved 3\n", "moved 3\nadded in the middle\n", 1) + "added at the end\n"
	if err := os.WriteFile(filepath.Join(root, "nouveau né.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, root, "add", "-A")
	gitAt(t, root, "commit", "-q", "-m", "rename, add two lines, add a file")
	sha := gitAt(t, root, "rev-parse", "HEAD")
	blob := gitAt(t, root, "rev-parse", "HEAD:nouveau né.txt")

	renamed := &renamedFiles{root: root, sha: sha}
	af := renamed.adds("nouveau né.txt", 2)
	if af == nil {
		t.Fatal("no reading of the renamed file")
	}
	if got := FormatLineNumbers(af.numbers); got != "4,16" {
		t.Errorf("added lines %s, want 4 and 16", got)
	}
	if len(af.norms) != 2 || af.norms[0] != NormHash("added in the middle") || af.norms[1] != NormHash("added at the end") {
		t.Errorf("the added lines' fingerprints are not those of the two lines: %v", af.norms)
	}
	if af.blob != blob {
		t.Errorf("blob %s, want the file's in the commit, %s", af.blob, blob)
	}
	if got := renamed.adds("nouveau né.txt", 1); got != nil {
		t.Errorf("a reading with %d added lines was returned for a file recorded as adding 1", len(got.numbers))
	}
	if got := renamed.adds("other.txt", 2); got != nil {
		t.Errorf("a file the commit did not rename has a reading against another file: %+v", got)
	}
}

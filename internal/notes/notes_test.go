package notes

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bilanc/posthook/internal/paths"
	"github.com/bilanc/posthook/internal/testenv"
)

// isolateGit gives the test a global git config of its own, with an identity
// in it. The git helper below passes an identity to its own calls, but the
// code under test starts git with the process environment (gitx.BypassEnv),
// and `git notes merge` has to make a commit whenever the two sides have
// diverged. On a machine whose git has no identity that merge fails, Push
// drops the error, and the only thing a test sees is a rejected
// non-fast-forward push.
//
// The config is a file in a directory of the test's own, so a test that
// writes with `git config --global` cannot reach the caller's config or the
// tests that run after it. HOME and XDG_CONFIG_HOME point at that directory
// too, for a git too old to read GIT_CONFIG_GLOBAL (before 2.32). A test
// about a machine with no identity points GIT_CONFIG_GLOBAL at an empty file
// after setup.
func isolateGit(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	global := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(global, []byte("[user]\n\tname = t\n\temail = t@x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testenv.SetHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", global)
}

// git runs real git in dir and fails the test on error.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"POSTHOOK_BYPASS=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// setup returns a bare remote and two clones of it, with one commit on main.
func setup(t *testing.T) (remote, a, b string) {
	t.Helper()
	isolateGit(t)
	root := t.TempDir()
	remote = filepath.Join(root, "remote.git")
	a = filepath.Join(root, "a")
	b = filepath.Join(root, "b")
	git(t, root, "init", "-q", "--bare", "-b", "main", remote)
	git(t, root, "clone", "-q", remote, a)
	git(t, a, "commit", "-q", "--allow-empty", "-m", "one")
	git(t, a, "push", "-q", "origin", "HEAD:main")
	git(t, root, "clone", "-q", remote, b)
	return remote, a, b
}

func addNote(t *testing.T, dir, rev, body string) {
	t.Helper()
	git(t, dir, "notes", "--ref="+paths.NotesRef, "add", "-f", "-m", body, rev)
}

func showNote(t *testing.T, dir, rev string) string {
	t.Helper()
	cmd := exec.Command("git", "notes", "--ref="+paths.NotesRef, "show", rev)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "POSTHOOK_BYPASS=1")
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

// What isolateGit is for, checked against a caller whose git has no identity
// and whose global config the tests must stay out of. Without this test the
// isolation is only exercised on a machine that happens to be set up that
// way.
func TestSetupGivesGitAnIdentityAndItsOwnGlobalConfig(t *testing.T) {
	const noIdentity = "[user]\n\tuseConfigOnly = true\n"
	callers := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(callers, []byte(noIdentity), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", callers)

	_, a, _ := setup(t)
	// runLocal is how MergeTracking starts git: with the process environment.
	if _, err := runLocal(a, "var", "GIT_COMMITTER_IDENT"); err != nil {
		t.Fatalf("the git the code under test starts has no identity: %v", err)
	}
	git(t, a, "config", "--global", "--add", "remote.origin.fetch", exactRefspec)
	if got, err := os.ReadFile(callers); err != nil || string(got) != noIdentity {
		t.Fatalf("the caller's global config was written to: %q (%v)", got, err)
	}
}

func TestPushThenFetchCarriesNotesToASecondClone(t *testing.T) {
	_, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")
	addNote(t, a, "HEAD", `{"from":"a"}`)

	if err := Push(a, "origin"); err != nil {
		t.Fatalf("push: %v", err)
	}
	if err := Fetch(b, "origin"); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got := showNote(t, b, sha); got != `{"from":"a"}` {
		t.Fatalf("clone b should see a's note, got %q", got)
	}
}

func TestPushWithNoLocalNotesIsANoop(t *testing.T) {
	_, a, _ := setup(t)
	if err := Push(a, "origin"); err != nil {
		t.Fatalf("push with no notes should not error: %v", err)
	}
	if RefExists(a, paths.NotesRef) {
		t.Fatal("push must not create a notes ref")
	}
}

func TestFetchWhenRemoteHasNoNotesIsANoopAndLeavesRepoClean(t *testing.T) {
	_, _, b := setup(t)
	if err := Fetch(b, "origin"); err != nil {
		t.Fatalf("a remote with no notes ref must not be an error: %v", err)
	}
	if RefExists(b, paths.NotesRef) || RefExists(b, TrackingRef) {
		t.Fatal("no refs should have been created")
	}
}

func TestFetchFromUnreachableRemoteReturnsError(t *testing.T) {
	_, a, _ := setup(t)
	git(t, a, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	if err := Fetch(a, "origin"); err == nil {
		t.Fatal("expected an error when the remote cannot be reached")
	}
}

// The configured refspec must never break the user's own git commands: a
// bare `git fetch` / `git pull` against a remote that has no notes ref yet
// (every repo before the first notes push) has to succeed. An exact refspec
// makes git abort with "couldn't find remote ref"; the pattern form does not.
func TestPlainFetchAndPullSucceedWhenRemoteHasNoNotes(t *testing.T) {
	_, a, _ := setup(t)
	if !EnsureRefspec(a, "origin") {
		t.Fatal("expected the refspec to be added")
	}
	git(t, a, "fetch", "-q", "origin")
	git(t, a, "pull", "-q", "origin")
	if RefExists(a, TrackingRef) {
		t.Fatal("nothing should have been fetched into the tracking ref")
	}
}

func TestDivergedNotesMergeAndBothSidesPushFastForward(t *testing.T) {
	_, a, b := setup(t)
	shaOne := git(t, a, "rev-parse", "HEAD")
	addNote(t, a, "HEAD", `{"from":"a"}`)
	if err := Push(a, "origin"); err != nil {
		t.Fatalf("push a: %v", err)
	}

	// b commits and notes its own commit without ever fetching a's notes.
	git(t, b, "pull", "-q", "origin", "main")
	git(t, b, "commit", "-q", "--allow-empty", "-m", "two")
	shaTwo := git(t, b, "rev-parse", "HEAD")
	addNote(t, b, "HEAD", `{"from":"b"}`)
	git(t, b, "push", "-q", "origin", "HEAD:main")

	if err := Push(b, "origin"); err != nil {
		t.Fatalf("push b (diverged): %v", err)
	}
	if got := showNote(t, b, shaOne); got != `{"from":"a"}` {
		t.Fatalf("b should have merged a's note in before pushing, got %q", got)
	}

	// a now fetches and must see both.
	git(t, a, "pull", "-q", "origin", "main")
	if err := Fetch(a, "origin"); err != nil {
		t.Fatalf("fetch a: %v", err)
	}
	if got := showNote(t, a, shaTwo); got != `{"from":"b"}` {
		t.Fatalf("a should see b's note, got %q", got)
	}
	if got := showNote(t, a, shaOne); got != `{"from":"a"}` {
		t.Fatalf("a's own note must survive, got %q", got)
	}
}

func TestSameCommitConflictKeepsLocalNoteAndLeavesNoMergeState(t *testing.T) {
	_, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")
	addNote(t, a, "HEAD", `{"from":"a"}`)
	if err := Push(a, "origin"); err != nil {
		t.Fatalf("push a: %v", err)
	}
	addNote(t, b, "HEAD", `{"from":"b"}`)
	if err := Push(b, "origin"); err != nil {
		t.Fatalf("push b: %v", err)
	}
	if got := showNote(t, b, sha); got != `{"from":"b"}` {
		t.Fatalf("local note should win a same-commit conflict, got %q", got)
	}
	if _, err := os.Stat(filepath.Join(b, ".git", "NOTES_MERGE_WORKTREE")); err == nil {
		t.Fatal("a notes merge worktree was left behind")
	}
}

func TestEnsureRefspecAddsTrackingFetchAndRemovesLegacy(t *testing.T) {
	_, a, _ := setup(t)
	git(t, a, "config", "--add", "remote.origin.fetch", legacyRefspec)
	git(t, a, "config", "--add", "remote.origin.push", legacyRefspec)
	git(t, a, "config", "--add", "remote.origin.fetch", exactRefspec)

	if !EnsureRefspec(a, "origin") {
		t.Fatal("expected config to change on first run")
	}
	if EnsureRefspec(a, "origin") {
		t.Fatal("second run must be a no-op")
	}
	fetch := strings.Split(git(t, a, "config", "--get-all", "remote.origin.fetch"), "\n")
	if !containsLine(fetch, FetchRefspec) {
		t.Fatalf("tracking fetch refspec missing: %q", fetch)
	}
	if containsLine(fetch, legacyRefspec) {
		t.Fatalf("legacy fetch refspec still present: %q", fetch)
	}
	if containsLine(fetch, exactRefspec) {
		t.Fatalf("exact (non-pattern) fetch refspec still present: %q", fetch)
	}
	cmd := exec.Command("git", "config", "--get-all", "remote.origin.push")
	cmd.Dir = a
	if out, _ := cmd.Output(); strings.TrimSpace(string(out)) != "" {
		t.Fatalf("legacy push refspec still present: %q", out)
	}

	// With the refspec in place, a plain `git fetch` brings notes down into
	// the tracking ref and MergeTracking makes them visible.
	sha := git(t, a, "rev-parse", "HEAD")
	git(t, a, "notes", "--ref="+paths.NotesRef, "add", "-m", `{"x":1}`, "HEAD")
	git(t, a, "push", "-q", "origin", paths.NotesRef+":"+paths.NotesRef)
	git(t, a, "update-ref", "-d", paths.NotesRef)
	git(t, a, "fetch", "-q", "origin")
	if !RefExists(a, TrackingRef) {
		t.Fatal("plain fetch should have populated the tracking ref")
	}
	if err := MergeTracking(a); err != nil {
		t.Fatalf("merge tracking: %v", err)
	}
	if got := showNote(t, a, sha); got != `{"x":1}` {
		t.Fatalf("note not visible after MergeTracking, got %q", got)
	}
}

func TestEnsureRefspecIsNoopWithoutRemote(t *testing.T) {
	isolateGit(t)
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	if EnsureRefspec(dir, "origin") {
		t.Fatal("must not touch config when the remote does not exist")
	}
}

func containsLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

func TestRepairRefspecReplacesBrokenRefspecsAndLeavesOthersAlone(t *testing.T) {
	remote, a, b := setup(t)
	if RepairRefspec(a, "") {
		t.Fatal("a fresh clone has nothing to repair")
	}
	git(t, a, "config", "--add", "remote.origin.fetch", exactRefspec)
	git(t, a, "config", "--add", "remote.origin.fetch", legacyRefspec)
	git(t, a, "config", "--add", "remote.origin.push", legacyRefspec)
	git(t, a, "remote", "add", "upstream", remote)
	git(t, a, "config", "--add", "remote.upstream.fetch", exactRefspec)

	if !RepairRefspec(a, "origin") {
		t.Fatal("expected origin to be repaired")
	}
	fetch := strings.Split(git(t, a, "config", "--get-all", "remote.origin.fetch"), "\n")
	for _, bad := range []string{exactRefspec, legacyRefspec} {
		if containsLine(fetch, bad) {
			t.Fatalf("%q still present: %q", bad, fetch)
		}
	}
	if n := strings.Count(strings.Join(fetch, "\n"), FetchRefspec); n != 1 {
		t.Fatalf("expected exactly one %q in %q", FetchRefspec, fetch)
	}
	cmd := exec.Command("git", "config", "--get-all", "remote.origin.push")
	cmd.Dir = a
	if out, _ := cmd.Output(); strings.TrimSpace(string(out)) != "" {
		t.Fatalf("legacy push refspec still present: %q", out)
	}
	// Naming one remote leaves the others untouched; "" repairs them all.
	if !containsLine(strings.Split(git(t, a, "config", "--get-all", "remote.upstream.fetch"), "\n"), exactRefspec) {
		t.Fatal("repairing origin must not touch upstream")
	}
	if !RepairRefspec(a, "") {
		t.Fatal("expected upstream to be repaired")
	}
	up := strings.Split(git(t, a, "config", "--get-all", "remote.upstream.fetch"), "\n")
	if containsLine(up, exactRefspec) || !containsLine(up, FetchRefspec) {
		t.Fatalf("upstream not repaired: %q", up)
	}
	// The user's own commands work again, and a second run is a no-op.
	git(t, a, "fetch", "-q", "origin")
	git(t, a, "pull", "-q", "origin")
	if RepairRefspec(a, "") {
		t.Fatal("second run must be a no-op")
	}
	// A repo that never had transport configured gains nothing.
	if RepairRefspec(b, "") {
		t.Fatal("nothing to repair in b")
	}
	if containsLine(strings.Split(git(t, b, "config", "--get-all", "remote.origin.fetch"), "\n"), FetchRefspec) {
		t.Fatal("RepairRefspec must never add transport to a repo that had none")
	}
}

// RepairRefspec only ever wrote local config, so it only reads local config:
// a broken refspec inherited from the global scope must neither be reported
// as repaired nor cause anything to be written.
func TestRepairRefspecIgnoresRefspecsFromOtherConfigScopes(t *testing.T) {
	_, a, _ := setup(t)
	// --global writes to this test's own global config (see isolateGit).
	git(t, a, "config", "--global", "--add", "remote.origin.fetch", exactRefspec)
	if !containsLine(strings.Split(git(t, a, "config", "--get-all", "remote.origin.fetch"), "\n"), exactRefspec) {
		t.Fatal("test setup: global refspec should be visible in effective config")
	}
	if RepairRefspec(a, "") {
		t.Fatal("a refspec that lives outside local config must not be reported as repaired")
	}
	if containsLine(strings.Split(git(t, a, "config", "--local", "--get-all", "remote.origin.fetch"), "\n"), FetchRefspec) {
		t.Fatal("nothing should have been written to local config")
	}
}

// configAll returns every value of a git config key, "" when unset.
func configAll(dir, key string) string {
	cmd := exec.Command("git", "config", "--get-all", key)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "POSTHOOK_BYPASS=1")
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

func TestRemoveTransportStripsEveryPosthookRefspec(t *testing.T) {
	_, a, _ := setup(t)
	if !EnsureRefspec(a, "origin") {
		t.Fatal("EnsureRefspec should add the fetch refspec")
	}
	git(t, a, "config", "--add", "remote.origin.fetch", exactRefspec)
	git(t, a, "config", "--add", "remote.origin.push", legacyRefspec)

	if !RemoveTransport(a) {
		t.Fatal("RemoveTransport should report a change")
	}
	fetch := configAll(a, "remote.origin.fetch")
	if strings.Contains(fetch, "posthook") {
		t.Fatalf("posthook fetch refspec still present: %q", fetch)
	}
	if !strings.Contains(fetch, "+refs/heads/*:refs/remotes/origin/*") {
		t.Fatalf("the repo's own fetch refspec was lost: %q", fetch)
	}
	if push := configAll(a, "remote.origin.push"); push != "" {
		t.Fatalf("legacy push refspec still present: %q", push)
	}
	if RemoveTransport(a) {
		t.Fatal("second RemoveTransport should be a no-op")
	}
}

func TestDeleteLocalRefsLeavesRemoteAndOtherNotesAlone(t *testing.T) {
	remote, a, b := setup(t)
	sha := git(t, a, "rev-parse", "HEAD")
	addNote(t, a, "HEAD", `{"from":"a"}`)
	git(t, a, "notes", "--ref=refs/notes/ai", "add", "-f", "-m", "another tool", "HEAD")
	// Shares posthook's prefix but is not one of its refs.
	git(t, a, "notes", "--ref=refs/notes/posthook-custom", "add", "-f", "-m", "someone's own", "HEAD")
	if err := Push(a, "origin"); err != nil {
		t.Fatalf("push: %v", err)
	}
	if err := Fetch(a, "origin"); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !RefExists(a, TrackingRef) {
		t.Fatal("expected the tracking ref after a fetch")
	}

	if n := DeleteLocalRefs(a); n != 2 {
		t.Fatalf("deleted %d refs, want 2 (notes + tracking)", n)
	}
	if RefExists(a, paths.NotesRef) || RefExists(a, TrackingRef) {
		t.Fatal("posthook notes refs still exist locally")
	}
	if !RefExists(a, "refs/notes/ai") {
		t.Fatal("another tool's notes ref was deleted")
	}
	if !RefExists(a, "refs/notes/posthook-custom") {
		t.Fatal("a notes ref that merely shares posthook's prefix was deleted")
	}
	if DeleteLocalRefs(a) != 0 {
		t.Fatal("second DeleteLocalRefs should find nothing")
	}

	// The remote still has the notes, so a teammate (or a reinstall) can
	// fetch them back.
	git(t, remote, "rev-parse", "--verify", paths.NotesRef)
	if err := Fetch(b, "origin"); err != nil {
		t.Fatalf("fetch into b: %v", err)
	}
	if got := showNote(t, b, sha); got != `{"from":"a"}` {
		t.Fatalf("remote notes should be untouched, b sees %q", got)
	}
}

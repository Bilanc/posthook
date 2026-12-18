package installers

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A repository cloned before posthook was installed has no post-commit hook.
// TrackRepo is what gives it one, the first time an agent works in it.

func hookOf(repo string) string { return filepath.Join(repo, ".git", "hooks", "post-commit") }

// commitIn makes a commit in repo with the identity and the environment a
// test needs, and returns its sha.
func commitIn(t *testing.T, repo, file string) string {
	t.Helper()
	mustWrite(t, filepath.Join(repo, file), "content of "+file+"\n")
	git(t, repo, "add", file)
	git(t, repo, "-c", "user.email=dev@example.com", "-c", "user.name=Dev", "commit", "-q", "-m", "add "+file)
	return git(t, repo, "rev-parse", "HEAD")
}

func TestTrackRepoInstallsTheHookWhereThereIsNone(t *testing.T) {
	isolate(t)
	repo := initRepo(t)

	if got := RepoTrackState(repo); got != TrackMissing {
		t.Fatalf("a repository with no hook: state %d, want TrackMissing", got)
	}
	state, err := TrackRepo(repo, testBin)
	if err != nil {
		t.Fatal(err)
	}
	if state != TrackInstalled || !state.Tracked() {
		t.Fatalf("state %d, want TrackInstalled", state)
	}
	if got := readFile(t, hookOf(repo)); got != hookScript(testBin) {
		t.Fatalf("the hook is not the one `posthook track` writes:\n%s", got)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(hookOf(repo))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode()&0o111 == 0 {
			t.Errorf("the hook is not executable: %v", st.Mode())
		}
	}

	// The next agent event finds it there and writes nothing.
	state, err = TrackRepo(repo, "/another/posthook")
	if err != nil {
		t.Fatal(err)
	}
	if state != TrackPresent || !state.Tracked() {
		t.Fatalf("second call: state %d, want TrackPresent", state)
	}
	if got := readFile(t, hookOf(repo)); got != hookScript(testBin) {
		t.Fatalf("a hook that was there was rewritten:\n%s", got)
	}
}

func TestTrackRepoLeavesAHookThatIsNotPosthooksAlone(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	const theirs = "#!/bin/sh\ngit lfs post-commit \"$@\"\n"
	mustWrite(t, hookOf(repo), theirs)

	state, err := TrackRepo(repo, testBin)
	if err != nil {
		t.Fatal(err)
	}
	if state != TrackForeignHook || state.Tracked() {
		t.Fatalf("state %d, want TrackForeignHook", state)
	}
	if state.Reason() == "" {
		t.Error("no reason given for a repository that was left alone")
	}
	if got := readFile(t, hookOf(repo)); got != theirs {
		t.Fatalf("someone else's hook was changed:\n%s", got)
	}
}

func TestTrackRepoLeavesAnOlderPosthookHookAsItIs(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	const older = "#!/bin/sh\n# posthook v1\n/old/posthook ingest || true\n"
	mustWrite(t, hookOf(repo), older)

	state, err := TrackRepo(repo, testBin)
	if err != nil {
		t.Fatal(err)
	}
	if state != TrackPresent {
		t.Fatalf("state %d, want TrackPresent", state)
	}
	if got := readFile(t, hookOf(repo)); got != older {
		t.Fatalf("a hook posthook wrote earlier was rewritten without being asked:\n%s", got)
	}
}

// core.hooksPath is how Husky, pre-commit and others take over a
// repository's hooks. Git then never looks in .git/hooks, so a hook written
// there would only look as if the repository were tracked.
func TestTrackRepoWritesNothingWhereHooksPathIsSet(t *testing.T) {
	for _, scope := range []string{"--local", "--global"} {
		t.Run(scope, func(t *testing.T) {
			isolate(t)
			repo := initRepo(t)
			theirDir := filepath.Join(repo, ".husky")
			if err := os.MkdirAll(theirDir, 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, repo, "config", scope, "core.hooksPath", theirDir)

			state, err := TrackRepo(repo, testBin)
			if err != nil {
				t.Fatal(err)
			}
			if state != TrackHooksPath || state.Tracked() {
				t.Fatalf("state %d, want TrackHooksPath", state)
			}
			if _, err := os.Stat(hookOf(repo)); !os.IsNotExist(err) {
				t.Errorf("a hook was written to .git/hooks, where git will not run it: %v", err)
			}
			if left, _ := os.ReadDir(theirDir); len(left) != 0 {
				t.Errorf("something was written into the hooks directory the repository uses: %v", left)
			}
			// It never sets core.hooksPath itself either.
			if got := git(t, repo, "config", "--get", "core.hooksPath"); got != theirDir {
				t.Errorf("core.hooksPath is now %q, was %q", got, theirDir)
			}
		})
	}
}

// A linked worktree has a git directory of its own, and git still runs the
// hooks of the repository the worktree belongs to.
func TestTrackRepoInALinkedWorktreeWritesTheRepositorysHook(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	commitIn(t, repo, "a.txt")
	worktree := filepath.Join(t.TempDir(), "wt")
	git(t, repo, "worktree", "add", "-q", "-b", "side", worktree)

	state, err := TrackRepo(worktree, testBin)
	if err != nil {
		t.Fatal(err)
	}
	if state != TrackInstalled {
		t.Fatalf("state %d, want TrackInstalled", state)
	}
	if got := readFile(t, hookOf(repo)); got != hookScript(testBin) {
		t.Fatalf("the repository's hook was not written:\n%s", got)
	}
	inWorktree := filepath.Join(repo, ".git", "worktrees", "wt", "hooks", "post-commit")
	if _, err := os.Stat(inWorktree); !os.IsNotExist(err) {
		t.Errorf("a hook was written under the worktree's own git directory, where git does not look: %v", err)
	}
	// And the main checkout is tracked by the same file.
	if got := RepoTrackState(repo); got != TrackPresent {
		t.Errorf("the main checkout: state %d, want TrackPresent", got)
	}

	// `posthook track` in a worktree lands in the same place.
	if err := os.Remove(hookOf(repo)); err != nil {
		t.Fatal(err)
	}
	res, err := InstallRepoHook(worktree, testBin)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(hookOf(repo))
	if err != nil {
		t.Fatalf("`posthook track` in a worktree did not write the repository's hook: %v", err)
	}
	// The same file, however git spelled the path to it.
	if got, err := os.Stat(res.Path); err != nil || !os.SameFile(got, want) {
		t.Errorf("`posthook track` in a worktree wrote %s (%v), want the repository's %s", res.Path, err, hookOf(repo))
	}
}

// gitCanonical is dir with its symbolic links resolved, as git reports
// paths (on macOS a temporary directory is under /private).
func gitCanonical(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func TestTrackRepoOutsideARepositoryDoesNothing(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	state, err := TrackRepo(dir, testBin)
	if err != nil {
		t.Fatal(err)
	}
	if state != TrackNotARepo || state.Tracked() {
		t.Fatalf("state %d, want TrackNotARepo", state)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("something was written outside a repository: %v", left)
	}
}

// The hook TrackRepo writes is run by git on a real commit, with the
// repository and the commit as `posthook ingest --kind git-commit` expects
// them. The stand-in binary records what it was started with. On Windows
// this is also the check that the binary's path survives git's sh.
func TestACommitRunsTheHookTrackRepoWrote(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	commitIn(t, repo, "before.txt") // a commit from before posthook: nothing sees it

	calls := t.TempDir()
	bin := standIn(t, "args:"+calls)
	if state, err := TrackRepo(repo, bin); err != nil || state != TrackInstalled {
		t.Fatalf("TrackRepo: state %d, err %v", state, err)
	}
	sha := commitIn(t, repo, "after.txt")

	var ingested []string
	entries, err := os.ReadDir(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		args := strings.Split(readFile(t, filepath.Join(calls, e.Name())), "\n")
		if len(args) > 0 && args[0] == "ingest" {
			ingested = args
		}
	}
	if ingested == nil {
		t.Fatalf("the commit did not run `posthook ingest` (%d calls recorded)", len(entries))
	}
	want := []string{"ingest", "--kind", "git-commit", "--repo-root", "", "--sha", sha}
	if len(ingested) != len(want) {
		t.Fatalf("the hook ran posthook with %q", ingested)
	}
	for i, w := range want {
		if w != "" && ingested[i] != w {
			t.Errorf("argument %d is %q, want %q (all: %q)", i, ingested[i], w, ingested)
		}
	}
	// git writes the path its own way (forward slashes on Windows, links
	// resolved); it has to be this repository all the same.
	gotRoot, err := filepath.EvalSymlinks(filepath.FromSlash(ingested[4]))
	if err != nil {
		t.Fatalf("the hook's --repo-root %q: %v", ingested[4], err)
	}
	if !strings.EqualFold(gotRoot, gitCanonical(t, repo)) {
		t.Errorf("the hook reported repository %q, want %q", gotRoot, gitCanonical(t, repo))
	}
}

func TestAutoTrackIsTheDefaultOnlyOnWindows(t *testing.T) {
	t.Setenv(autoTrackEnv, "")
	if got, want := AutoTrackEnabled(), runtime.GOOS == "windows"; got != want {
		t.Errorf("with nothing set: %v, want %v on %s", got, want, runtime.GOOS)
	}
	for _, off := range []string{"0", "false", "OFF", " no "} {
		t.Setenv(autoTrackEnv, off)
		if AutoTrackEnabled() {
			t.Errorf("%s=%q did not turn it off", autoTrackEnv, off)
		}
	}
	for _, on := range []string{"1", "true", "On", "yes"} {
		t.Setenv(autoTrackEnv, on)
		if !AutoTrackEnabled() {
			t.Errorf("%s=%q did not turn it on", autoTrackEnv, on)
		}
	}
	// A value that means neither leaves the default.
	t.Setenv(autoTrackEnv, "maybe")
	if got, want := AutoTrackEnabled(), runtime.GOOS == "windows"; got != want {
		t.Errorf("with a value that means nothing: %v, want %v", got, want)
	}
}

// An empty post-commit file is a hook too: the repository's owner put it
// there, to do nothing.
func TestTrackRepoLeavesAnEmptyHookAlone(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	if err := os.MkdirAll(filepath.Dir(hookOf(repo)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookOf(repo), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	state, err := TrackRepo(repo, testBin)
	if err != nil {
		t.Fatal(err)
	}
	if state != TrackForeignHook || state.Tracked() {
		t.Fatalf("state %d, want TrackForeignHook", state)
	}
	if got := readFile(t, hookOf(repo)); got != "" {
		t.Fatalf("an empty hook was replaced:\n%s", got)
	}
}

// core.hooksPath set to nothing still sends git away from the repository's
// own hooks directory.
func TestTrackRepoWritesNothingWhereHooksPathIsSetToNothing(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	git(t, repo, "config", "--local", "core.hooksPath", "")

	state, err := TrackRepo(repo, testBin)
	if err != nil {
		t.Fatal(err)
	}
	if state != TrackHooksPath || state.Tracked() {
		t.Fatalf("state %d, want TrackHooksPath", state)
	}
	if _, err := os.Stat(hookOf(repo)); !os.IsNotExist(err) {
		t.Errorf("a hook was written to .git/hooks, where git will not run it: %v", err)
	}
}

// A hook written through a linked worktree sits in the repository the
// worktree belongs to. Once the worktree is gone, the list of hooks posthook
// wrote is the only way back to it.
func TestAHookWrittenThroughAWorktreeIsFoundAgainOnceTheWorktreeIsGone(t *testing.T) {
	isolate(t)
	repo := initRepo(t)
	commitIn(t, repo, "a.txt")
	worktree := filepath.Join(t.TempDir(), "wt")
	git(t, repo, "worktree", "add", "-q", "-b", "side", worktree)
	if state, err := TrackRepo(worktree, testBin); err != nil || state != TrackInstalled {
		t.Fatalf("TrackRepo: state %d, %v", state, err)
	}
	git(t, repo, "worktree", "remove", "--force", worktree)

	listed := TrackedHooks()
	if len(listed) != 1 {
		t.Fatalf("TrackedHooks() = %v, want the one hook", listed)
	}
	want, err := os.Stat(hookOf(repo))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.Stat(listed[0]); err != nil || !os.SameFile(got, want) {
		t.Fatalf("the listed hook %s (%v) is not the repository's %s", listed[0], err, hookOf(repo))
	}

	// A second hook on the list that someone has replaced since: not
	// posthook's any more, so it stays.
	other := initRepo(t)
	if state, err := TrackRepo(other, testBin); err != nil || state != TrackInstalled {
		t.Fatalf("TrackRepo: state %d, %v", state, err)
	}
	const theirs = "#!/bin/sh\necho theirs\n"
	if err := os.WriteFile(hookOf(other), []byte(theirs), 0o755); err != nil {
		t.Fatal(err)
	}

	// A third that someone has added a line of their own to. It still has
	// posthook's marker, and deleting it would take their line with it.
	added := initRepo(t)
	if state, err := TrackRepo(added, testBin); err != nil || state != TrackInstalled {
		t.Fatalf("TrackRepo: state %d, %v", state, err)
	}
	withTheirLine := readFile(t, hookOf(added)) + "echo theirs too\n"
	if err := os.WriteFile(hookOf(added), []byte(withTheirLine), 0o755); err != nil {
		t.Fatal(err)
	}

	n, kept := RemoveTrackedHooks()
	if n != 1 {
		t.Errorf("RemoveTrackedHooks() removed %d, want 1", n)
	}
	if _, err := os.Stat(hookOf(repo)); !os.IsNotExist(err) {
		t.Errorf("the hook is still in the repository after RemoveTrackedHooks: %v", err)
	}
	if got := readFile(t, hookOf(other)); got != theirs {
		t.Errorf("a hook that is not posthook's was removed or changed:\n%s", got)
	}
	if got := readFile(t, hookOf(added)); got != withTheirLine {
		t.Errorf("a hook with a line of someone else's was removed or changed:\n%s", got)
	}
	if len(kept) != 1 {
		t.Fatalf("RemoveTrackedHooks() kept %v, want the one hook with someone's line in it", kept)
	}
	want, err = os.Stat(hookOf(added))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.Stat(kept[0]); err != nil || !os.SameFile(got, want) {
		t.Errorf("the hook reported as kept, %s (%v), is not %s", kept[0], err, hookOf(added))
	}
}

// The hook posthook writes is only posthook's, on every system it is
// written for and whatever the path of the binary.
func TestTheHookPosthookWritesHoldsNothingElse(t *testing.T) {
	for _, script := range []string{
		hookScriptFor("/Users/a b/.local/bin/posthook", "darwin"),
		hookScriptFor(`C:\Users\a b\.local\bin\posthook.exe`, "windows"),
	} {
		if !onlyPosthookHook(script) {
			t.Errorf("onlyPosthookHook is false for the hook posthook writes:\n%s", script)
		}
		if onlyPosthookHook(script + "npm test\n") {
			t.Errorf("onlyPosthookHook is true for a hook with someone's line added")
		}
	}
	if onlyPosthookHook("#!/bin/sh\necho theirs\n") {
		t.Error("onlyPosthookHook is true for a hook without posthook's marker")
	}
	// A line of someone else's that only mentions one of posthook's
	// commands, or adds to one, is theirs.
	whole := hookScriptFor("/usr/local/bin/posthook", "linux")
	for _, theirs := range []string{
		`echo "ran posthook notes configure " >> /tmp/log`,
		`npm test && "/usr/local/bin/posthook"` + hookNotesTail,
		`"/usr/local/bin/posthook"` + hookNotesTail + `; npm test`,
		`"$(npm test)"` + hookNotesTail,
		`"a"; npm test; "b"` + hookIngestTail,
		`/usr/local/bin/posthook` + hookIngestTail,
	} {
		if onlyPosthookHook(whole + theirs + "\n") {
			t.Errorf("onlyPosthookHook is true for a hook with this line added:\n%s", theirs)
		}
	}
}

// The hook is put in place with its whole content in one step, and only
// where the name is free. A worker that is ended half way cannot leave an
// empty post-commit behind, which would count as someone's hook from then on.
func TestCreateHookWritesTheWholeFileOrLeavesWhatIsThere(t *testing.T) {
	dir := t.TempDir()
	hookPath := filepath.Join(dir, "post-commit")

	if err := createHook(hookPath, "#!/bin/sh\necho one\n"); err != nil {
		t.Fatalf("createHook: %v", err)
	}
	if data, _ := os.ReadFile(hookPath); string(data) != "#!/bin/sh\necho one\n" {
		t.Fatalf("the hook holds %q", data)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(hookPath); err != nil || info.Mode().Perm()&0o100 == 0 {
			t.Errorf("the hook is not executable: %v, %v", info, err)
		}
	}

	// A second one never replaces the first.
	if err := createHook(hookPath, "#!/bin/sh\necho two\n"); !errors.Is(err, os.ErrExist) {
		t.Errorf("createHook over a file that is there: %v, want os.ErrExist", err)
	}
	if data, _ := os.ReadFile(hookPath); string(data) != "#!/bin/sh\necho one\n" {
		t.Errorf("the hook that was there now holds %q", data)
	}

	// Nothing but the hook is left in the directory.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "post-commit" {
			t.Errorf("createHook left %s behind", entry.Name())
		}
	}
}

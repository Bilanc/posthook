package installers

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bilanc/posthook/internal/gitx"
)

// A repository gets posthook's post-commit hook in one of three ways: git
// copies it into a new clone from the template (InstallGlobalGitTemplate),
// someone runs `posthook track <path>` (InstallRepoHook), or, where there is
// no git shadow to see commits, posthook puts it there the first time an
// agent works in the repository (TrackRepo). The last is what covers a
// repository that was cloned before posthook was installed, without the
// engineer doing anything per repository.

// TrackState is what a look at a repository's post-commit hook found, or
// what TrackRepo did about it.
type TrackState int

const (
	// TrackNotARepo: the path is not a git working tree, or git will not
	// work in it (a repository owned by someone else, for one).
	TrackNotARepo TrackState = iota
	// TrackInstalled: TrackRepo wrote the hook just now.
	TrackInstalled
	// TrackPresent: posthook's hook is there already.
	TrackPresent
	// TrackMissing: no post-commit hook. Only RepoTrackState reports it;
	// TrackRepo installs one.
	TrackMissing
	// TrackForeignHook: the repository has a post-commit hook that is not
	// posthook's (Git LFS installs one, for instance). It is left as it is.
	TrackForeignHook
	// TrackHooksPath: core.hooksPath sends git to another hooks directory
	// (Husky, pre-commit and the like set it), so a hook in the repository's
	// own hooks directory would never run. Nothing is written.
	TrackHooksPath
)

// Tracked reports whether commits in the repository reach posthook through
// its hook.
func (s TrackState) Tracked() bool {
	return s == TrackInstalled || s == TrackPresent
}

// Reason says, for a state in which the hook is not there, why not: a
// clause for `posthook status`.
func (s TrackState) Reason() string {
	switch s {
	case TrackForeignHook:
		return "it has a post-commit hook of its own, which posthook leaves as it is"
	case TrackHooksPath:
		return "core.hooksPath sends git to another hooks directory"
	case TrackMissing:
		return "no post-commit hook yet"
	case TrackNotARepo:
		return "git does not work in it"
	}
	return ""
}

// autoTrackEnv overrides whether repositories are tracked as agents work in
// them: 0, false, off or no turns it off, 1, true, on or yes turns it on.
const autoTrackEnv = "POSTHOOK_AUTO_TRACK"

// AutoTrackEnabled reports whether a repository gets the post-commit hook
// the first time an agent event arrives from it. That is the default on
// Windows, where there is no git shadow and the hook is the only thing that
// sees a commit as it is made. Elsewhere the shadow sees every commit, so it
// is off unless POSTHOOK_AUTO_TRACK asks for it.
func AutoTrackEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(autoTrackEnv))) {
	case "0", "false", "off", "no":
		return false
	case "1", "true", "on", "yes":
		return true
	}
	return runtime.GOOS == "windows"
}

// repoHookPath is where git looks for a repository's own post-commit hook:
// the hooks directory of the repository's common git directory. A linked
// worktree has a git directory of its own, but git runs the hooks of the
// repository it belongs to, so that is where the hook has to be.
func repoHookPath(repoPath string) (string, bool) {
	dir := gitx.Run(repoPath, "rev-parse", "--git-common-dir")
	if dir == "" {
		return "", false
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoPath, dir)
	}
	return filepath.Join(dir, "hooks", "post-commit"), true
}

// hooksPathSet reports whether core.hooksPath is set for the repository, in
// its own config or in the user's or the system's.
func hooksPathSet(repoPath string) bool {
	return gitx.Run(repoPath, "config", "--get", "core.hooksPath") != ""
}

// RepoTrackState looks at a repository's post-commit hook and changes
// nothing.
func RepoTrackState(repoPath string) TrackState {
	hookPath, ok := repoHookPath(repoPath)
	if !ok {
		return TrackNotARepo
	}
	if hooksPathSet(repoPath) {
		return TrackHooksPath
	}
	existing, err := os.ReadFile(hookPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return TrackMissing
	case err != nil:
		// Not readable: not ours to replace.
		return TrackForeignHook
	case strings.TrimSpace(string(existing)) == "":
		return TrackMissing
	case isPosthookHook(string(existing)):
		return TrackPresent
	}
	return TrackForeignHook
}

// TrackRepo puts posthook's post-commit hook into a repository that an agent
// is working in, so that commits made there are recorded as they are made.
//
// It writes the one file, and only where there is none: where git would run
// it and nobody has put a hook. A repository with a post-commit hook of its
// own, or with core.hooksPath set, is left exactly as it is, and the state
// says which. So is a hook posthook wrote earlier, whichever version or
// binary it names: bringing those up to date is `posthook track`. In a
// repository that is left alone, commits are still picked up at the end of
// an agent's turn (ingest.CatchUpRepo), though not as they are made.
func TrackRepo(repoPath, binaryPath string) (TrackState, error) {
	state := RepoTrackState(repoPath)
	if state != TrackMissing {
		return state, nil
	}
	hookPath, _ := repoHookPath(repoPath)
	if _, err := writeHookFile(hookPath, binaryPath); err != nil {
		return state, err
	}
	return TrackInstalled, nil
}

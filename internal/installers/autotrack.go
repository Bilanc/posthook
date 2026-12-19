package installers

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bilanc/posthook/internal/gitx"
	"github.com/bilanc/posthook/internal/paths"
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
// its own config or in the user's or the system's. Set to nothing counts:
// git then looks for hooks somewhere other than the repository's own hooks
// directory all the same.
func hooksPathSet(repoPath string) bool {
	_, err := gitx.Output(repoPath, "config", "--get", "core.hooksPath")
	return err == nil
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
	case isPosthookHook(string(existing)):
		return TrackPresent
	}
	// Someone's file, an empty one included: a hook that does nothing is
	// still the hook the repository's owner chose.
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
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
		return state, err
	}
	// Created only if it is not there: a hook that appeared since the look
	// above is someone's, and stays.
	err := createHook(hookPath, hookScript(binaryPath))
	if errors.Is(err, os.ErrExist) {
		return RepoTrackState(repoPath), nil
	}
	if err != nil {
		return state, err
	}
	recordTrackedHook(hookPath)
	return TrackInstalled, nil
}

// createHook makes a hook file that is not there yet, and never touches one
// that is (the error is then os.ErrExist). The file appears with all of its
// content or not at all: it is written under another name and then given
// this one with a hard link, which is made only where the name is free. A
// worker that is ended half way (Windows ends it with the session) therefore
// cannot leave an empty post-commit behind, which would look like a hook
// someone put there and keep the repository from being tracked for good.
func createHook(hookPath, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(hookPath), ".post-commit.posthook-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	_, err = tmp.WriteString(content)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(tmpPath, 0o755)
	}
	if err != nil {
		return err
	}
	err = os.Link(tmpPath, hookPath)
	if err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	// No hard links on this file system (FAT, some network shares): take
	// the name first, then fill it.
	f, err := os.OpenFile(hookPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(hookPath)
	}
	return err
}

// trackedHooksPath lists the post-commit hooks posthook put into
// repositories, one path a line. `posthook uninstall` cleans the
// repositories the store knows by their root, and that misses one case: a
// hook written through a linked worktree sits in the repository the worktree
// belongs to, and once the worktree is gone nothing the store knows leads
// there. The list never leaves the machine.
func trackedHooksPath() string { return filepath.Join(paths.PosthookDir(), "tracked-hooks") }

// recordTrackedHook adds a hook to the list. Best-effort: a hook that is not
// listed is still removed with its repository, when that is known.
func recordTrackedHook(hookPath string) {
	for _, known := range trackedHooks() {
		if known == hookPath {
			return
		}
	}
	if err := os.MkdirAll(paths.PosthookDir(), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(trackedHooksPath(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(hookPath + "\n")
}

func trackedHooks() []string {
	data, err := os.ReadFile(trackedHooksPath())
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// TrackedHooks is the hooks on the list that are still there and still
// carry posthook's marker.
func TrackedHooks() []string {
	var out []string
	for _, hookPath := range trackedHooks() {
		if existing, err := os.ReadFile(hookPath); err == nil && isPosthookHook(string(existing)) {
			out = append(out, hookPath)
		}
	}
	return out
}

// onlyPosthookHook reports whether a hook holds nothing but what posthook
// writes: its marker, comments, and the two lines it runs, each whole and as
// hookScriptFor writes it. A hook that someone has added a line of their own
// to, or to one of posthook's lines, is not only posthook's.
func onlyPosthookHook(content string) bool {
	if !isPosthookHook(content) {
		return false
	}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "", strings.HasPrefix(line, "#"):
			// Blank, the shebang, the marker, a comment: nothing that runs.
		case isHookCommand(line, hookIngestTail), isHookCommand(line, hookNotesTail):
		default:
			return false
		}
	}
	return true
}

// isHookCommand reports whether line is one double-quoted word, the path of
// the binary as shDoubleQuote writes it, followed by exactly tail.
func isHookCommand(line, tail string) bool {
	word, ok := strings.CutSuffix(line, tail)
	if !ok || len(word) < 3 || word[0] != '"' || word[len(word)-1] != '"' {
		return false
	}
	inner := word[1 : len(word)-1]
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '\\':
			// An escaped character: skip it. A backslash at the very end
			// would escape the closing quote.
			i++
			if i == len(inner) {
				return false
			}
		case '"', '$', '`':
			// The word would end here, or run something.
			return false
		}
	}
	return true
}

// RemoveTrackedHooks deletes the hooks on the list that hold nothing but
// what posthook wrote, and returns how many it removed. A hook someone has
// replaced since is not posthook's any more and stays. So does one that
// still carries posthook's marker next to lines of someone else's: those are
// returned in kept, for the caller to name, since nothing else leads back to
// them.
func RemoveTrackedHooks() (removed int, kept []string) {
	for _, hookPath := range TrackedHooks() {
		existing, err := os.ReadFile(hookPath)
		if err != nil {
			continue
		}
		if !onlyPosthookHook(string(existing)) {
			kept = append(kept, hookPath)
			continue
		}
		if err := os.Remove(hookPath); err == nil {
			removed++
		}
	}
	return removed, kept
}
